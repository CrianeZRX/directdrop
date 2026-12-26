package main

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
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

	mu           sync.Mutex
	dev          Device
	sess         *session
	observed     map[pathKey]time.Time // 对方的包实际来自哪里，可能不在名片上
	pings        map[uint64]pingRec
	paths        map[pathKey]time.Duration // 已验证双向可达的路径
	firstPath    time.Time
	fastSince    time.Time
	fastUntil    time.Time
	birthday     bool
	extra        *endpoint // 对称型 NAT 下穿透成功的端口
	dialing      bool
	lastSeen     time.Time
	linked       bool      // 刚用连接码加进来，还没有连上过
	heard        time.Time // 上一次收到对方的打洞包：它在线，并且有这台 Mac 的名片
	interest     time.Time // 最近一次有理由相信能连上：新名片、连接码、对方的包、用户要求
	burstAt      int64     // 上一次进入的约定时段
	sprayed      bool      // 这一轮已经撞过端口了
	rare         bool      // 很久没有对方的消息，少发一些包
	lastRecovery time.Time // 上一次用本机 Tailscale 的同账户 Mac 地址尝试重连
	codeOnly     bool      // 只靠连接码认识，iCloud 里还没有它的名片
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
		fastSince: time.Now(), fastUntil: time.Now().Add(fastPeriod), interest: time.Now(),
	}
}

var fastPeriod = 2 * time.Minute

// 严格的网络之间，只有两边在同一时刻一起发包才打得通。两台 Mac 没有别的办法商量时间，
// 所以约定：每逢整两分钟（按各自的时钟，差几秒没关系）一起用力 burstLen 这么久。
// 很久没有对方的消息后改成每十分钟一次，免得对方关机时白白发包。
var (
	burstLen         = 50 * time.Second
	burstEvery int64 = 120 // 秒
)

const (
	burstRare     = 600
	burstRareLen  = 25 * time.Second
	interestLasts = 30 * time.Minute
)

func init() { // 只用于测试：把这几个时间缩短，写成“快速模式秒数,时段间隔秒数,时段长度秒数”
	var fast, every, length int64
	if n, _ := fmt.Sscanf(os.Getenv("DIRECTDROP_TEST_TIMING"), "%d,%d,%d", &fast, &every, &length); n == 3 {
		fastPeriod, burstEvery, burstLen = time.Duration(fast)*time.Second, every, time.Duration(length)*time.Second
	}
}

// burstStart 返回 now 所在的约定时段的起点；不在时段里时返回下一个时段还有多久。
func burstStart(now time.Time, every int64, length time.Duration) (start time.Time, in bool, wait time.Duration) {
	s := now.Unix() - now.Unix()%every
	start = time.Unix(s, 0)
	if now.Sub(start) < length {
		return start, true, 0
	}
	return start, false, start.Add(time.Duration(every) * time.Second).Sub(now)
}

// hasPublic：这些地址里有没有别的网络也能找到的。没有的话，只有同一个局域网里的 Mac 连得上。
func hasPublic(cands []string) bool {
	for _, c := range cands {
		a, err := netip.ParseAddrPort(c)
		if err != nil {
			continue
		}
		if ip := a.Addr().Unmap(); isPublicIPv4(ip) || ip.Is6() && ip.IsGlobalUnicast() && !ip.IsPrivate() {
			return true
		}
	}
	return false
}

// joinBurst 在约定的时段里进入快速模式，返回离下一个时段还有多久。
func (p *peer) joinBurst(now time.Time) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	every, length := burstEvery, burstLen
	p.rare = now.Sub(p.interest) > interestLasts
	if p.rare {
		every, length = burstRare, burstRareLen
	}
	start, in, wait := burstStart(now, every, length)
	if !in || p.sess != nil {
		return wait
	}
	if p.burstAt != start.Unix() {
		p.burstAt = start.Unix()
		p.sprayed = false
		if now.After(p.fastUntil) {
			p.fastSince = start
		}
		if end := start.Add(length); end.After(p.fastUntil) {
			p.fastUntil = end
		}
	}
	return length
}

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
	same := d.Updated == p.dev.Updated && d.Name == p.dev.Name && sameRoutes(d, p.dev)
	p.dev = d
	if !same {
		p.interest = time.Now()
	}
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
	p.interest = time.Now()
	if now := time.Now(); now.After(p.fastUntil) {
		p.fastSince = now
		p.sprayed = false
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
		next := p.joinBurst(time.Now())
		p.pingAll()
		p.maybeBirthday()
		p.dropStaleExtra()
		p.mu.Lock()
		connected := p.sess != nil
		wait := min(10*time.Second, next+50*time.Millisecond) // 慢速模式也足以保住 NAT 上的洞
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
	tail := p.n.tail.Load()
	p.n.mu.Lock()
	onlyPeer := len(p.n.peers) == 1
	p.n.mu.Unlock()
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
	if !connected && tail.active() && now.Sub(p.lastRecovery) >= 15*time.Second {
		p.lastRecovery = now
		addrs = append(addrs, tail.recoverRoutes(p.dev, onlyPeer)...)
	}
	var targets []pathKey
	for _, e := range eps {
		for _, a := range addrs {
			// 绑定物理网卡的旁路不能通过虚拟网卡到达对方。
			if tailRange(a.Addr()) && (e.kind != epMain || !tail.active()) {
				continue
			}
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
	if tailRange(k.addr.Addr()) && !p.n.tail.Load().active() {
		return
	}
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
		if p.heard.IsZero() {
			log.Printf("第一次收到 %s 的包，来自 %s", p.dev.Name, from.addr)
		}
		p.heard = time.Now()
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
		p.heard = time.Now()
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
		k        pathKey
		priority int
		cost     time.Duration
	}
	var cands []cand
	p.mu.Lock()
	upgrade := p.sess != nil
	for k, rtt := range p.paths {
		if upgrade && !isLANAddr(k.addr.Addr()) {
			continue
		}
		cands = append(cands, cand{k, pathPriority(k.addr.Addr(), p.n.tail.Load().active()), rtt})
	}
	p.mu.Unlock()
	slices.SortFunc(cands, func(a, b cand) int {
		if a.priority != b.priority {
			return a.priority - b.priority
		}
		return int(a.cost - b.cost)
	})
	for _, c := range cands[:min(3, len(cands))] {
		if tailRange(c.k.addr.Addr()) && !p.n.tail.Load().active() {
			continue
		}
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
	if tailRange(s.remote().Addr()) && !p.n.tail.Load().active() {
		p.mu.Unlock()
		s.close("overlay disabled")
		return
	}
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
	return (a.IsPrivate() && !tailV6.Contains(a)) || a.IsLinkLocalUnicast() || a.IsLoopback()
}

// 同一局域网优先。跨网时优先使用已验证可达的 Tailscale 路径，
// 它的地址不随外部网络切换。没有组网路径时仍支持原有的公网直连。
func pathPriority(a netip.Addr, tailActive bool) int {
	switch {
	case isLANAddr(a):
		return 0
	case tailActive && tailRange(a):
		return 1
	case tailRange(a) || fakeipPrefix.Contains(a):
		return 3
	default:
		return 2
	}
}

// ui 给出界面需要的信息。连不上时用一句人话说明原因和办法。
func (p *peer) ui(myNAT string, myPublic bool) uiPeer {
	p.mu.Lock()
	defer p.mu.Unlock()
	u := uiPeer{ID: p.id, Name: p.dev.Name, Kind: p.dev.Kind,
		CodeOnly: p.codeOnly, CardUpdated: time.Unix(p.dev.Updated, 0).UnixMilli(), Tailscale: p.dev.Tailscale}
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
	// 对方在线的证据：名片刚更新过（靠 iCloud），或者刚收到过它的包。
	// 只靠连接码认识的设备没有名片更新可看，一开始先当它在线。
	recent := time.Since(time.Unix(p.dev.Updated, 0)) < cardHeartbeat+3*time.Minute ||
		time.Since(p.heard) < 3*time.Minute || p.linked && time.Since(p.interest) < interestLasts
	trying := time.Now().Before(p.fastUntil)
	switch took := time.Since(p.fastSince); {
	case trying && took < 15*time.Second:
		u.Hint = "connecting"
	case !myPublic:
		u.Hint = "nonet" // 这台 Mac 探测不到自己的公网地址
	case recent && !hasPublic(p.dev.Candidates):
		u.Hint = "peernonet"
	case recent && bothHard:
		u.Hint = "blocked"
	case p.linked && p.heard.IsZero():
		u.Hint = "silent" // 用了连接码，但从没收到过对方的包
	case recent:
		u.Hint = "unreachable"
	default:
		u.Hint = "offline"
	}
	return u
}
