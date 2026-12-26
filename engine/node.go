package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/apernet/quic-go"
)

// endpoint 是一个 UDP 套接字。STUN、打洞和 QUIC 共用它，
// 这样 STUN 探测到的公网映射就是 QUIC 真正使用的映射。
type endpoint struct {
	kind   string
	label  string // 绑定物理网卡时是网卡名
	since  time.Time
	conn   *net.UDPConn
	tr     *quic.Transport
	ln     *quic.Listener
	cancel context.CancelFunc

	mu      sync.Mutex
	sendErr string // 最近一次发包失败的原因
	sendBad int
	pending map[stunTx]string     // 事务 -> 服务器
	mapped  map[string]mappedAddr // 服务器地址 -> 我的公网地址

	// 并发通道的端口自己处理打洞包和进来的连接。
	punchHook  func(from netip.AddrPort, typ byte, id string, nonce uint64)
	laneAccept func(*quic.Conn)

	resolver  *net.Resolver
	servers   []netip.AddrPort // STUN 服务器的解析结果
	serversAt time.Time
}

const (
	epMain   = "main"
	epBypass = "bypass" // 绑定物理网卡，绕开 VPN / 代理
	epPunch  = "punch"  // 对称型 NAT 下撞出来的端口，只服务于一个对端
	epLane   = "lane"   // 并发通道专用的端口
)

// advertised：这个端口的地址会写进名片，并用来寻找对端。
func (e *endpoint) advertised() bool { return e.kind == epMain || e.kind == epBypass }

type mappedAddr struct {
	addr netip.AddrPort
	at   time.Time
}

func (e *endpoint) port() int { return e.conn.LocalAddr().(*net.UDPAddr).Port }

func (e *endpoint) write(b []byte, to netip.AddrPort) {
	if _, err := e.tr.WriteTo(b, net.UDPAddrFromAddrPort(to)); err != nil {
		e.mu.Lock()
		e.sendBad++
		e.sendErr = fmt.Sprintf("发往 %s: %v", to, err)
		e.mu.Unlock()
	}
}

// describe 给“连接诊断”说明这个端口探测到了什么。
func (e *endpoint) describe() string {
	_, kind := e.publicAddrs()
	e.mu.Lock()
	defer e.mu.Unlock()
	var seen []string
	for server, m := range e.mapped {
		seen = append(seen, fmt.Sprintf("%s→%s", server, m.addr))
	}
	slices.Sort(seen)
	s := fmt.Sprintf("端口 %s %d: NAT=%s 公网地址探测 %d 个回应 %s", orDefault(e.label, e.kind), e.port(), kind, len(seen), strings.Join(seen, " "))
	if e.sendBad > 0 {
		s += fmt.Sprintf("\n  发包失败 %d 次，最近一次 %s", e.sendBad, e.sendErr)
	}
	return s
}

// pathKey 标识一条路径：从哪个套接字发到哪个对端地址。
type pathKey struct {
	ep   *endpoint
	addr netip.AddrPort
}

// Node 管理本机身份、网络和所有对端。
type Node struct {
	cfg     *configStore
	id      string
	name    string
	kind    string
	cloud   *cloudStore
	stun    []string
	hub     *hub
	xfer    *transfers
	update  *updater
	tlsCert tls.Certificate
	ctx     context.Context
	home    string
	native  bool // 界面运行在原生窗口里

	tail        atomic.Pointer[tailNetwork]
	tailMu      sync.Mutex
	tailChecked time.Time
	saveMu      sync.Mutex
	routesMu    sync.Mutex
	publishKick chan struct{}
	mu          sync.Mutex
	eps         []*endpoint
	peers       map[string]*peer
	nat         string
	self        Device // 最新的名片；iCloud 用不了时也有
	published   Device
	publishedAt time.Time
	cloudErr    string
	cloudCard   string // 自己的名片在 iCloud 云盘里的位置
	cloudState  uiCloud
	account     string // 登录的 iCloud 账户；读不到时为空
	netSig      string
	strangers   map[string]time.Time
}

func (n *Node) endpoints() []*endpoint {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.eps)
}

func (n *Node) start(ctx context.Context) error {
	n.ctx = ctx
	if err := n.addEndpoint("main", n.cfg.get().Port, ""); err != nil {
		return err
	}
	n.checkNetwork()
	// 先还原配对缓存，避免云盘线程先写回不完整的设备列表。
	n.publishKick = make(chan struct{}, 1)
	n.loadPeers()
	go n.publishLoop()
	go n.stunLoop()
	go n.cloudLoop()
	go n.cloudStatusLoop()
	go n.networkLoop()
	return nil
}

func (n *Node) addEndpoint(label string, port int, bindIf string) error {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
	if err != nil {
		if conn, err = net.ListenUDP("udp", &net.UDPAddr{}); err != nil {
			return fmt.Errorf("无法打开 UDP 端口: %w", err)
		}
	}
	if bindIf != "" {
		rc, err := conn.SyscallConn()
		if err == nil {
			err = platformBindInterface(rc, bindIf)
		}
		if err != nil {
			conn.Close()
			return err
		}
	}
	kind := epMain
	if bindIf != "" {
		kind = epBypass
	}
	_, err = n.adoptEndpoint(label, kind, conn, bindIf)
	if err != nil {
		conn.Close()
	}
	return err
}

// adoptEndpoint 在一个已经打开的套接字上启用 STUN、打洞和 QUIC。
func (n *Node) adoptEndpoint(label, kind string, conn *net.UDPConn, bindIf string, opts ...func(*endpoint)) (*endpoint, error) {
	e := &endpoint{
		label: label, kind: kind, since: time.Now(), conn: conn, tr: &quic.Transport{Conn: conn},
		pending: map[stunTx]string{}, mapped: map[string]mappedAddr{},
		resolver: net.DefaultResolver,
	}
	if bindIf != "" {
		e.resolver = boundResolver(bindIf)
	}
	for _, o := range opts {
		o(e)
	}
	var err error
	if e.ln, err = e.tr.Listen(n.serverTLS(), quicConfig()); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(n.ctx)
	e.cancel = cancel
	n.mu.Lock()
	n.eps = append(n.eps, e)
	n.mu.Unlock()
	go n.readLoop(ctx, e)
	go n.acceptLoop(ctx, e)
	if kind != epLane {
		log.Printf("端口就绪 [%s] udp/%d", label, e.port())
	}
	return e, nil
}

func (n *Node) dropEndpoint(e *endpoint) {
	n.mu.Lock()
	n.eps = slices.DeleteFunc(n.eps, func(x *endpoint) bool { return x == e })
	n.mu.Unlock()
	e.cancel()
	e.ln.Close()
	e.tr.Close()
	e.conn.Close()
}

func (n *Node) readLoop(ctx context.Context, e *endpoint) {
	buf := make([]byte, 2048)
	key := n.cfg.get().PunchKey
	for {
		c, addr, err := e.tr.ReadNonQUICPacket(ctx, buf)
		if err != nil {
			return
		}
		ua, ok := addr.(*net.UDPAddr)
		if !ok {
			continue
		}
		from := netip.AddrPortFrom(ua.AddrPort().Addr().Unmap(), uint16(ua.Port))
		pkt := buf[:c]
		if isStun(pkt) {
			n.onStun(e, pkt)
			continue
		}
		if tailRange(from.Addr()) && (!n.tail.Load().active() || e.kind != epMain) {
			continue
		}
		typ, id, nonce, ok := parsePunch(pkt, key)
		if !ok {
			continue
		}
		if e.punchHook != nil {
			e.punchHook(from, typ, id, nonce)
			continue
		}
		n.mu.Lock()
		p := n.peers[id]
		n.mu.Unlock()
		if p != nil {
			p.onPunch(pathKey{e, from}, typ, nonce)
		} else if id != n.id {
			n.noteStranger(id, from)
		}
	}
}

// noteStranger：有设备拿着这台 Mac 的名片在找它，但这台还不认识对方。
// 用连接码时这说明对方已经粘贴了，就差这台也粘贴。
func (n *Node) noteStranger(id string, from netip.AddrPort) {
	n.mu.Lock()
	first := time.Since(n.strangers[id]) > 10*time.Minute
	if first {
		if n.strangers == nil || len(n.strangers) > 64 {
			n.strangers = map[string]time.Time{}
		}
		n.strangers[id] = time.Now()
	}
	n.mu.Unlock()
	if first {
		log.Printf("设备 %s 从 %s 找这台 Mac，但这台还没有它的名片或连接码", id[:8], from)
	}
}

// ---- STUN：得知自己的公网地址，并保持 NAT 映射不过期 ----

const stunInterval = 20 * time.Second

func (n *Node) stunLoop() {
	for i := 0; ; i++ {
		n.stunRound()
		// 启动时多探测几次，尽快拿到地址。
		wait := stunInterval
		if i < 3 {
			wait = 1500 * time.Millisecond
		}
		if !sleep(n.ctx, wait) {
			return
		}
	}
}

func (n *Node) stunRound() {
	for _, e := range n.endpoints() {
		if !e.advertised() {
			continue
		}
		go func() {
			servers := e.stunServers(n.ctx, n.stun)
			e.mu.Lock()
			clear(e.pending)
			for s, m := range e.mapped {
				if time.Since(m.at) > 3*stunInterval+5*time.Second {
					delete(e.mapped, s)
				}
			}
			reqs := map[netip.AddrPort][]byte{}
			for _, a := range servers {
				tx, req := newStunRequest()
				e.pending[tx] = a.String()
				reqs[a] = req
			}
			e.mu.Unlock()
			for a, req := range reqs {
				e.write(req, a)
			}
			time.AfterFunc(1200*time.Millisecond, n.refreshCard)
		}()
	}
}

func (e *endpoint) stunServers(ctx context.Context, names []string) []netip.AddrPort {
	e.mu.Lock()
	cached, fresh := e.servers, time.Since(e.serversAt) < 10*time.Minute
	e.mu.Unlock()
	if fresh && len(cached) > 0 {
		return cached
	}
	var out []netip.AddrPort
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, s := range names {
		wg.Go(func() {
			host, portStr, err := net.SplitHostPort(s)
			if err != nil {
				return
			}
			port, _ := strconv.Atoi(portStr)
			ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			ips, err := e.resolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return
			}
			// 每台服务器 IPv4、IPv6 各取一个地址。
			var v4, v6 bool
			for _, ip := range ips {
				ip = ip.Unmap()
				if ip.Is4() && v4 || ip.Is6() && v6 {
					continue
				}
				v4, v6 = v4 || ip.Is4(), v6 || ip.Is6()
				mu.Lock()
				out = append(out, netip.AddrPortFrom(ip, uint16(port)))
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(out) == 0 {
		return cached
	}
	e.mu.Lock()
	e.servers, e.serversAt = out, time.Now()
	e.mu.Unlock()
	return out
}

// boundResolver 从物理网卡直接查询公共 DNS。
// 代理软件的 fake-ip 模式会把域名解析成 198.18.x.x，绑定物理网卡后这种地址不可达。
func boundResolver(ifname string) *net.Resolver {
	servers := []string{"223.5.5.5:53", "1.1.1.1:53", "8.8.8.8:53"}
	var next atomic.Uint32
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		d := net.Dialer{Control: func(_, _ string, rc syscall.RawConn) error {
			return platformBindInterface(rc, ifname)
		}}
		return d.DialContext(ctx, network, servers[int(next.Add(1)-1)%len(servers)])
	}}
}

func (n *Node) onStun(e *endpoint, pkt []byte) {
	tx, addr, ok := parseStunResponse(pkt)
	if !ok {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if s, ok := e.pending[tx]; ok {
		delete(e.pending, tx)
		e.mapped[s] = mappedAddr{addr, time.Now()}
	}
}

// ---- 名片：候选地址变化时才写 iCloud ----

const cardHeartbeat = 10 * time.Minute

func (n *Node) refreshCard() {
	n.routesMu.Lock()
	defer n.routesMu.Unlock()
	tail := n.tail.Load()
	cands := n.localCandidates()
	var port uint16
	nat := "unknown"
	for _, e := range n.endpoints() {
		if !e.advertised() {
			continue
		}
		if e.kind == epMain {
			port = uint16(e.port())
		}
		mapped, kind := e.publicAddrs()
		for _, a := range mapped {
			if !slices.Contains(cands, a.String()) {
				cands = append(cands, a.String())
			}
		}
		if natRank(kind) > natRank(nat) {
			nat = kind
		}
	}
	cands = tail.prioritize(cands, port)
	cfg := n.cfg.get()
	d := Device{
		Proto: protoVersion, ID: n.id, Name: n.name, Kind: n.kind,
		PubKey:   cfg.publicKey(),
		PunchKey: cfg.PunchKey, Candidates: cands, NAT: nat,
		Port: port, Tailscale: tail.active(), Updated: time.Now().Unix(),
	}
	n.mu.Lock()
	n.nat = nat
	changed := !sameRoutes(n.self, d)
	n.self = d
	n.mu.Unlock()
	if changed {
		for _, p := range n.peerList() {
			if s := p.session(); s != nil {
				s.notifyRoutes()
			}
		}
		n.hub.changed()
	}
	// 多个端口的 STUN 回调可以合并。iCloud 写入慢时，新地址仍可立即用于
	// 连接码和已建立的会话，写入完成后再发布最新一份名片。
	select {
	case n.publishKick <- struct{}{}:
	default:
	}
}

func (n *Node) publishLoop() {
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-n.publishKick:
			n.publishCard()
		}
	}
}

func (n *Node) publishCard() {
	peers := n.peerList()
	allOnline := len(peers) > 0
	for _, p := range peers {
		allOnline = allOnline && p.session() != nil
	}
	n.mu.Lock()
	d := n.self
	// 有设备没连上时，每 10 分钟刷新一次时间，对方据此判断“在线但连不通”还是“没开机”。
	// 还没发现任何设备时刷新得勤一些：本机有改动时，iCloud 也会顺便去取别的 Mac 的改动。
	every := cardHeartbeat
	if len(peers) == 0 && n.cloudState.State != "uploading" {
		every = 3 * time.Minute
	}
	stale := time.Since(n.publishedAt) > every && !allOnline
	same := !stale && sameRoutes(n.published, d) && n.published.Name == d.Name
	n.mu.Unlock()
	if same && n.cloud.hasCard(n.id) {
		return
	}
	path, err := n.cloud.publish(d)
	n.mu.Lock()
	if err != nil {
		n.cloudErr = err.Error()
	} else {
		n.published, n.publishedAt = d, time.Now()
		n.cloudErr = ""
		n.cloudCard = path
	}
	n.mu.Unlock()
	if err == nil {
		log.Printf("名片已更新: NAT=%s 地址=%s", d.NAT, strings.Join(d.Candidates, " "))
	}
	n.hub.changed()
}

func natRank(k string) int {
	return map[string]int{"unknown": 0, "symmetric": 1, "cone": 2, "open": 3}[k]
}

// publicAddrs 汇总 STUN 结果。同一个套接字对不同服务器映射出不同端口，就是对称型 NAT。
func (e *endpoint) publicAddrs() ([]netip.AddrPort, string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out, v4 []netip.AddrPort
	replies := 0
	for _, m := range e.mapped {
		if !slices.Contains(out, m.addr) {
			out = append(out, m.addr)
		}
		if m.addr.Addr().Is4() {
			replies++
			if !slices.Contains(v4, m.addr) {
				v4 = append(v4, m.addr)
			}
		}
	}
	switch {
	case len(v4) == 0:
		return out, "unknown"
	case isLocalAddr(v4[0].Addr()):
		return out, "open"
	case len(v4) > 1:
		return out, "symmetric"
	case replies > 1:
		return out, "cone"
	}
	return out, "unknown"
}

func isLocalAddr(a netip.Addr) bool {
	addrs, _ := net.InterfaceAddrs()
	for _, x := range addrs {
		if n, ok := x.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(n.IP); ok && ip.Unmap() == a {
				return true
			}
		}
	}
	return false
}

func hasRoutableIPv4(i net.Interface) bool {
	addrs, _ := i.Addrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLinkLocalUnicast() {
			return true
		}
	}
	return false
}

func (n *Node) localCandidates() []string {
	var out []string
	for _, e := range n.endpoints() {
		if !e.advertised() {
			continue
		}
		only := ""
		if e.kind == epBypass {
			only = e.label
		}
		for _, ip := range localIPs(only) {
			out = append(out, netip.AddrPortFrom(ip, uint16(e.port())).String())
		}
	}
	return out
}

// localIPs 列出本机可能被对方直接访问到的地址。only 非空时只看那一块网卡。
func localIPs(only string) []netip.Addr {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	v6 := 0
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 || only != "" && i.Name != only ||
			strings.HasPrefix(i.Name, "awdl") || strings.HasPrefix(i.Name, "llw") {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(ipn.IP)
			if !ok {
				continue
			}
			ip = ip.Unmap()
			// IPv4 的 169.254.x.x 保留：两台 Mac 用雷雳线直连时就是这种地址。
			if ip.IsLoopback() || ip.IsMulticast() || ip.Is6() && ip.IsLinkLocalUnicast() {
				continue
			}
			if ip.Is6() {
				if v6++; v6 > 8 {
					continue
				}
			}
			out = append(out, ip)
		}
	}
	return out
}

// probe 让一个新端口向 STUN 服务器询问自己的公网地址，最多等 wait。
func (n *Node) probe(ctx context.Context, e, like *endpoint, wait time.Duration) ([]netip.AddrPort, string) {
	like.mu.Lock()
	servers := slices.Clone(like.servers)
	like.mu.Unlock()
	reqs := map[string][]byte{}
	e.mu.Lock()
	e.servers, e.serversAt = servers, time.Now()
	for _, a := range servers {
		tx, req := newStunRequest()
		e.pending[tx] = a.String()
		reqs[a.String()] = req
	}
	e.mu.Unlock()
	deadline := time.Now().Add(wait)
	for i := 0; len(servers) > 0 && time.Now().Before(deadline); i++ {
		if i%6 == 0 {
			// 线路跑满的时候单个询问很容易丢，没收到答复的每 240ms 再问一次。
			e.mu.Lock()
			waiting := map[string]bool{}
			for _, srv := range e.pending {
				waiting[srv] = true
			}
			e.mu.Unlock()
			for _, a := range servers {
				if waiting[a.String()] {
					e.write(reqs[a.String()], a)
				}
			}
		}
		if _, kind := e.publicAddrs(); kind != "unknown" {
			break
		}
		if !sleep(ctx, 40*time.Millisecond) {
			break
		}
	}
	return e.publicAddrs()
}

// ---- 从 iCloud 发现同一 Apple ID 的其他 Mac ----

func (n *Node) cloudLoop() {
	for {
		devs, removed, pending, err := n.cloud.load(n.id)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		n.mu.Lock()
		errChanged := n.cloudErr != msg || n.cloudState.Pending != pending
		if n.cloudState.Pending != pending {
			log.Printf("iCloud: 等待下载的名片 %d 个", pending)
		}
		n.cloudErr, n.cloudState.Pending = msg, pending
		n.mu.Unlock()
		if errChanged {
			if msg != "" {
				log.Printf("iCloud: %s", msg)
			}
			n.hub.changed()
		}
		for _, d := range devs {
			if d.ID == n.id {
				continue
			}
			n.upsertPeer(d)
			if p := n.peer(d.ID); p != nil {
				p.mu.Lock()
				changed := p.codeOnly
				p.codeOnly = false
				p.mu.Unlock()
				if changed {
					n.savePeers()
				}
			}
		}
		for _, id := range removed {
			n.forgetPeer(id)
		}
		if !sleep(n.ctx, 2*time.Second) {
			return
		}
	}
}

// cloudStatusLoop 盯着自己的名片有没有真的传到 iCloud。写进云盘文件夹只是第一步，
// iCloud 什么时候上传由系统决定，正在传大文件时可能会排很久的队。
func (n *Node) cloudStatusLoop() {
	var since time.Time
	for sleep(n.ctx, 3*time.Second) {
		n.mu.Lock()
		path, old := n.cloudCard, n.cloudState
		n.mu.Unlock()
		if path == "" {
			continue
		}
		item := platformCloudItem(path)
		st := uiCloud{Error: item.Error}
		switch {
		case item.Error != "":
			st.State = "error"
		case !item.Ubiquitous: // 系统没有给出状态
		case item.Uploaded:
			st.State = "uploaded"
		default:
			st.State = "uploading"
		}
		if st.State != "uploading" {
			since = time.Time{}
		} else {
			if since.IsZero() {
				since = time.Now()
			}
			st.Since = since.UnixMilli()
		}
		n.mu.Lock()
		st.Pending = n.cloudState.Pending
		n.cloudState = st
		n.mu.Unlock()
		if st.State != old.State || st.Error != old.Error {
			log.Printf("名片在 iCloud 中的状态: %s", item)
			n.hub.changed()
		}
	}
}

func (n *Node) upsertPeer(d Device) {
	n.mu.Lock()
	p := n.peers[d.ID]
	isNew := p == nil
	if isNew {
		p = newPeer(n, d)
		n.peers[d.ID] = p
	}
	n.mu.Unlock()
	if isNew {
		log.Printf("发现设备 %s (%s)", d.Name, d.ID[:8])
		n.savePeers()
		go p.run()
		n.hub.changed()
	} else if p.updateCard(d) {
		n.savePeers()
		n.hub.changed()
	}
}

func (n *Node) forgetPeer(id string) {
	n.mu.Lock()
	p := n.peers[id]
	delete(n.peers, id)
	n.mu.Unlock()
	if p == nil {
		return
	}
	log.Printf("设备已移除 %s", p.card().Name)
	p.stop()
	n.savePeers()
	n.hub.changed()
}

func (n *Node) peerList() []*peer {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]*peer, 0, len(n.peers))
	for _, p := range n.peers {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b *peer) int { return strings.Compare(a.id, b.id) })
	return out
}

func (n *Node) peer(id string) *peer {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.peers[id]
}

// ---- 网络变化与唤醒 ----

func (n *Node) networkLoop() {
	last := time.Now()
	for sleep(n.ctx, 3*time.Second) {
		now := time.Now()
		// Round(0) 去掉单调时钟，差值里就包含了睡眠时间。
		slept := now.Round(0).Sub(last.Round(0)) > 20*time.Second
		last = now
		if n.checkNetwork() || slept {
			log.Printf("网络变化或从睡眠中唤醒，重新探测")
			for _, e := range n.endpoints() {
				e.mu.Lock()
				clear(e.mapped)
				e.mu.Unlock()
			}
			go n.refreshCard() // Tailscale / 局域网地址不依赖 STUN 返回
			go n.stunRound()
			for _, p := range n.peerList() {
				p.hurry()
			}
		}
	}
}

func (n *Node) checkNetwork() bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	var parts []string
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLoopback() && !(ipn.IP.To4() == nil && ipn.IP.IsLinkLocalUnicast()) {
			parts = append(parts, a.String())
		}
	}
	slices.Sort(parts)
	sig := strings.Join(parts, ",")
	n.mu.Lock()
	changed := sig != n.netSig
	n.netSig = sig
	n.mu.Unlock()
	changed = n.refreshTail(changed) || changed
	if changed {
		n.updateBypass()
	}
	return changed
}

// updateBypass 在 VPN / 代理接管默认路由时，增加一个绑定物理网卡的套接字。
func (n *Node) updateBypass() {
	want := platformBypassInterface()
	for _, e := range n.endpoints() {
		if e.kind != epBypass {
			continue
		}
		if e.label == want {
			return
		}
		n.dropEndpoint(e)
	}
	if want == "" {
		return
	}
	if err := n.addEndpoint(want, n.cfg.get().Port+1, want); err != nil {
		log.Printf("无法绑定物理网卡 %s: %v", want, err)
		return
	}
	log.Printf("检测到 VPN 或代理接管了去公网的路由，同时尝试从 %s 直连", want)
}

func (n *Node) acceptLoop(ctx context.Context, e *endpoint) {
	for {
		conn, err := e.ln.Accept(ctx)
		if err != nil {
			return
		}
		if addr, ok := conn.RemoteAddr().(*net.UDPAddr); ok && tailRange(addr.AddrPort().Addr()) &&
			(!n.tail.Load().active() || e.kind != epMain) {
			conn.CloseWithError(1, "overlay disabled")
			continue
		}
		if e.laneAccept != nil {
			go e.laneAccept(conn)
			continue
		}
		go func() {
			id, err := peerIDFromConn(conn)
			if err != nil {
				conn.CloseWithError(1, "bad certificate")
				return
			}
			p := n.peer(id)
			if p == nil {
				conn.CloseWithError(1, "unknown device")
				return
			}
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			ctl, err := conn.AcceptStream(cctx)
			if err != nil {
				conn.CloseWithError(2, "no control stream")
				return
			}
			p.attach(newSession(p, conn, ctl, e))
		}()
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (n *Node) isNative() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.native
}
