package main

import (
	"context"
	"log"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

// peer 是同一 Apple ID 下的另一台 Mac。没有连接时它不停打洞，连上后保持长连接，
// 所以真正发文件的时候不需要再等 iCloud。
type peer struct {
	n      *Node
	id     string
	ctx    context.Context
	cancel context.CancelFunc
	kick   chan struct{}

	mu        sync.Mutex
	dev       Device
	sess      *session
	observed  map[pathKey]time.Time // 对方的包实际来自哪里，可能不在名片上
	pings     map[uint64]pingRec
	paths     map[pathKey]time.Duration // 已验证双向可达的路径
	firstPath time.Time
	fastSince time.Time
	fastUntil time.Time
	birthday  bool
	extra     *endpoint // 对称型 NAT 下穿透成功的端口
	dialing   bool
	lastSeen  time.Time
	linked    bool // 刚用连接码加进来，还没有连上过
	codeOnly  bool // 只靠连接码认识，iCloud 里还没有它的名片
}

type pingRec struct {
	path pathKey
	at   time.Time
}

func newPeer(n *Node, d Device) *peer {
	ctx, cancel := context.WithCancel(n.ctx)
	return &peer{
		n: n, id: d.ID, dev: d, ctx: ctx, cancel: cancel, kick: make(chan struct{}, 1),
		observed: map[pathKey]time.Time{}, pings: map[uint64]pingRec{}, paths: map[pathKey]time.Duration{},
		fastSince: time.Now(), fastUntil: time.Now().Add(fastPeriod),
	}
}

const fastPeriod = 2 * time.Minute

func (p *peer) card() Device {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dev
}

func (p *peer) session() *session {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sess
}

func (p *peer) updateCard(d Device) bool {
	p.mu.Lock()
	// 连接码和 iCloud 都会带来名片，旧的不能盖掉新的。
	if d.Updated < p.dev.Updated && p.dev.Updated < time.Now().Add(10*time.Minute).Unix() {
		p.mu.Unlock()
		return false
	}
	same := d.Updated == p.dev.Updated && d.Name == p.dev.Name && slices.Equal(d.Candidates, p.dev.Candidates)
	p.dev = d
	p.mu.Unlock()
	if same {
		return false
	}
	log.Printf("%s 更新了地址: NAT=%s %s", d.Name, d.NAT, strings.Join(d.Candidates, " "))
	p.hurry()
	return true
}

func (p *peer) stop() {
	p.cancel()
	if s := p.session(); s != nil {
		s.close("removed")
	}
}

// hurry 让打洞进入快速模式：网络变化、对方更新名片、收到对方的包、用户点了重试。
func (p *peer) hurry() {
	p.mu.Lock()
	if now := time.Now(); now.After(p.fastUntil) {
		p.fastSince = now
	}
	p.fastUntil = time.Now().Add(fastPeriod)
	p.mu.Unlock()
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

// 编号小的一方负责发起 QUIC 连接，避免两边同时拨号产生两条连接。
func (p *peer) isDialer() bool { return p.n.id < p.id }

func (p *peer) run() {
	for {
		p.pingAll()
		p.maybeBirthday()
		p.dropStaleExtra()
		p.mu.Lock()
		connected := p.sess != nil
		wait := 10 * time.Second // 慢速模式也足以保住 NAT 上的洞
		if connected {
			wait = 20 * time.Second
		} else if time.Now().Before(p.fastUntil) {
			wait = 700 * time.Millisecond
		}
		p.mu.Unlock()
		select {
		case <-p.ctx.Done():
			return
		case <-p.kick:
			// 避免对方频繁触发时空转。
			if !sleep(p.ctx, 50*time.Millisecond) {
				return
			}
		case <-time.After(wait):
		}
	}
}

// endpoints：用来寻找这个对端的端口，不包括别人的专用端口。
func (p *peer) endpoints() []*endpoint {
	p.mu.Lock()
	extra := p.extra
	p.mu.Unlock()
	eps := slices.DeleteFunc(p.n.endpoints(), func(e *endpoint) bool { return !e.advertised() })
	if extra != nil {
		eps = append(eps, extra)
	}
	return eps
}

func (p *peer) pingAll() {
	eps := p.endpoints()
	p.mu.Lock()
	now := time.Now()
	for k, r := range p.pings {
		if now.Sub(r.at) > 10*time.Second {
			delete(p.pings, k)
		}
	}
	for k, at := range p.observed {
		if now.Sub(at) > 2*time.Minute {
			delete(p.observed, k)
		}
	}
	connected := p.sess != nil
	onLAN := connected && p.sess.isLAN()
	var addrs []netip.AddrPort
	for _, c := range p.dev.Candidates {
		if a, err := netip.ParseAddrPort(c); err == nil {
			addrs = append(addrs, a)
		}
	}
	var targets []pathKey
	for _, e := range eps {
		for _, a := range addrs {
			targets = append(targets, pathKey{e, a})
		}
	}
	for k := range p.observed {
		if slices.Contains(eps, k.ep) && !slices.Contains(targets, k) {
			targets = append(targets, k)
		}
	}
	if connected {
		// 已经连上就只找有没有更近的局域网路径，例如两台电脑回到了同一个家里。
		if onLAN {
			targets = nil
		}
		targets = slices.DeleteFunc(targets, func(k pathKey) bool { return !isLANAddr(k.addr.Addr()) })
	}
	p.mu.Unlock()
	for _, k := range targets {
		p.ping(k)
	}
}

func (p *peer) ping(k pathKey) {
	nonce := rand.Uint64()
	p.mu.Lock()
	p.pings[nonce] = pingRec{k, time.Now()}
	key := p.dev.PunchKey
	p.mu.Unlock()
	k.ep.write(buildPunch(punchPing, p.n.id, nonce, key), k.addr)
}

func (p *peer) onPunch(from pathKey, typ byte, nonce uint64) {
	p.mu.Lock()
	switch typ {
	case punchPing:
		_, known := p.observed[from]
		p.observed[from] = time.Now()
		key := p.dev.PunchKey
		connected := p.sess != nil
		p.mu.Unlock()
		from.ep.write(buildPunch(punchPong, p.n.id, nonce, key), from.addr)
		// 对方的包能进来，说明此刻从同一路径打回去最可能成功。
		if !known {
			p.ping(from)
			if !connected {
				p.hurry()
			}
		}
	case punchPong:
		r, ok := p.pings[nonce]
		// 应答可能从另一个地址回来（多网卡），以实际来源为准。
		if !ok || r.path.ep != from.ep {
			p.mu.Unlock()
			return
		}
		delete(p.pings, nonce)
		if len(p.paths) == 0 {
			p.firstPath = time.Now()
		}
		rtt := time.Since(r.at)
		if old, ok := p.paths[from]; !ok || rtt < old {
			p.paths[from] = rtt
		}
		start := p.isDialer() && !p.dialing && (p.sess == nil || !p.sess.isLAN() && isLANAddr(from.addr.Addr()))
		if start {
			p.dialing = true
		}
		p.mu.Unlock()
		if start {
			go p.dial()
		}
	default:
		p.mu.Unlock()
	}
}

// dial 稍等片刻收集所有可用路径，再从最好的开始拨。
func (p *peer) dial() {
	defer func() {
		p.mu.Lock()
		p.dialing = false
		clear(p.paths)
		p.mu.Unlock()
	}()
	if !sleep(p.ctx, 350*time.Millisecond) {
		return
	}
	type cand struct {
		k    pathKey
		cost time.Duration
	}
	var cands []cand
	p.mu.Lock()
	upgrade := p.sess != nil
	for k, rtt := range p.paths {
		if upgrade && !isLANAddr(k.addr.Addr()) {
			continue
		}
		cands = append(cands, cand{k, rtt + pathPenalty(k.addr.Addr())})
	}
	p.mu.Unlock()
	slices.SortFunc(cands, func(a, b cand) int { return int(a.cost - b.cost) })
	for _, c := range cands[:min(3, len(cands))] {
		ctx, cancel := context.WithTimeout(p.ctx, 6*time.Second)
		conn, err := c.k.ep.tr.Dial(ctx, net.UDPAddrFromAddrPort(c.k.addr), p.n.clientTLS(p.id), quicConfig())
		if err != nil {
			cancel()
			log.Printf("连接 %s 经 %s 失败: %v", p.card().Name, c.k.addr, err)
			continue
		}
		ctl, err := conn.OpenStreamSync(ctx)
		cancel()
		if err != nil {
			conn.CloseWithError(2, "no control stream")
			continue
		}
		p.attach(newSession(p, conn, ctl, c.k.ep))
		return
	}
}

// attach 启用新会话并替换旧的。旧会话上未完成的传输会在新会话上续传。
func (p *peer) attach(s *session) {
	p.mu.Lock()
	old := p.sess
	p.sess = s
	p.lastSeen = time.Now()
	wasLinked := p.linked
	p.linked = false
	p.mu.Unlock()
	if wasLinked {
		p.n.savePeers()
	}
	if old != nil {
		old.close("replaced")
	}
	log.Printf("已连接 %s：%s %s", p.card().Name, s.pathLabel(), s.remote())
	p.n.hub.changed()
	go s.run()
}

func (p *peer) detach(s *session, reason error) {
	p.mu.Lock()
	current := p.sess == s
	if current {
		p.sess = nil
		p.lastSeen = time.Now()
	}
	p.mu.Unlock()
	if current {
		log.Printf("与 %s 的连接断开: %v", p.card().Name, reason)
		p.hurry()
	}
	p.n.hub.changed()
}

var (
	cgnatPrefix  = netip.MustParsePrefix("100.64.0.0/10") // 运营商级 NAT，也是 Tailscale 的地址段
	fakeipPrefix = netip.MustParsePrefix("198.18.0.0/15")
)

func isLANAddr(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLoopback()
}

// pathPenalty：延迟接近时优先真正的直连，而不是套了一层 VPN 的路径。
func pathPenalty(a netip.Addr) time.Duration {
	if cgnatPrefix.Contains(a) || fakeipPrefix.Contains(a) {
		return 40 * time.Millisecond
	}
	return 0
}

// ui 给出界面需要的信息。连不上时用一句人话说明原因和办法。
func (p *peer) ui(myNAT string) uiPeer {
	p.mu.Lock()
	defer p.mu.Unlock()
	u := uiPeer{ID: p.id, Name: p.dev.Name, Kind: p.dev.Kind}
	if !p.lastSeen.IsZero() {
		u.LastSeen = p.lastSeen.UnixMilli()
	}
	if p.sess != nil {
		u.Online = true
		u.Path = p.sess.pathLabel()
		u.RTT = p.sess.rtt().Milliseconds()
		u.Lanes = p.sess.laneCount()
		return u
	}
	bothHard := myNAT == "symmetric" && p.dev.NAT == "symmetric"
	recent := time.Since(time.Unix(p.dev.Updated, 0)) < cardHeartbeat+3*time.Minute
	trying := time.Now().Before(p.fastUntil)
	switch took := time.Since(p.fastSince); {
	case p.linked:
		u.Hint = "half"
	case trying && took < 15*time.Second:
		u.Hint = "connecting"
	case recent && bothHard:
		u.Hint = "blocked"
	case trying && recent:
		u.Hint = "connecting"
	case recent:
		u.Hint = "unreachable"
	default:
		u.Hint = "offline"
	}
	return u
}
