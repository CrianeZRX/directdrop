package main

// 连接码：不经过 iCloud，直接把两台 Mac 的名片互相交给对方。
// iCloud 同步可能要等很久，两台 Mac 各自拷贝、粘贴一次连接码就能马上连上。
//
// 连接码就是本机的名片，不是密码：别人拿到它也连不进来，因为这台 Mac 还没有对方的名片。

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"regexp"
	"strings"
	"time"
)

const linkPrefix = "DirectDrop-"

var linkPattern = regexp.MustCompile(linkPrefix + `([A-Za-z0-9_\-\s]+)`)

func encodeLink(d Device) string {
	b, _ := json.Marshal(d)
	sum := sha256.Sum256(b)
	var z bytes.Buffer
	w, _ := flate.NewWriter(&z, flate.BestCompression)
	w.Write(b)
	w.Close()
	return linkPrefix + base64.RawURLEncoding.EncodeToString(append(sum[:4], z.Bytes()...))
}

// decodeLink 从粘贴进来的文字里找出连接码。聊天软件可能会加上别的话或者换行。
func decodeLink(s string) (Device, error) {
	var d Device
	m := linkPattern.FindStringSubmatch(s)
	if m == nil {
		return d, errors.New("这不是 DirectDrop 的连接码")
	}
	bad := errors.New("连接码不完整，请在另一台 Mac 上重新拷贝")
	// 连接码后面可能跟着别的英文，逐段去掉再试。
	parts := strings.Fields(m[1])
	for n := len(parts); n > 0; n-- {
		raw, err := base64.RawURLEncoding.DecodeString(strings.Join(parts[:n], ""))
		if err != nil || len(raw) < 5 {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(raw[4:])), 64<<10))
		if sum := sha256.Sum256(b); err != nil || !bytes.Equal(sum[:4], raw[:4]) {
			continue
		}
		if json.Unmarshal(b, &d) != nil || !d.valid() || len(d.Candidates) > 64 {
			return Device{}, errors.New("这个连接码来自不兼容的版本，请把两台 Mac 都更新到最新版本")
		}
		return d, nil
	}
	return d, bad
}

// linkCode 返回这台 Mac 现在的连接码。
func (n *Node) linkCode() (string, error) {
	n.mu.Lock()
	d := n.self
	n.mu.Unlock()
	if d.ID == "" {
		return "", errors.New("还在准备，请过几秒再试")
	}
	d.Updated = time.Now().Unix()
	return encodeLink(d), nil
}

// link 用另一台 Mac 的连接码认识它。
func (n *Node) link(code string) (Device, error) {
	d, err := decodeLink(code)
	if err != nil {
		return d, err
	}
	if d.ID == n.id {
		return d, errors.New("这是这台 Mac 自己的连接码。要粘贴的是另一台 Mac 的")
	}
	log.Printf("收到 %s (%s) 的连接码", d.Name, d.ID[:8])
	isNew := n.peer(d.ID) == nil
	n.upsertPeer(d)
	if p := n.peer(d.ID); p != nil {
		p.mu.Lock()
		p.codeOnly = p.codeOnly || isNew
		p.linked = p.lastSeen.IsZero() && p.sess == nil
		p.heard = time.Time{}
		p.mu.Unlock()
		n.savePeers()
		p.hurry()
	}
	n.hub.changed()
	return d, nil
}
