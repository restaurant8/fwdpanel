package main

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// 隧道握手：入口连上出口后发送一行 JSON，出口回复一行文本。
//
//	-> {"rule":12,"target":"1.2.3.4:443","net":"tcp","ts":1700000000,"sig":"..."}\n
//	   需要向目标发送 Proxy Protocol 时再带上 pp（版本）、src（客户端地址）、dst（入口地址）
//	<- OK\n            成功，之后双向透传（udp 时每个包前加 2 字节长度）
//	<- ERR <原因>\n    目标连接失败（入口可以换下一个目标重试）
//	<- DENY <原因>\n   签名错误或目标不在规则内
//
// sig 是用隧道密钥对其余字段做的 HMAC，密钥本身不在线路上传输，
// 所以不加密的 ws 隧道也不会泄露密钥。
type tunnelHello struct {
	Rule   uint   `json:"rule"`
	Target string `json:"target"`
	Net    string `json:"net"`
	PP     int    `json:"pp,omitempty"`
	Src    string `json:"src,omitempty"`
	Dst    string `json:"dst,omitempty"`
	TS     int64  `json:"ts"`
	Sig    string `json:"sig"`
	Nonce  string `json:"nonce,omitempty"`
}

const helloMaxSkew = 120 // 秒，入口和出口的时钟差不能超过这个值

func (h *tunnelHello) sign(key string) string {
	m := hmac.New(sha256.New, []byte(key))
	if h.Nonce != "" {
		copy := *h
		copy.Sig = ""
		body, _ := json.Marshal(copy)
		m.Write([]byte("hello2\x00"))
		m.Write(body)
	} else {
		fmt.Fprintf(m, "%d|%s|%s|%d|%s|%s|%d", h.Rule, h.Target, h.Net, h.PP, h.Src, h.Dst, h.TS)
	}
	return hex.EncodeToString(m.Sum(nil))
}

func (h *tunnelHello) verify(key string) bool {
	if key == "" {
		return false
	}
	if d := time.Now().Unix() - h.TS; d > helloMaxSkew || d < -helloMaxSkew {
		return false
	}
	return hmac.Equal([]byte(h.sign(key)), []byte(h.Sig))
}

// ---------- WebSocket 传输 ----------

// wsConn 把一条 WebSocket 包装成字节流。二进制消息是数据，文本消息 "EOF" 表示对端半关闭。
type wsConn struct {
	ws  *websocket.Conn
	r   io.Reader
	wmu sync.Mutex
	eof bool
}

func (c *wsConn) Read(p []byte) (int, error) {
	for {
		if c.eof {
			return 0, io.EOF
		}
		if c.r == nil {
			mt, r, err := c.ws.NextReader()
			if err != nil {
				return 0, err
			}
			if mt == websocket.TextMessage {
				c.eof = true
				continue
			}
			c.r = r
		}
		n, err := c.r.Read(p)
		if err == io.EOF {
			c.r = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (c *wsConn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := c.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *wsConn) CloseWrite() error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.ws.WriteMessage(websocket.TextMessage, []byte("EOF"))
}

func (c *wsConn) Close() error                       { return c.ws.Close() }
func (c *wsConn) LocalAddr() net.Addr                { return c.ws.LocalAddr() }
func (c *wsConn) RemoteAddr() net.Addr               { return c.ws.RemoteAddr() }
func (c *wsConn) SetReadDeadline(t time.Time) error  { return c.ws.SetReadDeadline(t) }
func (c *wsConn) SetWriteDeadline(t time.Time) error { return c.ws.SetWriteDeadline(t) }
func (c *wsConn) SetDeadline(t time.Time) error {
	c.ws.SetReadDeadline(t)
	return c.ws.SetWriteDeadline(t)
}

// ---------- 入口侧：选择出口并握手 ----------

var errNoEgress = errors.New("没有可用的出口节点")

// tunnelConn 在关闭时归还出口连接计数。
type tunnelConn struct {
	net.Conn
	once    sync.Once
	counter *atomic.Int64
	bytes   *atomic.Int64
	mux     *muxEntry
}

func (t *tunnelConn) Read(p []byte) (int, error) {
	n, err := t.Conn.Read(p)
	if t.bytes != nil && n > 0 {
		t.bytes.Add(int64(n))
	}
	return n, err
}

func (t *tunnelConn) Write(p []byte) (int, error) {
	n, err := t.Conn.Write(p)
	if t.bytes != nil && n > 0 {
		t.bytes.Add(int64(n))
	}
	return n, err
}

func (t *tunnelConn) Close() error {
	err := t.Conn.Close()
	t.once.Do(func() {
		t.counter.Add(-1)
		t.mux.release()
	})
	return err
}

func (t *tunnelConn) CloseWrite() error {
	if cw, ok := t.Conn.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return t.Conn.Close()
}

// 拨号、主动探测和复用使用完全相同的身份与超时逻辑。
func dialTransportBefore(out *outCfg, id routeKey, deadline time.Time) (net.Conn, error) {
	if deadline.IsZero() {
		deadline = time.Now().Add(dialTimeout)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	return dialTransportContext(ctx, out, id)
}

// DNS、TCP、协议协商共用一个截止时间。取消竞速只关闭本次尚未交付的连接。
func dialTransportContext(ctx context.Context, out *outCfg, id routeKey) (net.Conn, error) {
	addr := id.addr
	var conf *tls.Config
	switch out.Proto {
	case "ws", "http", "direct":
	case "tls", "tls_simple", "":
		var err error
		if conf, err = nodeClientTLS(id.pins, out.TLS); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("不支持的隧道协议")
	}
	deadline, _ := ctx.Deadline()
	var stop func() bool
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	dial := func(_ context.Context, network, a string) (net.Conn, error) {
		raw, err := dialOutContext(ctx, network, a)
		if err == nil {
			stop = context.AfterFunc(ctx, func() { raw.Close() })
		}
		return raw, err
	}
	if out.Proto == "ws" {
		d := websocket.Dialer{NetDialContext: dial}
		path, hdr := out.WSPath, http.Header{}
		if path == "" {
			path = "/tunnel"
		}
		if out.WSHost != "" {
			hdr.Set("Host", out.WSHost) // 经 CDN 时回源域名和连接地址不同
		}
		ws, _, err := d.DialContext(ctx, "ws://"+addr+path, hdr)
		if err != nil {
			return nil, err
		}
		return &wsConn{ws: ws}, nil
	}
	raw, err := dial(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if out.Proto == "direct" {
		return raw, nil
	}
	if out.Proto == "http" {
		raw.SetDeadline(deadline)
		path := out.WSPath
		if path == "" {
			path = "/tunnel"
		}
		host := out.WSHost
		if host == "" {
			host = addr
		}
		req := &http.Request{Method: http.MethodConnect, Host: host, URL: &url.URL{Path: path}}
		br := bufio.NewReader(raw)
		if err = req.Write(raw); err == nil {
			var res *http.Response
			res, err = http.ReadResponse(br, req)
			if err == nil && res.StatusCode != http.StatusOK {
				err = fmt.Errorf("HTTP 隧道连接失败 %s", res.Status)
			}
		}
		if err != nil {
			raw.Close()
			return nil, err
		}
		raw.SetDeadline(time.Time{})
		return &peekConn{raw, br}, nil
	}
	c := tls.Client(raw, conf)
	raw.SetDeadline(deadline)
	if err := c.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	raw.SetDeadline(time.Time{})
	return c, nil
}

// 正常按主备顺序，断路恢复时通过 dialGroups 逐步回切。
func dialTunnel(first *outCfg, h tunnelHello) (net.Conn, error) {
	if first != nil && first.Fallback == nil {
		return dialGroup(first, h, false)
	}
	c, _, err := dialPaths(first, h, false)
	return c, err
}

// 单组路径（包括链式出口的下一跳）不需要决定主备顺序。
func dialGroup(out *outCfg, h tunnelHello, backup bool) (net.Conn, error) {
	c, _, err := pathPlan{planGroup(out, backup, false)}.connect(h)
	return c, err
}

// 先应用协议约束和全局回切份额，再准备候选线路。
func dialPaths(first *outCfg, h tunnelHello, datagram bool) (net.Conn, bool, error) {
	return dialPathsContext(context.Background(), first, h, datagram)
}
func dialPathsContext(ctx context.Context, first *outCfg, h tunnelHello, datagram bool) (net.Conn, bool, error) {
	plan := make(pathPlan, 0, 2)
	for out := range dialGroups(first, datagram) {
		plan = append(plan, planGroup(out, out != first, datagram))
	}
	return plan.connectContext(ctx, h)
}

func (p pathPlan) connect(h tunnelHello) (net.Conn, bool, error) {
	return p.connectContext(context.Background(), h)
}
func (p pathPlan) connectContext(ctx context.Context, h tunnelHello) (net.Conn, bool, error) {
	for {
		a, c := p.firstTransport(ctx)
		if a == nil {
			return nil, false, errNoEgress
		}
		var stop func() bool
		if ctx.Done() != nil {
			stop = context.AfterFunc(ctx, func() { abortConn(c) })
		}
		if a.group.native {
			conn, err := requestDatagram(c, h)
			if stop != nil {
				stop()
			}
			if ctx.Err() != nil {
				if conn != nil {
					conn.Close()
				}
				a.discard()
				return nil, false, ctx.Err()
			}
			if err == nil {
				return a.established(conn, h.Rule, a.group.backup), false, nil
			}
			if errors.Is(err, errDatagramTarget) {
				a.finish(nil, true)
				return nil, false, err
			}
			a.failed(err)
			continue
		}
		conn, err := a.requestStreamContext(ctx, c, h)
		if stop != nil {
			stop()
		}
		if !errors.Is(err, errNoEgress) {
			return conn, true, err
		}
	}
}

func (a *transportCandidate) requestStream(c net.Conn, h tunnelHello) (net.Conn, error) {
	return a.requestStreamContext(context.Background(), c, h)
}
func (a *transportCandidate) requestStreamContext(ctx context.Context, c net.Conn, h tunnelHello) (net.Conn, error) {
	if s := a.reverse; s != nil && !revKeys.Load().accepts(a.group.out.GroupID, s.pin, s.key) {
		c.Close()
		return nil, errNoEgress
	}
	h.TS = time.Now().Unix()
	h.Nonce = ""
	if a.group.out.signPlaintext() {
		h.Nonce = freshNonce()
	}
	h.Sig = h.sign(a.group.out.Key)
	hello, _ := json.Marshal(h)
	c.SetDeadline(time.Now().Add(dialTimeout + 5*time.Second))
	_, err := c.Write(append(hello, '\n'))
	if err == nil {
		var reply string
		if reply, err = readTunnelReply(c, 512); err == nil {
			switch {
			case reply == "OK":
				c.SetDeadline(time.Time{})
				if a.reverse != nil {
					a.reverse.succeeded()
					reverseActive.Add(1)
					return &tunnelConn{Conn: c, counter: &reverseActive}, nil
				}
				return a.established(c, h.Rule, a.group.backup), nil
			case reply == "ERR" || strings.HasPrefix(reply, "ERR ") || strings.HasPrefix(reply, "DENY 目标不在规则内"):
				// 目标不可达或规则尚未同步均不应影响该节点上的其他规则。
				c.Close()
				if a.reverse == nil {
					a.finish(nil, true)
				} else {
					a.reverse.succeeded()
				}
				return nil, fmt.Errorf("目标 %s 不可用: %s", h.Target, strings.TrimPrefix(reply, "ERR "))
			default:
				err = errors.New(reply)
			}
		}
	}
	c.Close()
	if ctx.Err() != nil {
		if a.reverse == nil {
			a.discard()
		}
		return nil, ctx.Err()
	}
	a.failed(err)
	return nil, errNoEgress
}
