package main

import (
	"context"
	"errors"
	"log"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/apernet/quic-go"
)

// 并发通道（lane）：同一对设备之间额外的 QUIC 连接，每条都有自己的 UDP 端口。
//
// 为什么有用：
//   - 很多运营商按“单条 UDP 流”限速，多开几条流，总速度就成倍上去；
//   - 一条 QUIC 连接的加解密只用得上一个 CPU 核，千兆以上的局域网要多条连接才跑得满。
//
// 为什么要动态：瓶颈如果是带宽本身（比如上行只有 30 Mbps），多开没有任何好处，
// 只会挤占同一网络里其他人的流量。所以每加一条都实测，速度明显提高才留下，否则撤回。

const (
	maxLanes     = 6
	slotsPerLane = 2 // 每条通道同时发送的块数；两块就足以让通道不空转
	laneIdle     = 15 * time.Second

	msgLaneOpen  = "lane-open"
	msgLaneOK    = "lane-ok"
	msgLaneNo    = "lane-no"
	msgLaneClose = "lane-close"
)

type lane struct {
	id   int // 0 是主通道
	conn *quic.Conn
	ep   *endpoint // 主通道为 nil
	mine bool      // 由本机的调节器打开
	busy int       // 正在发送的块数
	dead bool      // 不再分配新的块
}

type laneSetup struct {
	id    int
	reply chan msg            // 发起方：对方的答复
	pong  chan netip.AddrPort // 发起方：打洞成功的对端地址
	conn  chan *quic.Conn     // 应答方：对方拨进来的连接
}

// errLaneLater：这一次没开成，但过一会儿可以再试（区别于 errNoLanes：这条线路不适合多开）。
var errLaneLater = errors.New("没查到新端口的公网地址")

const laneLater = "later"

var errNoLanes = errors.New("这条路径不支持并发通道")

func laneConfig() *quic.Config {
	c := quicConfig()
	c.MaxIdleTimeout = 8 * time.Second // 通道坏了要尽快发现，块会换一条通道重发
	c.KeepAlivePeriod = 2 * time.Second
	c.MaxIncomingStreams = -1
	return c
}

func (s *session) wakeLocked() {
	close(s.freed)
	s.freed = make(chan struct{})
}

func (s *session) laneCount() int {
	s.lmu.Lock()
	defer s.lmu.Unlock()
	return len(s.lanes)
}

func (s *session) myLanes() []*lane {
	s.lmu.Lock()
	defer s.lmu.Unlock()
	var out []*lane
	for _, l := range s.lanes {
		if l.mine && !l.dead {
			out = append(out, l)
		}
	}
	return out
}

// acquire 选一条最空闲的通道；都满了就等。
func (s *session) acquire(ctx context.Context) (*lane, error) {
	for {
		s.lmu.Lock()
		var best *lane
		for _, l := range s.lanes {
			if !l.dead && l.busy < slotsPerLane && (best == nil || l.busy < best.busy) {
				best = l
			}
		}
		if best != nil {
			best.busy++
			s.lmu.Unlock()
			return best, nil
		}
		wait := s.freed
		s.lmu.Unlock()
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-wait:
		}
	}
}

func (s *session) release(l *lane) {
	s.lmu.Lock()
	l.busy--
	s.wakeLocked()
	s.lmu.Unlock()
}

// sendChunk 发送一个已经打好包的块。通道中途坏掉就换一条重发。
func (s *session) sendChunk(ctx context.Context, b []byte) error {
	for {
		l, err := s.acquire(ctx)
		if err != nil {
			return err
		}
		err = s.writeChunk(ctx, l, b)
		s.release(l)
		if err == nil {
			return nil
		}
		if l.id == 0 || ctx.Err() != nil || !s.alive() {
			return err
		}
		log.Printf("通道 %d 中断，改走其他通道: %v", l.id, err)
		l.conn.CloseWithError(0, "lane failed")
		s.removeLane(l)
	}
}

func (s *session) writeChunk(ctx context.Context, l *lane, b []byte) error {
	st, err := l.conn.OpenUniStreamSync(ctx)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { st.CancelWrite(1) })
	defer stop()
	// 分小片写入并计数，调节器才能在低速线路上量出准确的速度。
	for len(b) > 0 {
		n := min(len(b), 64<<10)
		if _, err := st.Write(b[:n]); err != nil {
			return err
		}
		s.tx.Add(int64(n))
		b = b[n:]
	}
	return st.Close()
}

func (s *session) addLane(id int, conn *quic.Conn, ep *endpoint, mine bool) *lane {
	useBBR(conn)
	l := &lane{id: id, conn: conn, ep: ep, mine: mine}
	s.lmu.Lock()
	s.lanes = append(s.lanes, l)
	n := len(s.lanes)
	s.wakeLocked()
	s.lmu.Unlock()
	if !s.alive() {
		conn.CloseWithError(0, "session closed")
		s.removeLane(l)
		return nil
	}
	log.Printf("与 %s 的并发通道增加到 %d 条", s.p.card().Name, n)
	go s.acceptChunks(conn)
	go func() {
		<-conn.Context().Done()
		s.removeLane(l)
	}()
	s.p.n.hub.changed()
	return l
}

func (s *session) removeLane(l *lane) {
	s.lmu.Lock()
	i := slices.Index(s.lanes, l)
	if i >= 0 {
		s.lanes = slices.Delete(s.lanes, i, i+1)
	}
	l.dead = true
	s.wakeLocked()
	s.lmu.Unlock()
	if i >= 0 && l.ep != nil {
		s.p.n.dropEndpoint(l.ep)
		s.p.n.hub.changed()
	}
}

// closeLane 撤掉一条自己打开的通道：先停止派活，等手头的块发完再关。
// 万一有块因此没送到，接收方会在最后核对并要求补发。
func (s *session) closeLane(l *lane) {
	s.lmu.Lock()
	l.dead = true
	s.lmu.Unlock()
	s.send(msg{T: msgLaneClose, Lane: l.id})
	go func() {
		for range 50 {
			s.lmu.Lock()
			busy := l.busy
			s.lmu.Unlock()
			if busy == 0 || !sleep(l.conn.Context(), 100*time.Millisecond) {
				break
			}
		}
		sleep(l.conn.Context(), 300*time.Millisecond+2*s.rtt())
		l.conn.CloseWithError(0, "lane closed")
	}()
}

func (s *session) closeLanes() {
	s.lmu.Lock()
	lanes := slices.Clone(s.lanes)
	s.lmu.Unlock()
	for _, l := range lanes {
		if l.id != 0 {
			l.conn.CloseWithError(0, "session closed")
			s.removeLane(l)
		}
	}
}

// lanesOK：靠撞端口才打通的路径（对称型 NAT）没法再开新端口。
func (s *session) lanesOK() bool {
	if s.ep == nil || s.ep.kind == epPunch || !s.alive() || s.viaTailscale() {
		return false
	}
	if s.isLAN() {
		return true
	}
	s.p.n.mu.Lock()
	nat := s.p.n.nat
	s.p.n.mu.Unlock()
	return nat != "symmetric" && s.p.card().NAT != "symmetric"
}

// laneSocket 打开一个新端口，返回对方可以用来找到它的地址。
func (s *session) laneSocket(ctx context.Context, set *laneSetup) (*endpoint, []string, error) {
	n := s.p.n
	if !s.lanesOK() {
		return nil, nil, errNoLanes
	}
	conn, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		return nil, nil, err
	}
	bind := ""
	if s.ep.kind == epBypass {
		bind = s.ep.label
		rc, err := conn.SyscallConn()
		if err == nil {
			err = platformBindInterface(rc, bind)
		}
		if err != nil {
			conn.Close()
			return nil, nil, err
		}
	}
	peerID := s.p.id
	ep, err := n.adoptEndpoint("lane", epLane, conn, bind, func(e *endpoint) {
		e.punchHook = func(from netip.AddrPort, typ byte, id string, nonce uint64) {
			if id != peerID {
				return
			}
			switch typ {
			case punchPing:
				e.write(buildPunch(punchPong, n.id, nonce, s.p.card().PunchKey), from)
			case punchPong:
				if set.pong != nil {
					select {
					case set.pong <- from:
					default:
					}
				}
			}
		}
		e.laneAccept = func(c *quic.Conn) {
			if id, err := peerIDFromConn(c); err == nil && id == peerID && set.conn != nil {
				select {
				case set.conn <- c:
					return
				default:
				}
			}
			c.CloseWithError(1, "unexpected connection")
		}
	})
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	port := uint16(ep.port())
	var addrs []string
	for _, ip := range localIPs(bind) {
		if tailRange(ip) {
			continue
		}
		addrs = append(addrs, netip.AddrPortFrom(ip, port).String())
	}
	if !s.isLAN() {
		mapped, kind := n.probe(ctx, ep, s.ep, 2500*time.Millisecond)
		if kind == "symmetric" {
			n.dropEndpoint(ep)
			return nil, nil, errNoLanes
		}
		reachable := len(mapped) > 0
		for _, ip := range localIPs(bind) {
			reachable = reachable || !isLANAddr(ip) // 本机就有公网地址（常见于 IPv6）
		}
		if !reachable {
			// 不知道新端口在公网上的地址，对方就没法找过来。多半是询问被挤丢了，稍后再试。
			n.dropEndpoint(ep)
			return nil, nil, errLaneLater
		}
		for _, a := range mapped {
			if !tailRange(a.Addr()) && !slices.Contains(addrs, a.String()) {
				addrs = append(addrs, a.String())
			}
		}
	}
	return ep, addrs[:min(len(addrs), 24)], nil
}

func (s *session) punchLane(ep *endpoint, targets []netip.AddrPort) {
	key := s.p.card().PunchKey
	for _, t := range targets {
		if tailRange(t.Addr()) {
			continue
		}
		ep.write(buildPunch(punchPing, s.p.n.id, rand.Uint64(), key), t)
	}
}

func parseAddrs(list []string) []netip.AddrPort {
	var out []netip.AddrPort
	for _, a := range list[:min(len(list), 24)] {
		if ap, err := netip.ParseAddrPort(a); err == nil {
			out = append(out, ap)
		}
	}
	return out
}

// openLane 由调节器调用：协商、打洞、再建一条 QUIC 连接。地址通过已有的连接交换，不需要等 iCloud。
func (s *session) openLane(ctx context.Context) (*lane, error) {
	n := s.p.n
	set := &laneSetup{reply: make(chan msg, 1), pong: make(chan netip.AddrPort, 1)}
	s.lmu.Lock()
	set.id = s.nextLane
	s.nextLane += 2
	s.setups[set.id] = set
	s.lmu.Unlock()
	defer func() {
		s.lmu.Lock()
		delete(s.setups, set.id)
		s.lmu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ep, addrs, err := s.laneSocket(ctx, set)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			n.dropEndpoint(ep)
		}
	}()
	if err := s.send(msg{T: msgLaneOpen, Lane: set.id, Addrs: addrs}); err != nil {
		return nil, err
	}
	var reply msg
	select {
	case <-ctx.Done():
		return nil, errors.New("对方没有答复")
	case reply = <-set.reply:
	}
	if reply.T != msgLaneOK {
		if reply.Reason == laneLater {
			return nil, errLaneLater
		}
		return nil, errNoLanes
	}
	targets := parseAddrs(reply.Addrs)
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	var to netip.AddrPort
	for !to.IsValid() {
		s.punchLane(ep, targets)
		select {
		case <-ctx.Done():
			return nil, errors.New("新端口没有打通")
		case to = <-set.pong:
		case <-tick.C:
		}
	}
	conn, err := ep.tr.Dial(ctx, net.UDPAddrFromAddrPort(to), n.clientTLS(s.p.id), laneConfig())
	if err != nil {
		return nil, err
	}
	l := s.addLane(set.id, conn, ep, true)
	if l == nil {
		return nil, errors.New("连接已断开")
	}
	ok = true
	return l, nil
}

// onLaneMsg 处理通道相关的控制消息。
func (s *session) onLaneMsg(m msg) bool {
	switch m.T {
	case msgLaneOpen:
		go s.answerLane(m)
	case msgLaneOK, msgLaneNo:
		s.lmu.Lock()
		set := s.setups[m.Lane]
		s.lmu.Unlock()
		if set != nil {
			select {
			case set.reply <- m:
			default:
			}
		}
	case msgLaneClose:
		s.lmu.Lock()
		for _, l := range s.lanes {
			if l.id == m.Lane && l.id != 0 {
				l.dead = true
			}
		}
		s.lmu.Unlock()
	default:
		return false
	}
	return true
}

func (s *session) answerLane(m msg) {
	n := s.p.n
	ctx, cancel := context.WithTimeout(s.conn.Context(), 10*time.Second)
	defer cancel()
	set := &laneSetup{id: m.Lane, conn: make(chan *quic.Conn, 1)}
	var ep *endpoint
	var addrs []string
	err := errNoLanes
	if m.Lane > 0 && s.laneCount() < maxLanes {
		ep, addrs, err = s.laneSocket(ctx, set)
	}
	if err != nil {
		reason := ""
		if errors.Is(err, errLaneLater) {
			reason = laneLater
		}
		s.send(msg{T: msgLaneNo, Lane: m.Lane, Reason: reason})
		return
	}
	if s.send(msg{T: msgLaneOK, Lane: m.Lane, Addrs: addrs}) != nil {
		n.dropEndpoint(ep)
		return
	}
	targets := parseAddrs(m.Addrs)
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		s.punchLane(ep, targets)
		select {
		case <-ctx.Done():
			n.dropEndpoint(ep)
			return
		case c := <-set.conn:
			s.addLane(m.Lane, c, ep, false)
			return
		case <-tick.C:
		}
	}
}

// tune 是并发调节器，只在本机有数据要发时工作。
//
//	量出当前速度 → 加一条通道 → 等它起速 → 再量。
//	新通道带来的提升至少有“平均每条通道速度”的四成（且不低于一成）才留下；
//	否则撤回，并把下一次尝试推后（20 秒起，逐次加倍，最多 5 分钟）。
func (s *session) tune() {
	const (
		idle = iota
		baseline
		opening
		probing
	)
	type opened struct {
		l   *lane
		err error
	}
	var (
		ctx     = s.conn.Context()
		ts      = s.p.n.xfer
		name    = s.p.card().Name
		phase   = idle
		phaseAt time.Time
		t0      time.Time // 测速窗口的起点
		b0      int64
		base    float64 // 现有通道的速度，字节/秒
		probe   *lane
		hold    time.Time
		fails   int
		misses  int // 连续几次没开成
		again   bool
		off     bool
		quiet   = time.Now()
		results = make(chan opened, maxLanes)
	)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		var res *opened
		select {
		case <-ctx.Done():
			return
		case r := <-results:
			res = &r
		case <-tick.C:
		}
		now := time.Now()
		enter := func(p int) { phase, phaseAt, t0 = p, now, time.Time{} }
		backoff := func() {
			fails++
			hold = now.Add(min(20*time.Second<<(fails-1), 5*time.Minute))
		}
		if res != nil && phase != opening {
			continue // 恢复上次的通道数时打开的，不需要评估
		}
		backlog := ts.backlog(s)
		if backlog == 0 && phase != opening {
			if phase != idle {
				enter(idle)
				quiet = now
			}
			if mine := s.myLanes(); len(mine) > 0 && now.Sub(quiet) > laneIdle {
				for _, l := range mine {
					s.closeLane(l)
				}
			}
			continue
		}
		rtt := s.rtt()
		settle := min(max(8*rtt, time.Second), 3*time.Second)
		window := min(max(12*rtt, 2*time.Second), 4*time.Second)
		measure := func() (float64, bool) {
			if t0.IsZero() {
				if now.Sub(phaseAt) >= settle {
					t0, b0 = now, s.tx.Load()
				}
				return 0, false
			}
			if now.Sub(t0) < window {
				return 0, false
			}
			return float64(s.tx.Load()-b0) / now.Sub(t0).Seconds(), true
		}
		open := func() {
			enter(opening)
			go func() {
				l, err := s.openLane(ctx)
				results <- opened{l, err}
			}()
		}
		// 剩下的数据太少就不折腾了。
		worth := func() bool {
			return !off && now.After(hold) && s.laneCount() < maxLanes && s.lanesOK() &&
				float64(backlog) > max(32<<20, base*8)
		}
		switch phase {
		case idle:
			// 新一批传输：先恢复上次验证过有用的通道数。
			for i := len(s.myLanes()); i < s.learned; i++ {
				go func() {
					l, err := s.openLane(ctx)
					results <- opened{l, err}
				}()
			}
			enter(baseline)
		case baseline:
			r, ok := measure()
			if !ok {
				continue
			}
			base = r
			if worth() {
				open()
			} else {
				enter(baseline)
			}
		case opening:
			if res == nil {
				continue
			}
			if res.err != nil {
				// 没开成和“开了没用”不是一回事：没开成的很快再试，连续几次都不行才放弃。
				misses++
				hold = now.Add(min(3*time.Second<<(misses-1), time.Minute))
				if errors.Is(res.err, errNoLanes) || misses >= 5 {
					off = true
				}
				if ctx.Err() == nil {
					log.Printf("无法增加并发通道: %v", res.err)
				}
				enter(baseline)
				continue
			}
			misses = 0
			probe, again = res.l, false
			enter(probing)
		case probing:
			if probe.dead {
				backoff()
				enter(baseline)
				continue
			}
			r, ok := measure()
			if !ok {
				continue
			}
			before := s.laneCount() - 1
			need := max(0.1*base, 0.4*base/float64(max(before, 1)))
			gain := (r - base) / max(base, 1) * 100
			if r-base >= need {
				log.Printf("%s：第 %d 条通道有效，速度 %s/s → %s/s（+%.0f%%）", name, before+1,
					humanBytes(int64(base)), humanBytes(int64(r)), gain)
				base, fails = r, 0
				s.learned = len(s.myLanes())
				if worth() {
					open()
				} else {
					enter(baseline)
				}
			} else if !again && r-base >= need/2 {
				again = true // 差一点够线：可能只是新通道还没跑起来，再量一轮才下结论
				enter(probing)
				continue
			} else {
				log.Printf("%s：第 %d 条通道没有带来提升（%+.0f%%），已撤回", name, before+1, gain)
				s.closeLane(probe)
				backoff()
				enter(baseline)
			}
			probe, again = nil, false
		}
	}
}
