package main

// 自动检查更新：定期看 GitHub 上有没有新版本，有的话在窗口里提示。
// 只有用户点了“更新”才会下载和安装。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	updateRepo     = "CrianeZRX/directdrop"
	updateInterval = 12 * time.Hour
	updateMaxSize  = 300 << 20
)

const (
	upAvailable   = "available"
	upDownloading = "downloading"
	upInstalling  = "installing"
	upRestarting  = "restarting" // 新版本已经就位，外壳看到后退出，随后由新版本接手
	upFailed      = "failed"
)

type uiUpdate struct {
	State      string `json:"state"` // 空：没有新版本
	Version    string `json:"version"`
	Percent    int    `json:"percent"`
	Error      string `json:"error,omitempty"`
	CanInstall bool   `json:"canInstall"` // 能一键安装；否则只能打开下载页
	Notified   bool   `json:"notified"`   // 这个版本已经发过系统通知
}

type release struct {
	version, page, asset, sha256 string
	size                         int64
}

type updater struct {
	n      *Node
	api    string
	prefix string // 安装包只能来自这个地址
	http   *http.Client

	mu  sync.Mutex
	st  uiUpdate
	rel release
}

func newUpdater(n *Node) *updater {
	u := &updater{
		n:      n,
		api:    "https://api.github.com/repos/" + updateRepo + "/releases/latest",
		prefix: "https://github.com/" + updateRepo + "/releases/download/",
		http:   &http.Client{Transport: &http.Transport{Proxy: updateProxy, TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: 30 * time.Second}},
	}
	if v := os.Getenv("DIRECTDROP_UPDATE_URL"); v != "" { // 只用于测试
		u.api, u.prefix = v, v[:strings.LastIndex(v, "/")+1]
	}
	return u
}

// updateProxy：很多人访问 GitHub 要经过代理软件，所以跟随系统的代理设置（Go 默认只看环境变量）。
func updateProxy(r *http.Request) (*url.URL, error) {
	if h := r.URL.Hostname(); h == "localhost" || net.ParseIP(h).IsLoopback() {
		return nil, nil
	}
	if p, err := http.ProxyFromEnvironment(r); p != nil || err != nil {
		return p, err
	}
	return parseProxy(platformProxySettings()), nil
}

// parseProxy 解析 scutil --proxy 的输出。
func parseProxy(s string) *url.URL {
	kv := map[string]string{}
	for _, l := range strings.Split(s, "\n") {
		if k, v, ok := strings.Cut(l, " : "); ok {
			kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	for _, p := range [][2]string{{"HTTPS", "http"}, {"SOCKS", "socks5"}} {
		if host, port := kv[p[0]+"Proxy"], kv[p[0]+"Port"]; kv[p[0]+"Enable"] == "1" && host != "" && port != "" {
			return &url.URL{Scheme: p[1], Host: net.JoinHostPort(host, port)}
		}
	}
	return nil
}

var versionRE = regexp.MustCompile(`^v?(\d{1,6})\.(\d{1,6})\.(\d{1,6})$`)

func parseVersion(s string) (v [3]int, ok bool) {
	m := versionRE.FindStringSubmatch(s)
	if m == nil {
		return v, false
	}
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v, true
}

func newerVersion(candidate, current string) bool {
	a, ok1 := parseVersion(candidate)
	b, ok2 := parseVersion(current)
	if !ok1 || !ok2 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func (u *updater) loop(ctx context.Context) {
	if version == devVersion && os.Getenv("DIRECTDROP_UPDATE_URL") == "" {
		return // 自己编译的开发版不提示
	}
	for wait := 15 * time.Second; sleep(ctx, wait); wait = updateInterval {
		if err := u.check(ctx); err != nil {
			log.Printf("检查更新: %v", err)
		}
	}
}

// check 查询最新版本。没有新版本或者安装包还没传完时都不提示。
func (u *updater) check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", u.api, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "DirectDrop")
	resp, err := u.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil // 还没有发布过任何版本
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub 返回 %s", resp.Status)
	}
	rel, err := u.parseRelease(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.busyLocked() || rel.asset == "" || !newerVersion(rel.version, version) {
		return nil
	}
	if u.st.State == "" || u.rel.version != rel.version {
		log.Printf("发现新版本 %s", rel.version)
	}
	u.rel = rel
	u.st = uiUpdate{State: upAvailable, Version: rel.version, CanInstall: rel.sha256 != "" && platformCanUpdate(),
		Notified: u.n.cfg.get().UpdateNotified == rel.version}
	u.n.hub.changed()
	return nil
}

func (u *updater) parseRelease(r io.Reader) (release, error) {
	var j struct {
		Tag    string `json:"tag_name"`
		Assets []struct {
			Name   string `json:"name"`
			URL    string `json:"browser_download_url"`
			Digest string `json:"digest"`
			Size   int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(r).Decode(&j); err != nil {
		return release{}, err
	}
	if _, ok := parseVersion(j.Tag); !ok {
		return release{}, fmt.Errorf("看不懂的版本号 %q", j.Tag)
	}
	rel := release{version: strings.TrimPrefix(j.Tag, "v"), page: "https://github.com/" + updateRepo + "/releases/tag/" + j.Tag}
	for _, a := range j.Assets {
		if a.Name != "DirectDrop-"+rel.version+".zip" || !strings.HasPrefix(a.URL, u.prefix) || a.Size <= 0 || a.Size > updateMaxSize {
			continue
		}
		rel.asset, rel.size = a.URL, a.Size
		if d, ok := strings.CutPrefix(a.Digest, "sha256:"); ok && len(d) == sha256.Size*2 {
			rel.sha256 = strings.ToLower(d)
		}
	}
	return rel, nil
}

func (u *updater) busyLocked() bool {
	return u.st.State == upDownloading || u.st.State == upInstalling || u.st.State == upRestarting
}

func (u *updater) ui() uiUpdate {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.st
}

func (u *updater) page() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.rel.page != "" {
		return u.rel.page
	}
	return "https://github.com/" + updateRepo + "/releases/latest"
}

func (u *updater) set(f func(*uiUpdate)) {
	u.mu.Lock()
	f(&u.st)
	u.mu.Unlock()
	u.n.hub.changed()
}

func (u *updater) notified() {
	u.set(func(s *uiUpdate) { s.Notified = true })
	u.n.cfg.setUpdateNotified(u.ui().Version)
}

// install 下载、核对、替换，然后让应用退出并由新版本接手。
func (u *updater) install(ctx context.Context, restart func()) error {
	u.mu.Lock()
	rel := u.rel
	if u.busyLocked() || u.st.State == "" {
		u.mu.Unlock()
		return nil
	}
	if !u.st.CanInstall {
		u.mu.Unlock()
		return errors.New("请到下载页手动更新")
	}
	u.st.State, u.st.Percent, u.st.Error = upDownloading, 0, ""
	u.mu.Unlock()
	u.n.hub.changed()
	go func() {
		err := platformInstallUpdate(rel.version, u.n.isNative(), func(zip string) error {
			if err := u.download(ctx, rel, zip); err != nil {
				return err
			}
			u.set(func(s *uiUpdate) { s.State = upInstalling })
			return nil
		})
		if err != nil {
			log.Printf("更新到 %s 失败: %v", rel.version, err)
			u.set(func(s *uiUpdate) { s.State, s.Error = upFailed, err.Error() })
			return
		}
		log.Printf("已更新到 %s，正在重新打开", rel.version)
		u.set(func(s *uiUpdate) { s.State = upRestarting })
		restart()
	}()
	return nil
}

func (u *updater) download(ctx context.Context, rel release, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", rel.asset, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "DirectDrop")
	resp, err := u.http.Do(req)
	if err != nil {
		log.Printf("下载更新: %v", err)
		return errors.New("连不上 GitHub，请稍后再试")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载失败（%s）", resp.Status)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	sum := sha256.New()
	var got int64
	last := -1
	buf := make([]byte, 128<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if got += int64(n); got > rel.size {
				return errors.New("下载的文件不对，已放弃")
			}
			sum.Write(buf[:n])
			if _, err := f.Write(buf[:n]); err != nil {
				return err
			}
			if p := int(got * 100 / rel.size); p != last {
				last = p
				u.set(func(s *uiUpdate) { s.Percent = p })
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Printf("下载更新: %v", err)
			return errors.New("下载中断，请再试一次")
		}
	}
	if got != rel.size || hex.EncodeToString(sum.Sum(nil)) != rel.sha256 {
		return errors.New("下载的文件校验不通过，已放弃")
	}
	return f.Close()
}
