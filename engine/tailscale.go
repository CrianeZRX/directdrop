package main

import (
	"encoding/json"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"
	"unicode"
)

// 100.64/10 也用于运营商 NAT。只有系统的 Tailscale 接口或本机客户端
// 确认了地址，才按 Tailscale 处理。它的 IPv6 属于 ULA，但不是局域网。
var tailV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")

func tailRange(ip netip.Addr) bool {
	return cgnatPrefix.Contains(ip.Unmap()) || tailV6.Contains(ip)
}

type tailMac struct {
	name string
	ips  []netip.Addr
}

// 快照只在本机内存里使用，不把同一网络的其他设备写入名片或日志。
type tailNetwork struct {
	local []netip.Addr
	macs  []tailMac
}

func (t *tailNetwork) active() bool { return t != nil && len(t.local) > 0 }

// 只在隧道接口存在时运行本机客户端。CLI 不可用时仍可用网卡地址配对。
func detectTailNetwork() *tailNetwork {
	t := new(tailNetwork)
	var possible []netip.Addr
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || !(strings.HasPrefix(i.Name, "utun") || i.Name == "tailscale0") {
			continue
		}
		var ips []netip.Addr
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if p, err := netip.ParsePrefix(a.String()); err == nil && tailRange(p.Addr()) {
				ips = append(ips, p.Addr().Unmap())
			}
		}
		possible = append(possible, ips...)
		if i.Name == "tailscale0" || slices.ContainsFunc(ips, tailV6.Contains) {
			t.local = append(t.local, ips...)
		}
	}
	if len(possible) > 0 {
		t.readStatus(platformTailStatus(), possible)
	}
	return t
}

func (t *tailNetwork) readStatus(data []byte, possible []netip.Addr) {
	type machine struct {
		UserID              uint64
		HostName, OS        string
		TailscaleIPs        []netip.Addr
		Tags                []string
		ShareeNode, Expired bool
	}
	var st struct {
		BackendState string
		TailscaleIPs []netip.Addr
		Self         machine
		Peer         map[string]machine
	}
	if json.Unmarshal(data, &st) != nil {
		return
	}
	if st.BackendState != "Running" {
		t.local = nil
		return
	}
	for _, ip := range st.TailscaleIPs {
		if tailRange(ip) && slices.Contains(possible, ip) && !slices.Contains(t.local, ip) {
			t.local = append(t.local, ip)
		}
	}
	if !t.active() || st.Self.UserID == 0 || len(st.Self.Tags) != 0 {
		return
	}
	for _, p := range st.Peer {
		if p.UserID != st.Self.UserID || p.ShareeNode || p.Expired || len(p.Tags) != 0 ||
			!(strings.EqualFold(p.OS, "macOS") || strings.EqualFold(p.OS, "darwin")) {
			continue
		}
		var ips []netip.Addr
		for _, ip := range p.TailscaleIPs {
			if tailRange(ip) && !slices.Contains(t.local, ip) {
				ips = append(ips, ip)
			}
		}
		if len(ips) > 0 {
			t.macs = append(t.macs, tailMac{p.HostName, ips})
		}
	}
}

func tailName(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, strings.TrimSuffix(strings.ToLower(s), ".local"))
}

// 旧连接码可能没有组网地址。仅向同一用户下唯一匹配的 Mac 发送
// 已配对设备的打洞包。名字仅用于选择路由，不能新增设备或替代双向 TLS。
func (t *tailNetwork) recoverRoutes(d Device, onlyPeer bool) []netip.AddrPort {
	if !t.active() || len(t.macs) == 0 {
		return nil
	}
	name := tailName(d.Name)
	var match []netip.Addr
	for _, m := range t.macs {
		if name != "" && name == tailName(m.name) {
			if match != nil {
				return nil
			}
			match = m.ips
		}
	}
	if match == nil && onlyPeer && len(t.macs) == 1 {
		match = t.macs[0].ips
	}
	port := d.Port
	if port == 0 {
		// 1.3.x 的名片没有单列主端口。内网候选用固定端口，物理网卡的旁路用端口 + 1。
		for _, s := range d.Candidates {
			if a, err := netip.ParseAddrPort(s); err == nil && a.Addr().IsPrivate() &&
				a.Port() >= 32768 && a.Port() < 48768 && (port == 0 || a.Port() < port) {
				port = a.Port()
			}
		}
	}
	if port == 0 {
		return nil
	}
	var out []netip.AddrPort
	for _, ip := range match {
		a := netip.AddrPortFrom(ip, port)
		if !slices.Contains(d.Candidates, a.String()) {
			out = append(out, a)
		}
	}
	return out
}

// 默认关闭。只修改 DirectDrop 的路由选择，不启动或停止系统 VPN。
func (n *Node) setTailscale(on bool) error {
	n.tailMu.Lock()
	if err := n.cfg.setTailscale(on); err != nil {
		n.tailMu.Unlock()
		return err
	}
	n.refreshTailLocked(true)
	n.refreshCard()
	n.tailMu.Unlock()
	for _, p := range n.peerList() {
		if s := p.session(); !on && s != nil && tailRange(s.remote().Addr()) {
			s.close("overlay disabled")
		}
		p.hurry()
	}
	return nil
}

// 组网内其他设备上线时本机接口未必有变化。
func (n *Node) refreshTail(changed bool) bool {
	n.tailMu.Lock()
	defer n.tailMu.Unlock()
	return n.refreshTailLocked(changed)
}

func (n *Node) refreshTailLocked(changed bool) bool {
	if !n.cfg.get().AllowTailscale {
		return n.tail.Swap(nil).active()
	}
	if !changed && time.Since(n.tailChecked) < time.Minute {
		return false
	}
	n.tailChecked = time.Now()
	next := detectTailNetwork()
	prev := n.tail.Swap(next)
	return prev == nil && next.active() || prev != nil && !slices.Equal(prev.local, next.local)
}

// 即使网卡很多或系统已经列出了八个 IPv6 地址，也保留主端口上的组网地址。
func (t *tailNetwork) prioritize(cands []string, port uint16) []string {
	// 过滤网卡枚举或 STUN 混入的组网地址，只写入允许且已确认的地址。
	cands = slices.DeleteFunc(cands, func(c string) bool {
		a, err := netip.ParseAddrPort(c)
		return err == nil && tailRange(a.Addr())
	})
	var preferred []string
	if t.active() && port != 0 {
		for _, ip := range t.local {
			preferred = append(preferred, netip.AddrPortFrom(ip, port).String())
		}
		slices.Sort(preferred)
	}
	slices.Sort(cands)
	all := append(preferred, slices.Compact(cands)...)
	return all[:min(len(all), 32)]
}
