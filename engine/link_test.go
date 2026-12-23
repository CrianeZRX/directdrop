package main

import (
	"crypto/ed25519"
	"strings"
	"testing"
)

func testDevice(t *testing.T) Device {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return Device{Proto: protoVersion, ID: deviceID(pub), Name: "小雨的 MacBook", Kind: "laptop", PubKey: pub, PunchKey: make([]byte, 32),
		Candidates: []string{"192.168.1.5:41000", "[2001:db8::1]:41000", "203.0.113.9:41000"}, NAT: "cone", Updated: 1}
}

func TestLinkCode(t *testing.T) {
	d := testDevice(t)
	code := encodeLink(d)
	wrapped := code[:60] + "\n" + code[60:120] + " \r\n" + code[120:]
	for _, s := range []string{code, " " + code + "\n", "连接码：" + code + "，收到了吗", code + " ok thanks", wrapped, wrapped + "\nok"} {
		got, err := decodeLink(s)
		if err != nil || got.ID != d.ID || strings.Join(got.Candidates, " ") != strings.Join(d.Candidates, " ") {
			t.Errorf("%q: %v", s, err)
		}
	}
	flip := "A" // 改掉一个字符；它本来就是 A 的话换成 B
	if code[40] == 'A' {
		flip = "B"
	}
	for _, s := range []string{"", "你好", "DirectDrop", "DirectDrop-", code[:len(code)-9], code[:40] + flip + code[41:], strings.ToLower(code)} {
		if _, err := decodeLink(s); err == nil {
			t.Errorf("不该接受 %q", s)
		}
	}
	d.ID = strings.Repeat("0", len(d.ID))
	if _, err := decodeLink(encodeLink(d)); err == nil {
		t.Error("接受了编号和公钥对不上的连接码")
	}
}

func TestCardName(t *testing.T) {
	for _, c := range []struct {
		in, id string
		hidden bool
	}{
		{"abc.json", "abc", false}, {"abc 2.json", "abc", false}, {".abc.json.icloud", "abc", true},
		{".DS_Store", "", false}, {"说明.txt", "", false},
	} {
		if id, h := cardName(c.in); id != c.id || h != c.hidden {
			t.Errorf("%s: 得到 %q %v", c.in, id, h)
		}
	}
}
