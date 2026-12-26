package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"os"
	"time"

	"github.com/apernet/quic-go"

	"directdrop/internal/congestion/bbr"
)

const alpn = "directdrop/1"

func selfSignedCert(key ed25519.PrivateKey) (tls.Certificate, error) {
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "DirectDrop"},
		NotBefore:    time.Unix(0, 0),
		NotAfter:     time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

func idFromCerts(certs []*x509.Certificate) (string, error) {
	if len(certs) == 0 {
		return "", errors.New("no certificate")
	}
	pub, ok := certs[0].PublicKey.(ed25519.PublicKey)
	if !ok {
		return "", errors.New("unexpected key type")
	}
	return deviceID(pub), nil
}

func peerIDFromConn(c *quic.Conn) (string, error) {
	return idFromCerts(c.ConnectionState().TLS.PeerCertificates)
}

// 双向 TLS 1.3。不看证书链，只看公钥是不是 iCloud 名片里的那一把；
// TLS 握手本身证明对方持有对应的私钥。

func (n *Node) serverTLS() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{alpn},
		Certificates: []tls.Certificate{n.tlsCert},
		ClientAuth:   tls.RequireAnyClientCert,
		VerifyConnection: func(cs tls.ConnectionState) error {
			id, err := idFromCerts(cs.PeerCertificates)
			if err != nil {
				return err
			}
			if n.peer(id) == nil {
				return errors.New("unknown device")
			}
			return nil
		},
	}
}

func (n *Node) clientTLS(want string) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{alpn},
		Certificates:       []tls.Certificate{n.tlsCert},
		ServerName:         "directdrop",
		InsecureSkipVerify: true, // 由下面的 VerifyConnection 做公钥固定
		VerifyConnection: func(cs tls.ConnectionState) error {
			id, err := idFromCerts(cs.PeerCertificates)
			if err != nil {
				return err
			}
			if id != want {
				return errors.New("wrong device")
			}
			return nil
		},
	}
}

func quicConfig() *quic.Config {
	return &quic.Config{
		// Tailscale 的 MTU 为 1280，要给 IPv6 和 UDP 头留空间。
		// 握手沿用 QUIC 最小包长，连通后再由路径 MTU 探测增大。
		InitialPacketSize:              1200,
		HandshakeIdleTimeout:           5 * time.Second,
		MaxIdleTimeout:                 15 * time.Second,
		KeepAlivePeriod:                4 * time.Second,
		InitialStreamReceiveWindow:     4 << 20,
		MaxStreamReceiveWindow:         32 << 20,
		InitialConnectionReceiveWindow: 16 << 20,
		MaxConnectionReceiveWindow:     128 << 20,
		MaxIncomingStreams:             4,
		MaxIncomingUniStreams:          1024,
	}
}

// useBBR 换掉默认的 NewReno。NewReno 遇到丢包就降速，跨网、跨国线路上会慢很多倍。
func useBBR(c *quic.Conn) {
	if os.Getenv("DIRECTDROP_CC") == "reno" { // 只用于对比测试
		return
	}
	size := min(c.InitialPacketSize(), bbr.GetInitialPacketSize(c.RemoteAddr()))
	if size <= 0 {
		size = bbr.GetInitialPacketSize(c.RemoteAddr())
	}
	c.SetCongestionControl(bbr.NewBbrSender(bbr.DefaultClock{}, size, bbr.ProfileStandard))
}
