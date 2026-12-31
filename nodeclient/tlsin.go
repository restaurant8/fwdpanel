package main

import (
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync"
	"time"
)

// TLS 入站：入口自己完成 TLS 握手，把里面的明文流量按规则转发。
// 仅支持模式 1（独立 TLS 端口）。
type tlsCfg struct {
	certMu                sync.Mutex
	cachedCert, cachedKey string
	parsed                *tls.Certificate
	Shape                 []int    `json:"shape"`
	Mode                  int      `json:"mode"`
	SNIs                  []string `json:"snis"`
	EmptySNI              bool     `json:"empty_sni"`
	ForceEmptySNI         bool     `json:"force_empty_sni"`
	ALPN                  []string `json:"alpn"`
	Cert                  string   `json:"cert"`
	Key                   string   `json:"key"`
	RejectEmptySNI        bool     `json:"reject_empty_sni"`
}

func tlsModeOf(c *ruleCfg) int {
	if c.TLS == nil {
		return 0
	}
	return c.TLS.Mode
}

func (t *tlsCfg) hasSNI(sni string) bool {
	for _, s := range t.SNIs {
		if strings.EqualFold(s, sni) {
			return true
		}
	}
	return false
}

var (
	defaultCertOnce sync.Once
	defaultCert     *tls.Certificate
)

// 仅在当前规则快照上缓存已解析的证书，轮换配置后旧私钥可随旧连接释放。
// 未指定证书可用自签证书。显式配置无效时拒绝握手，不能悄悄回退或复用旧私钥。
func certFor(t *tlsCfg) *tls.Certificate {
	if t != nil && (t.Cert != "" || t.Key != "") {
		t.certMu.Lock()
		defer t.certMu.Unlock()
		if t.cachedCert != t.Cert || t.cachedKey != t.Key {
			t.cachedCert, t.cachedKey, t.parsed = t.Cert, t.Key, nil
			if cert, err := tls.X509KeyPair([]byte(t.Cert), []byte(t.Key)); err == nil {
				t.parsed = &cert
			}
		}
		return t.parsed
	}
	defaultCertOnce.Do(func() { defaultCert, _ = selfSignedCert() })
	return defaultCert
}

// tlsAccept 使用当前端口自己的证书与 ALPN，握手后再校验 SNI。
func tlsAccept(raw net.Conn, own *tlsCfg) (*tls.Conn, string, error) {
	cert := certFor(own)
	if cert == nil {
		return nil, "", errors.New("没有可用的证书")
	}
	conf := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*cert}, NextProtos: own.ALPN}
	c := tls.Server(raw, conf)
	raw.SetDeadline(time.Now().Add(10 * time.Second))
	err := c.Handshake()
	raw.SetDeadline(time.Time{})
	if err != nil {
		return nil, "", err
	}
	return c, strings.ToLower(c.ConnectionState().ServerName), nil
}

// allows 判断握手结果是否满足这条规则的 SNI / ALPN 要求。
func (t *tlsCfg) allows(sni, alpn string) bool {
	if t.Mode != 1 || (len(t.ALPN) > 0 && alpn == "") {
		return false // 规则要求 ALPN，客户端没有提供
	}
	if sni == "" {
		return t.EmptySNI && !t.RejectEmptySNI
	}
	if t.EmptySNI {
		return !t.ForceEmptySNI
	}
	return t.hasSNI(sni)
}
