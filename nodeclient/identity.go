package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"
)

// 在线冷启动更换节点身份。只有首次同步临时失败，才使用已认证快照中的旧身份。
// 主循环在启动任何隧道和修复 goroutine 前完成选择，后续同步不切换正在使用的证书。
var startupIdentity *tls.Certificate

func freshNodeIdentity() (*tls.Certificate, error) {
	return issueCert(x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth)
}

// 独立 TLS 入站继续使用另外的服务器证书，不共享节点的私钥。
var localIdentity = sync.OnceValues(func() (*tls.Certificate, error) {
	if startupIdentity != nil {
		return startupIdentity, nil
	}
	return freshNodeIdentity()
})

func selfSignedCert() (*tls.Certificate, error) {
	return issueCert(x509.ExtKeyUsageServerAuth)
}

func issueCert(usage ...x509.ExtKeyUsage) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano()),
		Subject:      pkix.Name{CommonName: "nodeclient"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  usage,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}

func spkiPin(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

func validPin(s string) bool {
	if len(s) != 2*sha256.Size {
		return false
	}
	nonzero := false
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
		nonzero = nonzero || c != '0'
	}
	return nonzero
}

func tlsProtocol(proto string) bool {
	return proto == "tls" || proto == "tls_simple" || proto == ""
}

func (o *outCfg) usesNodeTLS(datagram bool) bool {
	return o.Reverse || (tlsProtocol(o.Proto) && (!datagram || len(o.UDPAddrs) == 0))
}

// 编译一次后只读。动态地址固定到节点，只有面板显式标记的静态地址（node_id=0）
// 可以使用本组多个指纹。排序让普通同步保持相同的连接池键。
type peerPins struct {
	byNode  map[uint]string
	allowed map[string]bool
	static  string
}

func compilePins(nodes map[uint]string) *peerPins {
	p := &peerPins{byNode: make(map[uint]string), allowed: make(map[string]bool)}
	var keys []string
	for id, pin := range nodes {
		if id == 0 || !validPin(pin) {
			continue
		}
		p.byNode[id] = pin
		if !p.allowed[pin] {
			p.allowed[pin] = true
			keys = append(keys, pin)
		}
	}
	slices.Sort(keys)
	p.static = strings.Join(keys, ",")
	return p
}

func (p *peerPins) accepts(pin string) bool { return p != nil && p.allowed[pin] }

func (o *outCfg) serverPins(i int) string {
	if o.peers == nil || i >= len(o.NodeIDs) {
		return ""
	}
	if id := o.NodeIDs[i]; id != 0 {
		return o.peers.byNode[id]
	}
	return o.peers.static
}

func (s *syncResp) bindTLS() {
	groups := make(map[uint]*peerPins, len(s.TLSPeers))
	for id, peers := range s.TLSPeers {
		if id != 0 {
			groups[id] = compilePins(peers)
		}
	}
	for i := range s.Rules {
		r := &s.Rules[i]
		r.fromPeers = groups[r.TLSFromGroup]
		for _, start := range []*outCfg{r.Out, r.Next} {
			for o := start; o != nil; o = o.Fallback {
				o.peers = groups[o.GroupID]
			}
		}
	}
}

var (
	errMissingPin   = errors.New("缺少节点公钥指纹，请核对面板、节点版本和安全同步地址")
	errPeerIdentity = errors.New("节点 TLS 对端身份校验失败")
)

// Go TLS 1.3 的 CertificateVerify 验证私钥持有。这里再核对公钥与受信面板
// 分发的身份、证书有效期和用途。没有基于首次连接的信任，也没有证书错误回退。
func checkNodeCertificate(usage x509.ExtKeyUsage, allowed func(string) bool) func(tls.ConnectionState) error {
	return func(state tls.ConnectionState) error {
		if state.Version != tls.VersionTLS13 || len(state.PeerCertificates) != 1 {
			return errPeerIdentity
		}
		leaf := state.PeerCertificates[0]
		now := time.Now()
		if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) ||
			leaf.IsCA || len(leaf.UnhandledCriticalExtensions) > 0 ||
			leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 || !slices.Contains(leaf.ExtKeyUsage, usage) ||
			!allowed(spkiPin(leaf)) {
			return errPeerIdentity
		}
		return nil
	}
}

func nodeServerTLS(alpn []string, authorized func(string) bool) (*tls.Config, error) {
	cert, err := localIdentity()
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{*cert}, NextProtos: alpn,
		ClientAuth:             tls.RequireAnyClientCert,
		VerifyConnection:       checkNodeCertificate(x509.ExtKeyUsageClientAuth, authorized),
		SessionTicketsDisabled: true,
	}, nil
}

func nodeClientTLS(pins string, options *tunnelOptions) (*tls.Config, error) {
	if pins == "" {
		return nil, errMissingPin
	}
	cert, err := localIdentity()
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{*cert},
		// 对端证书为节点自签。仅替换公共 CA/DNS 验证，VerifyConnection 在每次握手中强制校验 SPKI。
		InsecureSkipVerify: true,
		VerifyConnection: checkNodeCertificate(x509.ExtKeyUsageServerAuth, func(pin string) bool {
			for expected := range strings.SplitSeq(pins, ",") {
				if pin == expected {
					return true
				}
			}
			return false
		}),
		SessionTicketsDisabled: true,
	}
	if options != nil {
		cfg.ServerName = options.SNI
		cfg.NextProtos = options.ALPN
	}
	return cfg, nil
}
