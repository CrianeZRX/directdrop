package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
	Updated    int64    `json:"updated"`
}

const protoVersion = 1

func (d Device) valid() bool {
	return d.Proto == protoVersion && len(d.PubKey) == ed25519.PublicKeySize &&
		len(d.PunchKey) == 32 && d.ID == deviceID(d.PubKey)
}

// cloudStore 读写 iCloud 云盘里的名片目录。每台设备只写自己的那个文件，
// 所以不会产生 iCloud 冲突副本。
type cloudStore struct {
	base string // iCloud 云盘根目录，由系统创建
	dir  string
	home string

	mu           sync.Mutex
	seen         map[string]cachedCard
	missingSince map[string]time.Time
	downloadAt   map[string]time.Time
}

type cachedCard struct {
	dev    Device
	mtime  time.Time
	size   int64
	readAt time.Time
}

var errCloudOff = errors.New("找不到 iCloud 云盘。请在 系统设置 → Apple 账户 → iCloud 中打开“iCloud 云盘”")

func newCloudStore(base, home string) *cloudStore {
	return &cloudStore{
		base: base, dir: filepath.Join(base, "DirectDrop"), home: home,
		seen: map[string]cachedCard{}, missingSince: map[string]time.Time{}, downloadAt: map[string]time.Time{},
	}
}

func (c *cloudStore) ensureDir() error {
	if _, err := os.Stat(c.base); err != nil {
		if os.IsNotExist(err) {
			return errCloudOff
		}
		return cloudAccessError(err)
	}
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return cloudAccessError(err)
	}
	return nil
}

func cloudAccessError(err error) error {
	if errors.Is(err, os.ErrPermission) {
		return errors.New("没有访问 iCloud 云盘的权限。请在 系统设置 → 隐私与安全性 → 文件与文件夹 中允许本应用访问 iCloud 云盘")
	}
	return err
}

func (c *cloudStore) cardPath(id string) string { return filepath.Join(c.dir, id+".json") }

func (c *cloudStore) publish(d Device) error {
	if err := c.ensureDir(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(d, "", " ")
	if err != nil {
		return err
	}
	// 临时文件放在 iCloud 之外，避免它也被同步。
	tmp := filepath.Join(c.home, "card.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, c.cardPath(d.ID)); err != nil {
		os.Remove(tmp)
		return cloudAccessError(os.WriteFile(c.cardPath(d.ID), b, 0o600))
	}
	return nil
}

func (c *cloudStore) hasCard(id string) bool {
	if _, err := os.Lstat(c.cardPath(id)); err == nil {
		return true
	}
	_, err := os.Lstat(filepath.Join(c.dir, "."+id+".json.icloud"))
	return err == nil
}

func (c *cloudStore) remove(id string) error {
	c.mu.Lock()
	delete(c.seen, id)
	c.mu.Unlock()
	err := os.Remove(c.cardPath(id))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// remember 登记上次就认识的设备，这样它的名片如果已被删除，load 也能发现。
func (c *cloudStore) remember(d Device) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.seen[d.ID]; !ok {
		c.seen[d.ID] = cachedCard{dev: d}
	}
}

// load 返回目录里全部有效名片。removed 是确认已经从 iCloud 删除的设备。
func (c *cloudStore) load() (devs []Device, removed []string, err error) {
	if err := c.ensureDir(); err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return nil, nil, cloudAccessError(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	present := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		// macOS 13 及更早：未下载的文件显示为 .<名字>.icloud 占位符。
		// macOS 14 起是 dataless 文件，直接读取就会触发下载。
		if strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".json.icloud") {
			id := strings.TrimSuffix(strings.TrimPrefix(name, "."), ".json.icloud")
			present[id] = true
			if time.Since(c.downloadAt[id]) > 10*time.Second {
				c.downloadAt[id] = time.Now()
				platformCloudDownload(filepath.Join(c.dir, id+".json"))
			}
			continue
		}
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || e.IsDir() {
			continue
		}
		present[id] = true
		fi, err := e.Info()
		if err != nil || fi.Size() > 64<<10 {
			continue
		}
		old, hit := c.seen[id]
		if hit && old.mtime.Equal(fi.ModTime()) && old.size == fi.Size() && time.Since(old.readAt) < 30*time.Second {
			continue
		}
		b, err := os.ReadFile(filepath.Join(c.dir, name))
		if err != nil {
			continue
		}
		var d Device
		if json.NewDecoder(bytes.NewReader(b)).Decode(&d) != nil || !d.valid() || d.ID != id {
			continue
		}
		c.seen[id] = cachedCard{dev: d, mtime: fi.ModTime(), size: fi.Size(), readAt: time.Now()}
	}
	for id, card := range c.seen {
		if present[id] {
			delete(c.missingSince, id)
			devs = append(devs, card.dev)
			continue
		}
		// iCloud 更新文件时可能短暂消失，持续缺失一分钟才算真的删除。
		since, ok := c.missingSince[id]
		if !ok {
			c.missingSince[id] = time.Now()
			since = time.Now()
		}
		if time.Since(since) > time.Minute {
			delete(c.seen, id)
			delete(c.missingSince, id)
			removed = append(removed, id)
		} else {
			devs = append(devs, card.dev)
		}
	}
	return devs, removed, nil
}
