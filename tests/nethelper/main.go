// nethelper：测试用的迷你 STUN 服务器，以及用 TUN 模拟带延迟、丢包、限速的广域网。
package main

import (
	"encoding/binary"
	"flag"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func main() {
	stun := flag.String("stun", "", "逗号分隔的 STUN 监听地址")
	tun := flag.String("tun", "", "TUN 设备名")
	delay := flag.Duration("delay", 0, "单向延迟")
	loss := flag.Float64("loss", 0, "丢包率 0-1")
	rate := flag.Float64("mbps", 0, "每个方向的带宽，0 为不限")
	flow := flag.Float64("flowmbps", 0, "运营商对单条 UDP 流的限速，0 为不限")
	flag.Parse()
	for _, a := range strings.Split(*stun, ",") {
		if a != "" {
			go serveStun(a)
		}
	}
	if *tun != "" {
		runWAN(*tun, *delay, *loss, *rate, *flow)
	}
	select {}
}

func serveStun(addr string) {
	c, err := net.ListenPacket("udp4", addr)
	if err != nil {
		log.Fatal(err)
	}
	b := make([]byte, 1500)
	for {
		n, from, err := c.ReadFrom(b)
		if err != nil || n < 20 {
			continue
		}
		u := from.(*net.UDPAddr)
		r := make([]byte, 32)
		binary.BigEndian.PutUint16(r, 0x0101)
		binary.BigEndian.PutUint16(r[2:], 12)
		copy(r[4:20], b[4:20])
		binary.BigEndian.PutUint16(r[20:], 0x0020)
		binary.BigEndian.PutUint16(r[22:], 8)
		r[25] = 1
		binary.BigEndian.PutUint16(r[26:], uint16(u.Port)^0x2112)
		binary.BigEndian.PutUint32(r[28:], binary.BigEndian.Uint32(u.IP.To4())^0x2112A442)
		c.WriteTo(r, from)
	}
}

type pkt struct {
	b  []byte
	at time.Time
}

func runWAN(name string, delay time.Duration, loss, mbps, flowMbps float64) {
	f, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
	if err != nil {
		log.Fatal(err)
	}
	var ifr struct {
		name  [16]byte
		flags uint16
		_     [22]byte
	}
	copy(ifr.name[:], name)
	ifr.flags = unix.IFF_TUN | unix.IFF_NO_PI
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.TUNSETIFF, uintptr(unsafe.Pointer(&ifr))); e != 0 {
		log.Fatal(e)
	}
	queues := map[uint32]chan pkt{}
	next := map[uint32]time.Time{}
	type flowKey struct {
		src, dst uint32
		ports    uint32
	}
	flows := map[flowKey]time.Time{}
	const maxQueue = 50 * time.Millisecond // 路由器缓冲区
	for {
		b := make([]byte, 65536)
		n, err := f.Read(b)
		if err != nil {
			log.Fatal(err)
		}
		if n < 20 || b[0]>>4 != 4 {
			continue
		}
		if loss > 0 && rand.Float64() < loss {
			continue
		}
		dst := binary.BigEndian.Uint32(b[16:])
		now := time.Now()
		at := now
		if ihl := int(b[0]&0xf) * 4; flowMbps > 0 && b[9] == 17 && n >= ihl+4 {
			k := flowKey{binary.BigEndian.Uint32(b[12:]), dst, binary.BigEndian.Uint32(b[ihl:])}
			if q := flows[k]; q.After(at) {
				at = q
			}
			if at.Sub(now) > maxQueue {
				continue
			}
			flows[k] = at.Add(time.Duration(float64(n*8) / flowMbps * 1000))
		}
		shaped := at
		if mbps > 0 {
			if q := next[dst]; q.After(at) {
				at = q
			}
			if at.Sub(shaped) > maxQueue {
				continue
			}
			next[dst] = at.Add(time.Duration(float64(n*8) / mbps * 1000))
		}
		q := queues[dst]
		if q == nil {
			q = make(chan pkt, 1<<16)
			queues[dst] = q
			go func() {
				for p := range q {
					if d := time.Until(p.at); d > 0 {
						time.Sleep(d)
					}
					f.Write(p.b)
				}
			}()
		}
		select {
		case q <- pkt{b[:n:n], at.Add(delay)}:
		default:
		}
	}
}
