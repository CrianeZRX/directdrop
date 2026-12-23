package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
)

// 打洞包：首字节的 0x40 位必须是 0，quic-go 才会把它当作非 QUIC 包交给我们。
// 用接收方名片里的 PunchKey 做 HMAC，外人既不能伪造，也探测不出这个端口在做什么。

const (
	punchMagic = 0x2D
	punchPing  = 1
	punchPong  = 2
	punchLen   = 1 + 1 + 16 + 8 + 16
)

func buildPunch(typ byte, fromID string, nonce uint64, receiverKey []byte) []byte {
	b := make([]byte, punchLen)
	b[0], b[1] = punchMagic, typ
	id, _ := hex.DecodeString(fromID)
	copy(b[2:18], id)
	binary.BigEndian.PutUint64(b[18:], nonce)
	copy(b[26:], punchMAC(b[:26], receiverKey))
	return b
}

func parsePunch(b, myKey []byte) (typ byte, fromID string, nonce uint64, ok bool) {
	if len(b) != punchLen || b[0] != punchMagic || !hmac.Equal(b[26:], punchMAC(b[:26], myKey)) {
		return 0, "", 0, false
	}
	return b[1], hex.EncodeToString(b[2:18]), binary.BigEndian.Uint64(b[18:]), true
}

func punchMAC(b, key []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(b)
	return m.Sum(nil)[:16]
}
