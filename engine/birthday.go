package main

import (
	"context"
	"log"
	"math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"time"
)

// 对称型 NAT（公司网络、一些手机网络）给每个目标分配不同的随机端口，普通打洞会失败。
// 只要另一侧不是对称型，仍然可以靠概率打通：
//   严格侧开 256 个套接字，都朝对方的固定公网地址发包，NAT 上就有了 256 个洞；
//   宽松侧朝严格侧的公网 IP 随机端口发包，约 1000 次就有 98% 的概率撞中一个。
// 撞中的那个套接字会升级成正式的 endpoint，QUIC 直接跑在它上面。

const (
	birthdaySockets = 256
	birthdayDelay   = 3 * time.Second // 先给普通打洞一点时间
	sprayInterval   = 8 * time.Millisecond
	sprayCount      = 2500 // 撞中的概率已经超过 99.99%，再多只是浪费流量
	sprayRare       = 1000 // 对方多半不在线时少发一些，撞中的概率仍有 98%
)

func (p *peer) wantBirthday() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sess == nil && !p.dialing && time.Now().Before(p.fastUntil)
}

// maybeBirthday 在普通打洞没有结果、而且只有一侧是对称型 NAT 时启动。
func (p *peer) maybeBirthday() {
	p.n.mu.Lock()
	mine := p.n.nat
	p.n.mu.Unlock()
	p.mu.Lock()
	theirs := p.dev.NAT
	iAmHard := mine == "symmetric" && theirs != "symmetric"
	iAmEasy := mine != "symmetric" && theirs == "symmetric"
	start := !p.birthday && p.sess == nil && !p.dialing && (iAmHard || iAmEasy && !p.sprayed) &&
		time.Since(p.fastSince) > birthdayDelay && time.Now().Before(p.fastUntil)
	if start {
		p.birthday = true
		p.sprayed = iAmEasy
	}
	var targets []netip.AddrPort
	for _, c := range p.dev.Candidates {
		if a, err := netip.ParseAddrPort(c); err == nil && isPublicIPv4(a.Addr()) {
			targets = append(targets, a)
		}
	}
	p.mu.Unlock()
	if !start {
		return
	}
	go func() {
		defer func() {
			p.mu.Lock()
			p.birthday = false
			p.mu.Unlock()
		}()
		if len(targets) == 0 {
			sleep(p.ctx, 2*time.Second)
			return
		}
		if iAmHard {
			p.birthdayHard(targets)
		} else {
			p.birthdayEasy(targets)
		}
	}()
}

func isPublicIPv4(a netip.Addr) bool {
	return a.Is4() && !isLANAddr(a) && !cgnatPrefix.Contains(a) && !fakeipPrefix.Contains(a)
}

// birthdayEasy：宽松侧，随机撞端口。
func (p *peer) birthdayEasy(targets []netip.AddrPort) {
	ips := map[netip.Addr]bool{}
	var list []netip.Addr
	for _, t := range targets {
		if !ips[t.Addr()] {
			ips[t.Addr()] = true
			list = append(list, t.Addr())
		}
	}
	eps := p.endpoints()
	ep := eps[0]
	for _, e := range eps {
		if _, kind := e.publicAddrs(); kind == "cone" || kind == "open" {
			ep = e
			break
		}
	}
	log.Printf("%s 的网络是对称型 NAT，开始随机端口穿透", p.card().Name)
	tick := time.NewTicker(sprayInterval)
	defer tick.Stop()
	p.mu.Lock()
	count := sprayCount
	if p.rare {
		count = sprayRare
	}
	p.mu.Unlock()
	for i := 0; i < count && p.wantBirthday(); i++ {
		select {
		case <-p.ctx.Done():
			return
		case <-tick.C:
		}
		port := uint16(1024 + rand.IntN(65536-1024))
		p.ping(pathKey{ep, netip.AddrPortFrom(list[i%len(list)], port)})
	}
}

// birthdayHard：严格侧，开很多套接字等对方撞上来。
func (p *peer) birthdayHard(targets []netip.AddrPort) {
	log.Printf("本机网络是对称型 NAT，打开 %d 个端口等待 %s", birthdaySockets, p.card().Name)
	bind := ""
	for _, e := range p.n.endpoints() {
		if e.kind == epBypass {
			bind = e.label
		}
	}
	ctx, cancel := context.WithCancel(p.ctx)
	defer cancel()
	type hit struct {
		c    *net.UDPConn
		from netip.AddrPort
	}
	hits := make(chan hit, birthdaySockets)
	myKey := p.n.cfg.get().PunchKey
	var conns []*net.UDPConn
	var wg sync.WaitGroup
	for range birthdaySockets {
		c, err := net.ListenUDP("udp", &net.UDPAddr{})
		if err != nil {
			break // 达到文件描述符上限，用已经打开的
		}
		if bind != "" {
			if rc, err := c.SyscallConn(); err != nil || platformBindInterface(rc, bind) != nil {
				c.Close()
				continue
			}
		}
		conns = append(conns, c)
		wg.Go(func() {
			buf := make([]byte, 256)
			for {
				n, from, err := c.ReadFromUDPAddrPort(buf)
				if err != nil {
					return // 被关闭，或 SetReadDeadline 要求让出
				}
				if _, id, _, ok := parsePunch(buf[:n], myKey); ok && id == p.id {
					hits <- hit{c, netip.AddrPortFrom(from.Addr().Unmap(), from.Port())}
					return
				}
			}
		})
	}
	var winner *net.UDPConn
	defer func() {
		for _, c := range conns {
			if c != winner {
				c.Close()
			}
		}
		wg.Wait()
	}()
	key := p.card().PunchKey
	ping := func() {
		for _, c := range conns {
			for _, t := range targets {
				c.WriteToUDPAddrPort(buildPunch(punchPing, p.n.id, rand.Uint64(), key), t)
			}
			time.Sleep(300 * time.Microsecond) // 不要瞬间打满路由器
		}
	}
	ping()
	refresh := time.NewTicker(5 * time.Second)
	defer refresh.Stop()
	check := time.NewTicker(300 * time.Millisecond)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-refresh.C:
			ping()
		case <-check.C:
			if !p.wantBirthday() {
				return
			}
		case h := <-hits:
			// 套接字的读循环已经退出，可以安全地交给 QUIC。
			winner = h.c
			e, err := p.n.adoptEndpoint("birthday", epPunch, h.c, "")
			if err != nil {
				winner = nil
				log.Printf("穿透端口启用失败: %v", err)
				return
			}
			log.Printf("随机端口穿透成功：%s", h.from)
			p.mu.Lock()
			old := p.extra
			p.extra = e
			p.mu.Unlock()
			if old != nil {
				p.n.dropEndpoint(old)
			}
			for range 3 {
				p.observe(pathKey{e, h.from})
				if !sleep(ctx, 250*time.Millisecond) {
					return
				}
			}
			return
		}
	}
}

// observe 把一个对端地址记为可用，并立即探测。
func (p *peer) observe(k pathKey) {
	p.mu.Lock()
	p.observed[k] = time.Now()
	p.mu.Unlock()
	p.ping(k)
}

// dropStaleExtra 丢掉断线已久的穿透端口。
func (p *peer) dropStaleExtra() {
	p.mu.Lock()
	e := p.extra
	stale := e != nil && p.sess == nil && time.Since(p.lastSeen) > 2*time.Minute && time.Since(e.since) > 2*time.Minute
	if stale {
		p.extra = nil
	}
	p.mu.Unlock()
	if stale {
		p.n.dropEndpoint(e)
	}
}
