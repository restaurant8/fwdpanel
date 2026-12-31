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
	Shape          []int    `json:"shape"`
	Mode           int      `json:"mode"`
	SNIs           []string `json:"snis"`
	EmptySNI       bool     `json:"empty_sni"`
	ForceEmptySNI  bool     `json:"force_empty_sni"`
	ALPN           []string `json:"alpn"`
	Cert           string   `json:"cert"`
	Key            string   `json:"key"`
	RejectEmptySNI bool     `json:"reject_empty_sni"`
}

func tlsModeOf(c *ruleCfg) int {
	if c.TLS == nil {
		return 0
	}
	return c.TLS.Mode
}

func (t *tlsCfg) hasSNI(sni string) bool {
	for _, s := range t.SNIs {
		if s == sni {
			return true
		}
	}
	return false
}

var (
	defaultCertOnce sync.Once
	defaultCert     *tls.Certificate
	certCache       sync.Map // 证书 PEM -> *tls.Certificate
)

// certFor 返回规则配置的证书；没配置或解析失败时用本进程自动生成的自签证书。
func certFor(t *tlsCfg) *tls.Certificate {
	if t != nil && t.Cert != "" {
		if c, ok := certCache.Load(t.Cert); ok {
			return c.(*tls.Certificate)
		}
		if c, err := tls.X509KeyPair([]byte(t.Cert), []byte(t.Key)); err == nil {
			certCache.Store(t.Cert, &c)
			return &c
		}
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
