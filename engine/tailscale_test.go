package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestTailRecovery(t *testing.T) {
	status := []byte(`{"BackendState":"Running","TailscaleIPs":["100.88.0.1"],"Self":{"UserID":7},"Peer":{
		"mac":{"UserID":7,"HostName":"My-Mac.local","OS":"macOS","TailscaleIPs":["100.88.0.2","fd7a:115c:a1e0::2","192.168.0.1"]},
		"other":{"UserID":8,"OS":"macOS","TailscaleIPs":["100.88.0.3"]},
		"shared":{"UserID":7,"OS":"macOS","ShareeNode":true,"TailscaleIPs":["100.88.0.4"]},
		"phone":{"UserID":7,"OS":"iOS","TailscaleIPs":["100.88.0.5"]},
		"old":{"UserID":7,"OS":"macOS","Expired":true,"TailscaleIPs":["100.88.0.6"]},
		"tagged":{"UserID":7,"OS":"macOS","Tags":["tag:ci"],"TailscaleIPs":["100.88.0.7"]}
	}}`)
	var ts tailNetwork
	ts.readStatus(status, []netip.Addr{netip.MustParseAddr("100.88.0.1")})
	if !ts.active() || len(ts.macs) != 1 {
		t.Fatal("应当只使用同账户下的 Mac")
	}
	d := Device{Name: "My Mac", Candidates: []string{"203.0.113.9:30000", "192.168.0.4:41001", "192.168.0.4:41000"}}
	expect := []netip.AddrPort{netip.MustParseAddrPort("100.88.0.2:41000"), netip.MustParseAddrPort("[fd7a:115c:a1e0::2]:41000")}
	if got := ts.recoverRoutes(d, false); !slices.Equal(got, expect) {
		t.Fatalf("旧连接码恢复结果 %v", got)
	}
	d.Name = "另一台 Mac"
	if len(ts.recoverRoutes(d, false)) != 0 || !slices.Equal(ts.recoverRoutes(d, true), expect) {
		t.Fatal("名称不符时只允许一对一匹配")
	}
	d.Port = 42000
	d.Candidates = []string{"100.88.0.2:42000"}
	if got := ts.recoverRoutes(d, true); len(got) != 1 || got[0].Port() != 42000 || !got[0].Addr().Is6() {
		t.Fatal("应使用明确的主端口并跳过重复地址")
	}
	ts.macs = append(ts.macs, ts.macs[0])
	d.Name = "my mac"
	if len(ts.recoverRoutes(d, true)) != 0 {
		t.Fatal("同名 Mac 有歧义时不能猜测")
	}
	var other tailNetwork
	other.readStatus(status, []netip.Addr{netip.MustParseAddr("100.88.0.10")})
	if other.active() || len(other.macs) > 0 {
		t.Fatal("运营商共享地址被当成了 Tailscale")
	}
}

func TestTailAddressPriority(t *testing.T) {
	ts := tailNetwork{local: []netip.Addr{netip.MustParseAddr("100.88.0.1"), netip.MustParseAddr("fd7a:115c:a1e0::1")}}
	var cands []string
	for i := 1; i <= 40; i++ {
		cands = append(cands, fmt.Sprintf("10.0.0.%d:40000", i))
	}
	cands = append(cands, "100.88.0.1:40000")
	got := ts.prioritize(cands, 40000)
	if len(got) != 32 || got[0] != "100.88.0.1:40000" || got[1] != "[fd7a:115c:a1e0::1]:40000" {
		t.Fatalf("长名片丢失了组网地址: %v", got)
	}
	if isLANAddr(ts.local[1]) || hasPublic(got[:2]) || !isLANAddr(netip.MustParseAddr("fd00::1")) {
		t.Fatal("混淆了组网、局域网和公网")
	}
}

func TestSessionRoutes(t *testing.T) {
	n := &Node{home: t.TempDir(), hub: newHub()}
	d := testDevice(t)
	p := &peer{n: n, dev: d, id: d.ID, codeOnly: true}
	n.peers = map[string]*peer{d.ID: p}
	s := &session{p: p}
	p.sess = s
	r := &routeUpdate{Candidates: []string{"100.88.0.2:43000"}, Port: 43000, NAT: "unknown", Tailscale: true, Updated: time.Now().Unix()}
	(&session{p: p}).receiveRoutes(r)
	if p.dev.Updated != 1 {
		t.Fatal("已替换的会话不应覆盖地址")
	}
	s.receiveRoutes(r)
	var saved []savedPeer
	b, err := os.ReadFile(filepath.Join(n.home, "peers.json"))
	if err != nil || json.Unmarshal(b, &saved) != nil || len(saved) != 1 {
		t.Fatal("地址没有持久化")
	}
	got := saved[0]
	if !got.CodeOnly || got.ID != d.ID || !bytes.Equal(got.PunchKey, d.PunchKey) || !bytes.Equal(got.PubKey, d.PubKey) || got.Port != r.Port || !got.Tailscale || !slices.Equal(got.Candidates, r.Candidates) {
		t.Fatal("更新地址应保留原设备身份与配对来源")
	}
	if p.updateCard(d) {
		t.Fatal("旧 iCloud 名片覆盖了新地址")
	}
	bad := *r
	bad.Updated--
	bad.Port = 41000
	bad.Tailscale = false
	s.receiveRoutes(&bad)
	if p.dev.Port != r.Port {
		t.Fatal("过期的网络信息覆盖了新地址")
	}
	for _, a := range []string{"127.0.0.1:1", "[::]:43", "bad", "100.88.0.1:0", "[fe80::1%utun0]:32", "224.0.0.1:2468"} {
		bad.Candidates = []string{a}
		if bad.valid() {
			t.Fatalf("接受了无效候选 %q", a)
		}
	}
}

func TestPathPriority(t *testing.T) {
	lan := netip.MustParseAddr("192.168.0.4")
	wan := netip.MustParseAddr("203.0.113.1")
	for _, addr := range []string{"100.88.0.2", "fd7a:115c:a1e0::2"} {
		via := netip.MustParseAddr(addr)
		if pathPriority(lan, true) >= pathPriority(via, true) || pathPriority(via, true) >= pathPriority(wan, true) || pathPriority(via, false) <= pathPriority(wan, false) {
			t.Fatal("路径优先级错误", addr)
		}
	}
}

func TestTailOptIn(t *testing.T) {
	home := t.TempDir()
	store, err := loadConfig(home, home)
	if err != nil {
		t.Fatal(err)
	}
	if store.get().AllowTailscale {
		t.Fatal("首次使用组网功能应关闭")
	}
	cs := []string{"100.88.0.2:45001", "[fd7a:115c:a1e0::1]:45001", "10.0.1.2:45001", "203.0.113.2:45001"}
	if got := (*tailNetwork)(nil).prioritize(cs, 45001); !slices.Equal(got, []string{"10.0.1.2:45001", "203.0.113.2:45001"}) {
		t.Fatalf("未开启时名片应该只包含直接地址，得到 %v", got)
	}
	for _, on := range []bool{true, false} {
		if err := store.setTailscale(on); err != nil {
			t.Fatal(err)
		}
		again, err := loadConfig(home, home)
		if err != nil || again.get().AllowTailscale != on {
			t.Fatal("选项未保存")
		}
	}
}
