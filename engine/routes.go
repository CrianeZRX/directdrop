package main

import (
	"net/netip"
	"slices"
	"time"
)

// 认证后仅同步网络信息，不允许通过会话替换配对密钥或注册其他设备。
// 老版本和未知的控制消息兼容，继续使用原有的名片与连接码。
type routeUpdate struct {
	Candidates []string `json:"candidates"`
	Port       uint16   `json:"port"`
	NAT        string   `json:"nat"`
	Tailscale  bool     `json:"tailscale"`
	Updated    int64    `json:"updated"`
}

func sameRoutes(a, b Device) bool {
	return a.Port == b.Port && a.NAT == b.NAT && a.Tailscale == b.Tailscale && slices.Equal(a.Candidates, b.Candidates)
}

func (s *session) viaTailscale() bool {
	return tailRange(s.remote().Addr()) && s.p.n.tail.Load().active()
}

func (s *session) notifyRoutes() {
	select {
	case s.routeChanged <- struct{}{}:
	default:
	}
}

func (s *session) shareRoutes() {
	n := s.p.n
	for {
		n.mu.Lock()
		d := n.self
		n.mu.Unlock()
		if d.Port != 0 && len(d.Candidates) != 0 {
			r := &routeUpdate{Candidates: d.Candidates, Port: d.Port, NAT: d.NAT, Tailscale: d.Tailscale, Updated: time.Now().Unix()}
			if s.send(msg{T: "routes", Routes: r}) != nil {
				return
			}
		}
		select {
		case <-s.conn.Context().Done():
			return
		case <-s.routeChanged:
		}
	}
}

func (r *routeUpdate) valid() bool {
	if r == nil || r.Port == 0 || len(r.Candidates) == 0 || len(r.Candidates) > 32 ||
		r.Updated <= 0 || r.Updated > time.Now().Add(10*time.Minute).Unix() ||
		(r.NAT != "unknown" && natRank(r.NAT) == 0) {
		return false
	}
	hasTail := false
	for _, c := range r.Candidates {
		a, err := netip.ParseAddrPort(c)
		if err != nil || a.Port() == 0 || a.Addr().Zone() != "" {
			return false
		}
		ip := a.Addr().Unmap()
		if ip.IsLoopback() || ip.IsMulticast() || ip.IsUnspecified() || ip.Is6() && ip.IsLinkLocalUnicast() {
			return false
		}
		hasTail = hasTail || tailRange(ip) && a.Port() == r.Port
	}
	return !r.Tailscale || hasTail
}

func (s *session) receiveRoutes(r *routeUpdate) {
	if !r.valid() {
		return
	}
	p := s.p
	p.mu.Lock()
	if p.sess != s || r.Updated < p.dev.Updated && p.dev.Updated < time.Now().Add(10*time.Minute).Unix() {
		p.mu.Unlock()
		return
	}
	p.dev.Candidates, p.dev.Port, p.dev.NAT = r.Candidates, r.Port, r.NAT
	p.dev.Updated, p.dev.Tailscale = r.Updated, r.Tailscale
	p.mu.Unlock()
	p.n.savePeers()
	p.n.hub.changed()
	p.hurry()
}
