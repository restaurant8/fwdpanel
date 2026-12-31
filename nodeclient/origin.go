package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"net"
	"slices"
	"time"
)

// 只在直连入口或最后一跳建立回源 TLS，验证系统根证书和服务名。
func originTLS(raw net.Conn, target, name string) (net.Conn, error) {
	if name == "" {
		name, _, _ = net.SplitHostPort(target)
	}
	c := tls.Client(raw, &tls.Config{ServerName: name, MinVersion: tls.VersionTLS12})
	raw.SetDeadline(time.Now().Add(dialTimeout))
	if err := c.Handshake(); err != nil {
		raw.Close()
		return nil, err
	}
	raw.SetDeadline(time.Time{})
	return c, nil
}

type responseGuard struct {
	*peekConn
	shape []int
}

func filterResponse(c net.Conn, shape []int, ip string) net.Conn {
	if len(shape) == 0 || (len(shape) == 1 && shape[0] == 2000) {
		return c
	}
	if a := net.ParseIP(ip); a != nil && a.To4() == nil && slices.Contains(shape, 2000) {
		return c
	}
	return &responseGuard{&peekConn{c, bufio.NewReaderSize(c, 16384+5)}, shape}
}

// 首次读响应时再判断，避免阻塞客户端发起请求。分段到达时最多额外等 1 秒。
func (g *responseGuard) Read(p []byte) (int, error) {
	if len(g.shape) > 0 {
		if _, err := g.r.Peek(1); err != nil {
			return 0, err
		}
		if g.SetReadDeadline(time.Now().Add(time.Second)) != nil {
			g.Close()
			return 0, errInboundBlocked
		}
		reject := rejectHeader(g.r, g.shape)
		g.SetReadDeadline(time.Time{})
		g.shape = nil
		if reject {
			g.Close()
			return 0, errors.New("TLS 入站策略已拦截响应")
		}
	}
	return g.r.Read(p)
}

func rejectHeader(r *bufio.Reader, shape []int) bool {
	b, _ := r.Peek(1)
	if len(b) == 0 {
		return false
	}
	switch b[0] {
	case 'H':
		if !slices.Contains(shape, 3) && !slices.Contains(shape, 4) {
			return false
		}
		p, err := r.Peek(12)
		if err != nil {
			return true
		}
		if !bytes.HasPrefix(p, []byte("HTTP/1.")) || p[8] != ' ' {
			return false
		}
		for _, b := range p[9:12] {
			if b < '0' || b > '9' {
				return false
			}
		}
		if string(p[9:12]) == "101" {
			return slices.Contains(shape, 4)
		}
		return slices.Contains(shape, 3)
	case 20, 21, 22, 23:
		if !slices.Contains(shape, 1) && !slices.Contains(shape, 2) {
			return false
		}
		h, err := r.Peek(5)
		if err != nil {
			return true
		}
		if h[1] != 3 || h[2] > 4 {
			return false
		}
		if slices.Contains(shape, 2) {
			return true
		}
		if h[0] != 22 {
			return false
		}
		p, ok := peekHandshake(r, 2)
		return !ok || oldServerHello(p)
	}
	return false
}

// TLS 1.3 仍使用旧版记录头，版本取 ServerHello 的 supported_versions 扩展。
func oldServerHello(p []byte) bool {
	if len(p) < 42 || p[0] != 2 || p[4] != 3 {
		return false
	}
	pos := 39 + int(p[38]) + 3
	if pos > len(p) {
		return false
	}
	if pos == len(p) {
		return p[5] <= 3
	}
	if pos+2 > len(p) {
		return false
	}
	end := pos + 2 + int(binary.BigEndian.Uint16(p[pos:]))
	if end > len(p) {
		return false
	}
	for i := pos + 2; i+4 <= end; {
		typ, n := binary.BigEndian.Uint16(p[i:]), int(binary.BigEndian.Uint16(p[i+2:]))
		i += 4
		if i+n > end {
			return false
		}
		if typ == 43 && n == 2 {
			return binary.BigEndian.Uint16(p[i:]) <= tls.VersionTLS12
		}
		i += n
	}
	return p[5] <= 3
}
