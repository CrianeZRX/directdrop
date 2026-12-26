package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Device 是每台 Mac 放进 iCloud 云盘的“名片”：公钥 + 当前可能的网络地址。
// 能写入这个 iCloud 云盘的设备就是同一个 Apple ID 的设备，这是信任的来源。
type Device struct {
	Proto      int      `json:"proto"`
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Kind       string   `json:"kind"` // laptop | desktop
	PubKey     []byte   `json:"pubKey"`
	PunchKey   []byte   `json:"punchKey"`
	Candidates []string `json:"candidates"`
	NAT        string   `json:"nat"`
	Port       uint16   `json:"port,omitempty"` // 主套接字实际监听的端口
	Tailscale  bool     `json:"tailscale,omitempty"`
	Updated    int64    `json:"updated"`
}

const protoVersion = 1

func (d Device) valid() bool {
	return d.Proto == protoVersion && len(d.PubKey) == ed25519.PublicKeySize &&
		len(d.PunchKey) == 32 && d.ID == deviceID(d.PubKey)
}

// cloudStore 读写 iCloud 云盘里的名片目录。每台设备只写自己的那个文件，
// 所以文件本身不会产生冲突副本。但目录会：两台 Mac 在同步之前各自新建了 DirectDrop，
// iCloud 可能把其中一个改名成“DirectDrop 2”，所以所有以 DirectDrop 开头的目录都要看。
type cloudStore struct {
	base string // iCloud 云盘根目录，由系统创建
	home string

	mu           sync.Mutex
	files        map[string]*cardFile // 按路径
	seen         map[string]Device
	missingSince map[string]time.Time
	downloadAt   map[string]time.Time
}

// cardFile 是读过的一个名片文件。
type cardFile struct {
	dev     Device
	ok      bool
	mtime   time.Time
	size    int64
	readAt  time.Time
	reading bool
	problem string
}

const cloudDirName = "DirectDrop"

var errCloudOff = errors.New("找不到 iCloud 云盘。请在 系统设置 → Apple 账户 → iCloud 中打开“iCloud 云盘”")

func newCloudStore(base, home string) *cloudStore {
	return &cloudStore{
		base: base, home: home, files: map[string]*cardFile{}, seen: map[string]Device{},
		missingSince: map[string]time.Time{}, downloadAt: map[string]time.Time{},
	}
}

// dirs 返回现有的名片目录，没有改过名的排在最前面。
func (c *cloudStore) dirs() ([]string, error) {
	entries, err := os.ReadDir(c.base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errCloudOff
		}
		return nil, cloudAccessError(err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), cloudDirName) {
			out = append(out, filepath.Join(c.base, e.Name()))
		}
	}
	slices.Sort(out)
	return out, nil
}

// ownDir 是放自己名片的目录：已经有名片的那个优先，免得每次改名之后又新建一个。
func (c *cloudStore) ownDir(id string) (string, error) {
	dirs, err := c.dirs()
	if err != nil {
		return "", err
	}
	for _, d := range dirs {
		if cardIn(d, id) {
			return d, nil
		}
	}
	if len(dirs) > 0 {
		return dirs[0], nil
	}
	d := filepath.Join(c.base, cloudDirName)
	return d, cloudAccessError(os.MkdirAll(d, 0o755))
}

func cardIn(dir, id string) bool {
	for _, name := range []string{id + ".json", "." + id + ".json.icloud"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

func cloudAccessError(err error) error {
	if errors.Is(err, os.ErrPermission) {
		return errors.New("没有访问 iCloud 云盘的权限。请在 系统设置 → 隐私与安全性 → 文件与文件夹 中允许本应用访问 iCloud 云盘")
	}
	return err
}

// publish 写入自己的名片，返回它的位置。
func (c *cloudStore) publish(d Device) (string, error) {
	dir, err := c.ownDir(d.ID)
	if err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(d, "", " ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, d.ID+".json")
	// 临时文件放在 iCloud 之外，避免它也被同步。
	tmp := filepath.Join(c.home, "card.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return path, cloudAccessError(os.WriteFile(path, b, 0o600))
	}
	return path, nil
}

func (c *cloudStore) hasCard(id string) bool {
	dirs, _ := c.dirs()
	return slices.ContainsFunc(dirs, func(d string) bool { return cardIn(d, id) })
}

func (c *cloudStore) remove(id string) error {
	c.mu.Lock()
	delete(c.seen, id)
	delete(c.missingSince, id)
	c.mu.Unlock()
	dirs, err := c.dirs()
	if err != nil {
		return nil // 没有 iCloud 云盘，也就没有要删的名片
	}
	for _, d := range dirs {
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if got, _ := cardName(e.Name()); got == id && !e.IsDir() {
				if err := os.Remove(filepath.Join(d, e.Name())); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
		}
	}
	return nil
}

// remember 登记上次就认识的设备，这样它的名片如果已被删除，load 也能发现。
func (c *cloudStore) remember(d Device) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.seen[d.ID]; !ok {
		c.seen[d.ID] = d
	}
}

// cardName 从文件名里取出设备编号。iCloud 可能把重名的文件改成“编号 2.json”；
// macOS 13 及更早，没下载的文件显示为占位符“.编号.json.icloud”。
func cardName(name string) (id string, placeholder bool) {
	if s, ok := strings.CutSuffix(name, ".icloud"); ok && strings.HasPrefix(s, ".") {
		name, placeholder = s[1:], true
	}
	s, ok := strings.CutSuffix(name, ".json")
	if !ok {
		return "", false
	}
	id, _, _ = strings.Cut(s, " ")
	return id, placeholder
}

// load 返回全部有效名片。removed 是确认已经从 iCloud 删除的设备，
// pending 是 iCloud 里已经有、但还没下载到这台 Mac 的名片数。
func (c *cloudStore) load(self string) (devs []Device, removed []string, pending int, err error) {
	dirs, err := c.dirs()
	if err != nil {
		c.mu.Lock()
		clear(c.missingSince)
		c.mu.Unlock()
		return nil, nil, 0, err
	}
	devs, removed, pending = c.loadDirs(self, dirs)
	return devs, removed, pending, nil
}

func (c *cloudStore) loadDirs(self string, dirs []string) (devs []Device, removed []string, pending int) {
	// 目录没读全时仍接收可读的新名片，但不能据此判定其他设备已被删除。
	complete := true
	present, paths := map[string]bool{}, map[string]bool{}
	best := map[string]Device{}
	waiting := map[string]bool{}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			complete = false
			c.note(dir, cloudAccessError(err).Error())
			continue
		}
		for _, e := range entries {
			id, placeholder := cardName(e.Name())
			if id == "" || id == self || e.IsDir() {
				continue
			}
			present[id] = true
			path := filepath.Join(dir, e.Name())
			if placeholder {
				waiting[id] = true
				c.download(filepath.Join(dir, strings.TrimSuffix(e.Name()[1:], ".icloud")))
				continue
			}
			paths[path] = true
			fi, err := e.Info()
			if err != nil {
				complete = false
				continue
			}
			if fi.Size() > 64<<10 {
				continue
			}
			if platformDataless(fi) {
				waiting[id] = true
				c.download(path)
			}
			d, ok := c.read(path, fi)
			// 同一台设备可能有好几份（目录或文件被改过名），以最新的为准。
			if ok && d.ID != self && (best[d.ID].ID == "" || d.Updated > best[d.ID].Updated) {
				best[d.ID] = d
				present[d.ID] = true
			}
		}
	}
	for id := range waiting {
		if _, ok := best[id]; !ok {
			pending++
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	for p := range c.files {
		if complete && !paths[p] && !c.files[p].reading && c.files[p].ok {
			delete(c.files, p)
		}
	}
	for id, d := range best {
		c.seen[id] = d
	}
	for id, d := range c.seen {
		if !complete || present[id] {
			delete(c.missingSince, id)
			devs = append(devs, d)
			continue
		}
		// iCloud 更新文件时可能短暂消失，持续缺失一分钟才算真的删除。
		since, ok := c.missingSince[id]
		if !ok {
			since = time.Now()
			c.missingSince[id] = since
		}
		if time.Since(since) > time.Minute {
			delete(c.seen, id)
			delete(c.missingSince, id)
			removed = append(removed, id)
		} else {
			devs = append(devs, d)
		}
	}
	return devs, removed, pending
}

// read 读一个名片文件。没下载的文件要等 iCloud 下载，可能很久甚至永远没有结果，
// 所以只等一小会儿，不能让它挡住其他名片。
func (c *cloudStore) read(path string, fi os.FileInfo) (Device, bool) {
	c.mu.Lock()
	f := c.files[path]
	if f == nil {
		f = &cardFile{}
		c.files[path] = f
	}
	fresh := f.ok && f.mtime.Equal(fi.ModTime()) && f.size == fi.Size() && time.Since(f.readAt) < 30*time.Second
	if fresh || f.reading {
		defer c.mu.Unlock()
		return f.dev, f.ok
	}
	f.reading = true
	c.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		b, err := os.ReadFile(path)
		var d Device
		problem := ""
		switch {
		case err != nil:
			problem = "读取失败: " + err.Error()
		case json.NewDecoder(bytes.NewReader(b)).Decode(&d) != nil:
			problem = fmt.Sprintf("内容不完整（%d 字节）", len(b))
		case !d.valid():
			problem = "不是有效的名片"
		}
		c.mu.Lock()
		f.reading, f.readAt = false, time.Now()
		if problem == "" {
			f.dev, f.ok, f.mtime, f.size = d, true, fi.ModTime(), fi.Size()
		}
		c.mu.Unlock()
		c.note(path, problem)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		c.note(path, "正在等 iCloud 下载")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return f.dev, f.ok
}

// note 记下一个文件的问题，只在变化时写日志。
func (c *cloudStore) note(path, problem string) {
	c.mu.Lock()
	f := c.files[path]
	if f == nil {
		f = &cardFile{}
		c.files[path] = f
	}
	changed := f.problem != problem
	f.problem = problem
	c.mu.Unlock()
	if changed && problem != "" {
		rel, _ := filepath.Rel(c.base, path)
		log.Printf("iCloud 里的 %s: %s", rel, problem)
	}
}

func (c *cloudStore) download(path string) {
	c.mu.Lock()
	due := time.Since(c.downloadAt[path]) > 10*time.Second
	if due {
		c.downloadAt[path] = time.Now()
	}
	c.mu.Unlock()
	if due {
		platformCloudDownload(path)
	}
}

// describe 给“连接诊断”列出名片目录里到底有什么。
func (c *cloudStore) describe(self string) string {
	var b strings.Builder
	dirs, err := c.dirs()
	if err != nil {
		return "iCloud 云盘: " + err.Error() + "\n"
	}
	if len(dirs) == 0 {
		b.WriteString("iCloud 云盘里还没有 DirectDrop 文件夹\n")
	}
	for _, d := range dirs {
		entries, err := os.ReadDir(d)
		fmt.Fprintf(&b, "iCloud 文件夹 %s: %d 项 %s\n", filepath.Base(d), len(entries), errText(err))
		for _, e := range entries {
			id, placeholder := cardName(e.Name())
			if id == "" {
				continue
			}
			who := "其他 Mac"
			if id == self {
				who = "这台 Mac"
			}
			fmt.Fprintf(&b, "  %s（%s）", e.Name(), who)
			if fi, err := e.Info(); err == nil {
				fmt.Fprintf(&b, " %d 字节 %s", fi.Size(), fi.ModTime().Format(time.DateTime))
				if placeholder || platformDataless(fi) {
					b.WriteString(" 未下载")
				}
			}
			path := filepath.Join(d, e.Name())
			b.WriteString(" " + platformCloudItem(path).String())
			c.mu.Lock()
			if f := c.files[path]; f != nil && f.problem != "" {
				b.WriteString(" " + f.problem)
			}
			c.mu.Unlock()
			b.WriteString("\n")
		}
	}
	return b.String()
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// cloudItem 是系统给出的一个文件的 iCloud 同步状态。
type cloudItem struct {
	Ubiquitous, Uploaded, Uploading bool
	Error                           string
}

func (i cloudItem) String() string {
	switch {
	case i.Error != "":
		return "上传出错: " + i.Error
	case !i.Ubiquitous:
		return "同步状态未知"
	case i.Uploaded:
		return "已上传"
	case i.Uploading:
		return "正在上传"
	}
	return "等待上传"
}

// uiCloud 告诉界面自己的名片同步到了哪一步。State 为空表示系统没有给出状态。
type uiCloud struct {
	State   string `json:"state"` // uploading | uploaded | error
	Error   string `json:"error"`
	Since   int64  `json:"since"`   // 开始等待的时间
	Pending int    `json:"pending"` // 其他 Mac 的名片：iCloud 里已经有，还没下载下来
}
