package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apernet/quic-go"
)

// msg 是控制流上的消息：4 字节长度 + JSON。
type msg struct {
	T      string       `json:"t"`
	ID     string       `json:"id,omitempty"`
	Reason string       `json:"reason,omitempty"`
	Offer  *manifest    `json:"offer,omitempty"`
	Have   []byte       `json:"have,omitempty"` // 位图：已经收到的块
	Bytes  int64        `json:"bytes,omitempty"`
	Lane   int          `json:"lane,omitempty"`
	Addrs  []string     `json:"addrs,omitempty"`
	Routes *routeUpdate `json:"routes,omitempty"`
}

const (
	msgOffer    = "offer"    // 发送方：想发这些文件
	msgWant     = "want"     // 接收方：接受，附上已有的块；核对发现缺块时会再发一次
	msgSent     = "sent"     // 发送方：缺的块全部发完，且源文件没有变化
	msgProgress = "progress" // 接收方：已落盘的字节数
	msgDone     = "done"     // 接收方：文件已放到目标目录
	msgFail     = "fail"     // 任一方：无法继续
	msgCancel   = "cancel"   // 任一方：用户取消

	maxMsg = 256 << 20
)

type session struct {
	p     *peer
	conn  *quic.Conn
	ctl   *quic.Stream
	ep    *endpoint // 主通道所在的端口
	since time.Time

	wmu          sync.Mutex
	routeChanged chan struct{}

	lmu      sync.Mutex
	lanes    []*lane
	freed    chan struct{} // 有空位或通道增减时关闭并换新
	setups   map[int]*laneSetup
	nextLane int
	learned  int          // 上次验证过有用的额外通道数，只由调节器读写
	tx       atomic.Int64 // 已写入网络的字节数，调节器用来测速
}

func newSession(p *peer, conn *quic.Conn, ctl *quic.Stream, ep *endpoint) *session {
	useBBR(conn)
	s := &session{
		p: p, conn: conn, ctl: ctl, ep: ep, since: time.Now(),
		routeChanged: make(chan struct{}, 1),
		freed:        make(chan struct{}), setups: map[int]*laneSetup{}, nextLane: 2,
	}
	if p.isDialer() {
		s.nextLane = 1 // 两端各用奇数和偶数编号，同时发起也不会撞
	}
	s.lanes = []*lane{{conn: conn}}
	return s
}

func (s *session) remote() netip.AddrPort {
	if ua, ok := s.conn.RemoteAddr().(*net.UDPAddr); ok {
		return netip.AddrPortFrom(ua.AddrPort().Addr().Unmap(), uint16(ua.Port))
	}
	return netip.AddrPort{}
}

func (s *session) isLAN() bool { return isLANAddr(s.remote().Addr()) }

func (s *session) pathLabel() string {
	a := s.remote().Addr()
	switch {
	case s.viaTailscale():
		return "经 Tailscale"
	case isLANAddr(a):
		return "局域网直连"
	case cgnatPrefix.Contains(a) || fakeipPrefix.Contains(a):
		return "经 VPN"
	case a.Is6():
		return "互联网直连 IPv6"
	}
	return "互联网直连"
}

func (s *session) rtt() time.Duration { return s.conn.ConnectionStats().SmoothedRTT }

func (s *session) alive() bool { return s.conn.Context().Err() == nil }

func (s *session) close(reason string) { s.conn.CloseWithError(0, reason) }

func (s *session) send(m msg) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(b) > maxMsg {
		return errors.New("文件数量过多，请先打包再发送")
	}
	hdr := binary.BigEndian.AppendUint32(nil, uint32(len(b)))
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if _, err := s.ctl.Write(hdr); err != nil {
		return err
	}
	_, err = s.ctl.Write(b)
	return err
}

func (s *session) run() {
	// 发一个空消息，让对方的 AcceptStream 立刻返回。
	s.send(msg{T: "hello"})
	go s.shareRoutes()
	go s.acceptChunks(s.conn)
	go s.tune()
	s.p.n.xfer.onSession(s)
	err := s.readControl()
	s.conn.CloseWithError(0, "bye")
	s.closeLanes()
	s.p.n.xfer.onSessionClosed(s)
	s.p.detach(s, err)
}

func (s *session) readControl() error {
	r := bufio.NewReader(s.ctl)
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return err
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n > maxMsg {
			return fmt.Errorf("control message too large: %d", n)
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return err
		}
		var m msg
		if err := json.Unmarshal(b, &m); err != nil {
			return err
		}
		if m.T == "routes" {
			s.receiveRoutes(m.Routes)
			continue
		}
		if !s.onLaneMsg(m) {
			s.p.n.xfer.onMessage(s, m)
		}
	}
}

func (s *session) acceptChunks(conn *quic.Conn) {
	for {
		st, err := conn.AcceptUniStream(conn.Context())
		if err != nil {
			return
		}
		go s.p.n.xfer.onChunk(s, st)
	}
}
