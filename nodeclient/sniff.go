package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// 入站屏蔽：入口在转发前先看一眼连接的开头，识别协议和访问的域名，按入口设备组的设置拦截。
// 只对 TCP 生效。识别靠连接最初的数据，不保证没有遗漏。
type filterCfg struct {
	BlockedProtocol []string `json:"blocked_protocol"` // 可取 socks、http、tls
	BlockedHost     []string `json:"blocked_host"`     // 域名黑名单（后缀匹配，对 HTTP Host 和 TLS SNI）
	AllowedHost     []string `json:"allowed_host"`     // 域名白名单（后缀匹配）；设置后识别不出域名的连接也会被拒绝
	BlockedPath     []string `json:"blocked_path"`     // HTTP 路径黑名单（后缀匹配）
}

func (f *filterCfg) active() bool {
	return f != nil && len(f.BlockedProtocol)+len(f.BlockedHost)+len(f.AllowedHost)+len(f.BlockedPath) > 0
}

// peekConn 让我们能先查看连接开头的数据，之后再原样转发。
type peekConn struct {
	net.Conn
	r *bufio.Reader
}

func (p *peekConn) Read(b []byte) (int, error) { return p.r.Read(b) }
func (p *peekConn) CloseWrite() error {
	if cw, ok := p.Conn.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return p.Conn.Close()
}

var httpMethods = []string{"GET ", "POST ", "HEAD ", "PUT ", "DELETE ", "OPTIONS ", "CONNECT ", "PATCH "}

// sniff 返回识别出的协议（socks / http / tls / 空）、域名和 HTTP 路径。
func sniff(data []byte) (proto, host, path string) {
	switch {
	case len(data) >= 3 && data[0] == 0x05 && int(data[1]) <= len(data)-2 && data[1] > 0:
		return "socks", "", ""
	case len(data) >= 8 && data[0] == 0x04 && (data[1] == 1 || data[1] == 2):
		return "socks", "", ""
	case len(data) >= 6 && data[0] == 0x16 && data[1] == 0x03:
		return "tls", tlsSNI(data), ""
	}
	for _, m := range httpMethods {
		if bytes.HasPrefix(data, []byte(m)) {
			// 首部和请求体常在同一包里。只复制需要保留的字段，遇到空行即止。
			line, headers, _ := bytes.Cut(data[len(m):], []byte("\r\n"))
			for field := range bytes.FieldsSeq(line) {
				p, _, _ := bytes.Cut(field, []byte("?"))
				path = string(p)
				break
			}
			var rawHost []byte
			for l := range bytes.SplitSeq(headers, []byte("\r\n")) {
				if len(l) == 0 {
					break
				}
				if k, v, ok := bytes.Cut(l, []byte(":")); ok && bytes.EqualFold(k, []byte("Host")) {
					rawHost = v
				}
			}
			host = string(bytes.TrimSpace(rawHost))
			if strings.Contains(host, ":") {
				if h, _, err := net.SplitHostPort(host); err == nil {
					host = h
				}
			}
			return "http", strings.ToLower(host), path
		}
	}
	return "", "", ""
}

// tlsSNI 从 ClientHello 里取出 SNI，取不到返回空。
func tlsSNI(b []byte) string {
	// 记录头(5) + 握手头(4) + 版本(2) + 随机数(32)
	if len(b) < 43 || b[5] != 0x01 {
		return ""
	}
	p := 43
	skip := func(lenBytes int) bool {
		if p+lenBytes > len(b) {
			return false
		}
		n := 0
		for i := 0; i < lenBytes; i++ {
			n = n<<8 | int(b[p+i])
		}
		p += lenBytes + n
		return p <= len(b)
	}
	if !skip(1) || !skip(2) || !skip(1) || p+2 > len(b) { // session id、cipher suites、compression
		return ""
	}
	end := p + 2 + (int(b[p])<<8 | int(b[p+1]))
	p += 2
	if end > len(b) {
		end = len(b)
	}
	for p+4 <= end {
		typ := int(b[p])<<8 | int(b[p+1])
		l := int(b[p+2])<<8 | int(b[p+3])
		p += 4
		if p+l > end {
			return ""
		}
		if typ == 0 && l >= 5 { // server_name: 列表长度(2) 类型(1) 名字长度(2) 名字
			n := int(b[p+3])<<8 | int(b[p+4])
			if p+5+n <= end {
				return strings.ToLower(string(b[p+5 : p+5+n]))
			}
			return ""
		}
		p += l
	}
	return ""
}

func suffixMatch(list []string, s string) bool {
	for _, x := range list {
		if x != "" && strings.HasSuffix(s, strings.ToLower(x)) {
			return true
		}
	}
	return false
}

func (f *filterCfg) permitsHost(host string) bool {
	host = strings.ToLower(host)
	return (len(f.AllowedHost) == 0 || suffixMatch(f.AllowedHost, host)) && !suffixMatch(f.BlockedHost, host)
}

const (
	sniffGrace         = 20 * time.Millisecond
	sniffFirstTimeout  = 400 * time.Millisecond
	sniffHeaderTimeout = 800 * time.Millisecond
	sniffIdleTimeout   = 90 * time.Second
)

var errInboundBlocked = errors.New("入站策略拒绝首包")

// screen 优先在连接目标前检查客户端。白名单必须先有域名可供校验。
// 发送 Proxy Protocol 时沿用原等待时间，避免过早向目标发送客户端信息。
func screen(c net.Conn, f *filterCfg, sendPP bool) (net.Conn, bool) {
	pc := &peekConn{c, bufio.NewReaderSize(c, 4096)}
	grace := sniffGrace
	if len(f.AllowedHost) > 0 || sendPP {
		grace = sniffFirstTimeout
	}
	if err := c.SetReadDeadline(time.Now().Add(grace)); err != nil {
		return pc, false
	}
	_, err := pc.r.Peek(1)
	if err == nil {
		return pc, pc.checkHeader(f)
	}
	if c.SetReadDeadline(time.Time{}) != nil || len(f.AllowedHost) > 0 {
		return pc, false
	}
	if err == io.EOF { // 客户端先半关闭，仍可接收服务端数据。
		return pc, true
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		return pc, false
	}
	// 允许 SSH、SMTP、MySQL 等先返回欢迎语。客户端即使迟到，首包也必须通过检查。
	return &pendingScreen{peekConn: pc, filter: f, start: time.Now(), idle: sniffIdleTimeout}, true
}

// 每个方向只有一个转发协程。写方向只更新活动时间，读方向独占过滤状态和读截止时间。
type pendingScreen struct {
	*peekConn
	filter    *filterCfg
	start     time.Time
	idle      time.Duration
	lastWrite atomic.Int64 // 从 start 起的纳秒数，-1 表示已完成首包检查
}

func (p *pendingScreen) Write(b []byte) (int, error) {
	n, err := p.Conn.Write(b)
	if n > 0 {
		if last := p.lastWrite.Load(); last >= 0 {
			p.lastWrite.CompareAndSwap(last, int64(time.Since(p.start)))
		}
	}
	return n, err
}

func (p *pendingScreen) Read(b []byte) (int, error) {
	if p.filter != nil {
		if len(b) == 0 {
			return 0, nil
		}
		// 等待首包时，持续单向下发的连接也算活跃。仅空闲超时后复查时间。
		for {
			last := p.lastWrite.Load()
			if last < 0 {
				return 0, errInboundBlocked
			}
			if err := p.SetReadDeadline(p.start.Add(time.Duration(last) + p.idle)); err != nil {
				return 0, err
			}
			_, err := p.r.Peek(1)
			if err == nil {
				break
			}
			if errors.Is(err, os.ErrDeadlineExceeded) && last != p.lastWrite.Load() {
				continue
			}
			p.SetReadDeadline(time.Time{})
			return 0, err
		}
		p.lastWrite.Store(-1)
		if !p.checkHeader(p.filter) {
			return 0, errInboundBlocked
		}
		p.filter = nil
	}
	return p.peekConn.Read(b)
}

// 调用前已缓冲至少一个字节。遇到需要检查且尚未到齐的首部，超时或超限均拒绝。
// 成功后由原读取器继续转发，包括同一次读入的首部和负载。
func (pc *peekConn) checkHeader(f *filterCfg) bool {
	defer pc.SetReadDeadline(time.Time{})
	var data []byte
	var scan httpHeaderScan
	waiting := false
	for {
		n := pc.r.Buffered()
		data, _ = pc.r.Peek(n)
		if !f.needHeader(data, &scan) {
			break
		}
		if !waiting {
			if pc.SetReadDeadline(time.Now().Add(sniffHeaderTimeout)) != nil {
				return false
			}
			waiting = true
		}
		if _, err := pc.r.Peek(n + 1); err != nil {
			return false
		}
	}
	proto, host, path := sniff(data)
	return (proto == "" || !suffixMatch(f.BlockedProtocol, proto)) && f.permitsHost(host) &&
		(path == "" || !suffixMatch(f.BlockedPath, strings.ToLower(path)))
}

// 只等待当前策略需要的字段。已不可能是受控协议的短报文可以立即转发。
func (f *filterCfg) needHeader(data []byte, scan *httpHeaderScan) bool {
	n := len(data)
	host := len(f.AllowedHost) > 0 || len(f.BlockedHost) > 0
	switch data[0] {
	case 4:
		return suffixMatch(f.BlockedProtocol, "socks") && (n < 2 || ((data[1] == 1 || data[1] == 2) && n < 8))
	case 5:
		return suffixMatch(f.BlockedProtocol, "socks") && (n < 2 || n < 2+int(data[1]))
	case 0x16:
		blockTLS := suffixMatch(f.BlockedProtocol, "tls")
		if !(host || blockTLS) || (n >= 2 && data[1] != 3) {
			return false
		}
		if n < 6 {
			return true
		}
		return !blockTLS && n < 5+(int(data[3])<<8|int(data[4]))
	}
	blockHTTP := suffixMatch(f.BlockedProtocol, "http")
	if !host && !blockHTTP && len(f.BlockedPath) == 0 {
		return false
	}
	for _, m := range httpMethods {
		if n < len(m) && bytes.HasPrefix([]byte(m), data) {
			return true
		}
		if !bytes.HasPrefix(data, []byte(m)) {
			continue
		}
		if blockHTTP {
			return false
		}
		return scan.needMore(data, host)
	}
	return false
}

// Peek 的数据只会增长。分段到达时沿用上次的搜索位置，保留可能跨段的回车。
type httpHeaderScan struct{ line, next int }

func (s *httpHeaderScan) needMore(data []byte, host bool) bool {
	for {
		i := bytes.Index(data[s.next:], []byte("\r\n"))
		if i < 0 {
			s.next = max(s.line, len(data)-1)
			return true
		}
		end := s.next + i
		if !host || end == s.line {
			return false
		}
		// 完整的 Host 行已足够核对路径和域名，无须等待后续的大字段。
		name, _, found := bytes.Cut(data[s.line:end], []byte(":"))
		if found && bytes.EqualFold(name, []byte("Host")) {
			return false
		}
		s.line, s.next = end+2, end+2
	}
}
