package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
)

// TLS 透传时，只有明确配置的负载均衡器才可发送 PROXY v2。
// 在 net/http 设置读超时后再解码，慢头不会阻塞 Accept。
type proxyListener struct {
	net.Listener
	trusted []netip.Prefix
}
type proxyClient struct {
	net.Conn
	once sync.Once
	src  string
	err  error
}
type proxyClientKey struct{}

func (l proxyListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if peer, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		for _, p := range l.trusted {
			if p.Contains(peer.AddrPort().Addr().Unmap()) {
				return &proxyClient{Conn: c}, nil
			}
		}
	}
	return c, nil
}
func (c *proxyClient) header() error {
	var header [16]byte
	if _, err := io.ReadFull(c.Conn, header[:]); err != nil {
		return err
	}
	n := int(binary.BigEndian.Uint16(header[14:]))
	if string(header[:12]) != "\r\n\r\n\x00\r\nQUIT\n" || (header[12] != 0x21 && header[12] != 0x20) || n > 1024 {
		return errors.New("无效的代理头")
	}
	if header[12] == 0x20 {
		// HAProxy 自身的健康探测可以是 LOCAL，使用物理来源且忽略地址段。
		c.src = c.Conn.RemoteAddr().String()
		_, err := io.CopyN(io.Discard, c.Conn, int64(n))
		return err
	}
	var size int
	switch header[13] {
	case 0x11:
		size = 4
	case 0x21:
		size = 16
	default:
		return errors.New("代理协议仅支持 TCP")
	}
	if n < 2*size+4 {
		return errors.New("无效的代理地址长度")
	}
	var addr [36]byte
	if _, err := io.ReadFull(c.Conn, addr[:2*size+4]); err != nil {
		return err
	}
	if _, err := io.CopyN(io.Discard, c.Conn, int64(n-2*size-4)); err != nil {
		return err
	}
	ip, _ := netip.AddrFromSlice(addr[:size])
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() {
		return errors.New("代理来源无效")
	}
	c.src = netip.AddrPortFrom(ip, binary.BigEndian.Uint16(addr[2*size:])).String()
	return nil
}
func (c *proxyClient) Read(buf []byte) (int, error) {
	c.once.Do(func() { c.err = c.header() })
	if c.err != nil {
		return 0, c.err
	}
	return c.Conn.Read(buf)
}
func useProxyListener(s *http.Server, ln net.Listener, raw string) (net.Listener, error) {
	if raw == "" {
		return ln, nil
	}
	l := proxyListener{Listener: ln}
	for _, item := range strings.Split(raw, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(item))
		if err != nil || p.Bits() == 0 {
			return nil, errors.New("请指定可信 HAProxy 地址的 CIDR，禁止全网信任")
		}
		l.trusted = append(l.trusted, p.Masked())
	}
	s.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		if wrapped, ok := c.(interface{ NetConn() net.Conn }); ok {
			c = wrapped.NetConn()
		}
		if pc, ok := c.(*proxyClient); ok {
			return context.WithValue(ctx, proxyClientKey{}, pc)
		}
		return ctx
	}
	next := s.Handler
	s.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, ok := r.Context().Value(proxyClientKey{}).(*proxyClient); ok {
			if c.src == "" {
				w.WriteHeader(400)
				return
			}
			r.RemoteAddr = c.src
		}
		next.ServeHTTP(w, r)
	})
	return l, nil
}
