package main

import (
	"crypto/rand"
	"encoding/binary"
	"net"
	"net/netip"
)

// 只实现 RFC 5389 里需要的那一点：发 Binding Request，读出自己的公网地址。

const stunMagic = 0x2112A442

type stunTx [12]byte

func newStunRequest() (stunTx, []byte) {
	var tx stunTx
	rand.Read(tx[:])
	b := make([]byte, 20)
	binary.BigEndian.PutUint16(b[0:], 0x0001)
	binary.BigEndian.PutUint32(b[4:], stunMagic)
	copy(b[8:], tx[:])
	return tx, b
}

func isStun(b []byte) bool {
	return len(b) >= 20 && b[0] <= 1 && binary.BigEndian.Uint32(b[4:]) == stunMagic
}

func parseStunResponse(b []byte) (stunTx, netip.AddrPort, bool) {
	var tx stunTx
	if !isStun(b) || binary.BigEndian.Uint16(b) != 0x0101 {
		return tx, netip.AddrPort{}, false
	}
	copy(tx[:], b[8:20])
	n := int(binary.BigEndian.Uint16(b[2:]))
	if 20+n > len(b) {
		return tx, netip.AddrPort{}, false
	}
	attrs := b[20 : 20+n]
	var plain netip.AddrPort
	for len(attrs) >= 4 {
		typ, l := binary.BigEndian.Uint16(attrs), int(binary.BigEndian.Uint16(attrs[2:]))
		if 4+l > len(attrs) {
			break
		}
		v := attrs[4 : 4+l]
		switch typ {
		case 0x0020, 0x8020: // XOR-MAPPED-ADDRESS
			if ap, ok := stunAddr(v, b[4:20]); ok {
				return tx, ap, true
			}
		case 0x0001: // MAPPED-ADDRESS
			if ap, ok := stunAddr(v, nil); ok {
				plain = ap
			}
		}
		attrs = attrs[min(len(attrs), 4+(l+3)&^3):]
	}
	return tx, plain, plain.IsValid()
}

func stunAddr(v, xor []byte) (netip.AddrPort, bool) {
	if len(v) < 8 {
		return netip.AddrPort{}, false
	}
	size := map[byte]int{1: net.IPv4len, 2: net.IPv6len}[v[1]]
	if size == 0 || len(v) < 4+size {
		return netip.AddrPort{}, false
	}
	port := binary.BigEndian.Uint16(v[2:])
	ip := append([]byte(nil), v[4:4+size]...)
	if xor != nil {
		port ^= stunMagic >> 16
		for i := range ip {
			ip[i] ^= xor[i]
		}
	}
	a, ok := netip.AddrFromSlice(ip)
	return netip.AddrPortFrom(a.Unmap(), port), ok
}
