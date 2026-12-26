package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sync"
)

// Config 是本机私有配置，只存在本机，不进 iCloud。
type Config struct {
	Seed     []byte `json:"seed"`     // ed25519 私钥种子
	PunchKey []byte `json:"punchKey"` // 校验打洞包用的 HMAC 密钥
	Port     int    `json:"port"`     // 固定端口，重启后 NAT 映射更容易保持
	Dest     string `json:"dest"`     // 接收目录
	LoginSet bool   `json:"loginSet"` // 已经替用户打开过一次“开机自动启动”

	AllowTailscale bool   `json:"allowTailscale,omitempty"`
	UpdateNotified string `json:"updateNotified,omitempty"` // 已经发过系统通知的新版本
}

type configStore struct {
	mu   sync.Mutex
	path string
	c    Config
}

func loadConfig(home, defaultDest string) (*configStore, error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, err
	}
	s := &configStore{path: filepath.Join(home, "config.json")}
	b, err := os.ReadFile(s.path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &s.c); err != nil {
			return nil, fmt.Errorf("配置文件损坏 (%s): %w", s.path, err)
		}
	case !os.IsNotExist(err):
		return nil, err
	}
	changed := false
	if len(s.c.Seed) != ed25519.SeedSize {
		s.c.Seed = randomBytes(ed25519.SeedSize)
		changed = true
	}
	if len(s.c.PunchKey) != 32 {
		s.c.PunchKey = randomBytes(32)
		changed = true
	}
	if s.c.Port == 0 {
		n, _ := rand.Int(rand.Reader, big.NewInt(16000))
		s.c.Port = 32768 + int(n.Int64())
		changed = true
	}
	if s.c.Dest == "" {
		s.c.Dest = defaultDest
		changed = true
	}
	if changed {
		if err := s.save(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *configStore) save() error { return writeJSONAtomic(s.path, s.c) }

func (s *configStore) get() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.c
}

func (s *configStore) setDest(dest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.c.Dest = dest
	return s.save()
}

func (s *configStore) setUpdateNotified(v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.c.UpdateNotified = v
	s.save()
}

func (s *configStore) setTailscale(on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.c.AllowTailscale
	s.c.AllowTailscale = on
	if err := s.save(); err != nil {
		s.c.AllowTailscale = old
		return err
	}
	return nil
}

func (s *configStore) markLoginSet() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.c.LoginSet = true
	s.save()
}

func (c Config) publicKey() ed25519.PublicKey   { return c.privateKey().Public().(ed25519.PublicKey) }
func (c Config) privateKey() ed25519.PrivateKey { return ed25519.NewKeyFromSeed(c.Seed) }

// deviceID 由公钥推导，因此名片里的 ID 不能冒充别的设备。
func deviceID(pub ed25519.PublicKey) string {
	h := sha256.Sum256(pub)
	return hex.EncodeToString(h[:16])
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

func writeJSONAtomic(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b)
}

func writeFileAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
