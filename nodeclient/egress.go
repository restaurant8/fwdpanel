package main

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

// egressRule 是出口上一条规则的许可：允许连接哪些目标，以及（链式出口时）要转交给哪个下一跳。
type egressRule struct {
	fromPeers            *peerPins
	originTLS            bool
	originName           string
	failover             bool
	maxFail, failTimeout int
	targets              map[string]bool
	next                 *outCfg
}

type egressCfg struct {
	requireTLS bool
	tlsClients map[string]bool
	key        string
	rules      map[uint]*egressRule
}

// egress 在隧道端口上接受入口（或上一跳链式出口）的连接，并替它们连接目标。
type egress struct {
	previous  *oldGeneration
	accepting sync.WaitGroup
	handling  atomic.Int64
	sessions  sync.Map
	retiring  atomic.Bool
	repair    chan struct{}
	faults    int
	wanted    *syncResp
	lostPort  map[string]int
	udp       net.Listener
	udpPort   int
	udpKey    string
	mu        sync.Mutex
	listeners map[string]*egressListener
	selected  atomic.Value // 只接受设备组选中的协议
	cfg       atomic.Pointer[egressCfg]
	rev       reverseDialer // 反向隧道：出口主动连到入口
}

var wsUpgrader = websocket.Upgrader{ReadBufferSize: 32 * 1024, WriteBufferSize: 32 * 1024}

func tunnelBindHost() string {
	if os.Getenv("LOCAL_DEMO") == "1" {
		return "127.0.0.1"
	}
	return ""
}

type egressListener struct {
	net.Listener
	requested int
	alpn      string
}

func (e *egress) reportPorts(req *syncReq) {
	e.mu.Lock()
	defer e.mu.Unlock()
	advertised := func(kind string, public int) int {
		if ln := e.listeners[kind]; ln != nil {
			return portOr(public, ln.Addr().(*net.TCPAddr).Port)
		}
		return 0
	}
	req.DirectPort = advertised("direct", ports.publicDirect)
	req.WSPort = advertised("ws", ports.publicWS)
	req.TLSPort = advertised("tls", ports.publicTLS)
	req.UDPPort = 0
	if e.udpPort > 0 {
		req.UDPPort = portOr(ports.publicUDP, e.udpPort)
	}
}

func (e *egress) apply(r *syncResp) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r.Rules = supportedRules(r.Rules)
	watchEgress(r.Rules)
	rules := map[uint]*egressRule{}
	clients := make(map[string]bool)
	seenGroups := make(map[uint]bool)
	for _, rule := range r.Rules {
		if rule.fromPeers != nil && !seenGroups[rule.TLSFromGroup] {
			for pin := range rule.fromPeers.allowed {
				clients[pin] = true
			}
			seenGroups[rule.TLSFromGroup] = true
		}
		m := map[string]bool{}
		for _, t := range rule.Targets {
			m[t] = true
		}
		rules[rule.ID] = &egressRule{fromPeers: rule.fromPeers, targets: m, next: rule.Next, originTLS: rule.OriginTLS, originName: rule.OriginName,
			failover: rule.LB == "failover" && len(m) > 1, maxFail: rule.MaxFail, failTimeout: rule.FailTimeout}
	}
	e.cfg.Store(&egressCfg{key: r.TunnelKey, rules: rules, tlsClients: clients, requireTLS: tlsProtocol(r.TunnelProto)})
	e.setReverse(r)

	e.wanted = r
	return e.listen(r)
}

func (e *egress) listen(r *syncResp) error {
	e.faults = 0
	proto := r.TunnelProto
	switch proto {
	case "tls_simple", "":
		proto = "tls"
	case "tls", "direct", "ws", "http":
	default:
		e.closeListeners()
		e.faults = 1
		return fmt.Errorf("不支持的出口协议 %q", proto)
	}
	kind := proto
	if kind == "http" {
		kind = "ws"
	}
	wanted := map[string]int{kind: ports.local(kind, r.TunnelPort)}
	if ports.multi {
		wanted = map[string]int{"direct": ports.direct, "ws": ports.ws, "tls": ports.tls}
		// 静态地址或指定了隧道端口的组需要稳定端口。节点上的单协议设置优先。
		if r.FixedTunnelPort && wanted[kind] == 0 {
			wanted[kind] = r.TunnelPort
		}
	}
	if e.listeners == nil {
		e.listeners = map[string]*egressListener{}
	}
	alpn := strings.Join(r.TunnelALPN, "\x00")
	for k, ln := range e.listeners {
		// 热更新时，先释放刚好占用新固定端口的动态监听。
		occupied := ln.requested == 0 && ln.Addr().(*net.TCPAddr).Port == wanted[kind]
		if n, ok := wanted[k]; !ok || n != ln.requested || occupied || k == "tls" && ln.alpn != alpn {
			ln.Close()
			delete(e.listeners, k)
		}
	}
	// 固定端口优先，避免系统随机选到另一个明确指定的端口。
	// 端口冲突只影响当前监听器。保留其他可用的监听，并在下次同步补齐。
	var bindErr error
	for _, dynamic := range []bool{false, true} {
		for _, k := range []string{"direct", "ws", "tls"} {
			p, ok := wanted[k]
			if !ok || e.listeners[k] != nil || (p == 0) != dynamic {
				continue
			}
			// 动态端口意外退出后先尝试原端口，避免其他节点继续访问失效的旧地址。
			bind := portOr(p, e.lostPort[k])
			ln, err := e.listenTransport(k, bind, r.TunnelALPN)
			if err != nil && p == 0 && bind != 0 {
				ln, err = e.listenTransport(k, 0, r.TunnelALPN)
			}
			if err != nil {
				e.faults++
				bindErr = errors.Join(bindErr, fmt.Errorf("启动 %s 端口 %d 失败: %w", k, p, err))
				continue
			}
			delete(e.lostPort, k)
			e.listeners[k] = &egressListener{ln, p, alpn}
			log.Printf("出口 %s 监听端口 %d", k, ln.Addr().(*net.TCPAddr).Port)
		}
	}
	e.selected.Store(proto)
	udpPort := 0
	if r.EnableUDP {
		if ports.udp > 0 {
			udpPort = ports.udp
		} else if ports.multi {
			udpPort = -1
		} else if active := e.listeners[kind]; active != nil {
			udpPort = active.Addr().(*net.TCPAddr).Port
		}
	}
	if udpPort < 0 && e.lostPort["udp"] != 0 && e.udp == nil {
		e.setUDPLocked(e.lostPort["udp"], r.TunnelKey)
	}
	e.setUDPLocked(udpPort, r.TunnelKey)
	if e.udp != nil {
		delete(e.lostPort, "udp")
	}
	if udpPort != 0 && e.udp == nil {
		e.faults++
		if ports.udp > 0 {
			bindErr = errors.Join(bindErr, fmt.Errorf("无法绑定指定的 UDP 端口 %d", ports.udp))
		}
	}
	if e.faults > 0 {
		notifyService(e.repair)
	}
	return bindErr
}

func (e *egress) listenTransport(kind string, port int, alpn []string) (net.Listener, error) {
	generation := e.previous
	raw, err := generation.tcp(socketKey{0, tunnelBindHost(), port, kind})
	if err != nil {
		return nil, err
	}
	tcp := raw.(*net.TCPListener)
	var ln net.Listener = &countedListener{tcp, &e.handling}
	if kind == "tls" {
		conf, configErr := nodeServerTLS(alpn, func(pin string) bool {
			cfg := e.cfg.Load()
			return cfg != nil && cfg.tlsClients[pin]
		})
		if configErr != nil {
			raw.Close()
			return nil, configErr
		}
		ln = tls.NewListener(ln, conf)
	}
	ln = &exportableListener{ln, tcp}
	e.accepting.Add(1)
	if kind == "ws" {
		handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch e.selected.Load() {
			case "http":
				if req.Method != http.MethodConnect || req.ContentLength != 0 || len(req.TransferEncoding) > 0 {
					http.Error(w, "CONNECT required", 405)
					return
				}
				raw, buf, err := http.NewResponseController(w).Hijack()
				if err != nil {
					return
				}
				raw.SetWriteDeadline(time.Now().Add(dialTimeout))
				if _, err = raw.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
					raw.Close()
					return
				}
				e.handle(&peekConn{raw, buf.Reader})
			case "ws":
				ws, err := wsUpgrader.Upgrade(w, req, nil)
				if err == nil {
					e.handle(&wsConn{ws: ws})
				}
			default:
				http.NotFound(w, req)
			}
		})
		go func() {
			defer e.lostBinding(kind, ln)
			defer e.accepting.Done()
			generation.wait()
			(&http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 15 * time.Second}).Serve(ln)
		}()
	} else {
		go func() {
			defer e.lostBinding(kind, ln)
			defer e.accepting.Done()
			generation.wait()
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				if e.selected.Load() != kind {
					c.Close()
					continue
				}
				go e.handle(c)
			}
		}()
	}
	return ln, nil
}

func (e *egress) lostBinding(kind string, ln net.Listener) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var port int
	if kind == "udp" {
		if e.udp != ln {
			return
		}
		port = e.udpPort
		e.udp, e.udpPort, e.udpKey = nil, 0, ""
	} else {
		if e.listeners[kind] == nil || e.listeners[kind].Listener != ln {
			return
		}
		port = ln.Addr().(*net.TCPAddr).Port
		delete(e.listeners, kind)
	}
	ln.Close()
	if e.lostPort == nil {
		e.lostPort = map[string]int{}
	}
	e.lostPort[kind] = port
	e.faults++
	notifyService(e.repair)
}

func (e *egress) closeListeners() {
	e.lostPort = nil
	e.selected.Store("")
	for k, ln := range e.listeners {
		ln.Close()
		delete(e.listeners, k)
	}
	e.setUDPLocked(0, "")
}
func (e *egress) stop() {
	e.setReverse(&syncResp{})
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closeListeners()
	e.cfg.Store(nil)
	e.wanted = nil
	e.faults = 0
}

// handle 处理一条新的隧道连接：要么是连接复用会话（上面跑很多条流），要么是单条转发。
func (e *egress) handle(c net.Conn) {
	c.SetDeadline(time.Now().Add(10 * time.Second))
	// 在读取握手行前记录 TLS 身份。预读的首包可能使连接被 peekConn 包装。
	var peer string
	if tc, ok := c.(*tls.Conn); ok {
		if err := tc.Handshake(); err != nil {
			c.Close()
			return
		}
		peer = spkiPin(tc.ConnectionState().PeerCertificates[0])
	}
	line, c, err := readTunnelHeader(c)
	if err != nil {
		c.Close()
		return
	}
	if !strings.HasPrefix(line, "MUX ") {
		e.serve(c, line, peer)
		return
	}
	cfg := e.cfg.Load()
	if cfg == nil || (cfg.requireTLS && peer == "") || (peer != "" && !cfg.tlsClients[peer]) || !verifyMux(line, cfg.key) {
		c.Write([]byte("DENY 签名错误（密钥不一致，或两台机器的时间相差过大）\n"))
		c.Close()
		return
	}
	if _, err := c.Write([]byte("OK\n")); err != nil {
		c.Close()
		return
	}
	c.SetDeadline(time.Time{})
	config := muxConfig()
	// 出口主动打开的唯一流是交接通知。旧入口不会读取它，不能让
	// yamux 的开流超时关闭承载正常业务的整条隧道。
	config.StreamOpenTimeout = 0
	sess, err := yamux.Server(&muxWriter{Conn: c}, config)
	if err != nil {
		c.Close()
		return
	}
	defer sess.Close()
	e.sessions.Store(sess, sync.OnceFunc(func() { go retireSession(sess) }))
	defer e.sessions.Delete(sess)
	if e.retiring.Load() {
		if retire, ok := e.sessions.Load(sess); ok {
			retire.(func())()
		}
	}
	for {
		st, err := sess.AcceptStream()
		if err != nil {
			return
		}
		go func() {
			st.SetDeadline(time.Now().Add(10 * time.Second))
			l, stream, err := readTunnelHeader(st)
			if err != nil {
				st.Close()
				return
			}
			e.serve(stream, l, peer)
		}()
	}
}

// serve 处理一次转发请求。line 是已经读到的握手行。
func (e *egress) serve(c net.Conn, line, peer string) {
	reject := func(msg string) {
		c.Write([]byte(msg + "\n"))
		c.Close()
	}
	var err error
	var hello tunnelHello
	cfg := e.cfg.Load()
	if json.Unmarshal([]byte(line), &hello) != nil || cfg == nil || !hello.verify(cfg.key) {
		reject("DENY 签名错误（密钥不一致，或两台机器的时间相差过大）")
		return
	}
	rule := cfg.rules[hello.Rule]
	if rule == nil || !rule.targets[hello.Target] {
		reject("DENY 目标不在规则内（可能尚未同步）")
		return
	}
	// 长寿命 MUX 会话每次开流均按最新的规则来源重新授权。
	if (cfg.requireTLS && peer == "") || (peer != "" && !rule.fromPeers.accepts(peer)) {
		reject("DENY 目标规则未授权此节点")
		return
	}
	isUDP := hello.Net == "udp"

	var up net.Conn
	switch {
	case rule.next != nil:
		// 链式出口的中间一跳：原样转交给下一跳，UDP 的分帧也保持不变
		up, err = dialTunnel(rule.next, hello)
	case isUDP:
		up, err = dialOut("udp", hello.Target, dialTimeout)
	default:
		if rule.failover && egressDown(hello.Target) {
			reject("ERR 目标暂时不可用")
			return
		}
		up, err = dialOut("tcp", hello.Target, dialTimeout)
		if err != nil && rule.failover {
			targetResult(hello.Target, err, rule.maxFail, rule.failTimeout)
		}
	}
	if err != nil {
		if errors.Is(err, errNoEgress) {
			reject("DENY 下一跳出口不可用")
		} else {
			reject("ERR " + err.Error())
		}
		return
	}
	if hello.PP > 0 && !isUDP && rule.next == nil {
		// 最后一跳负责把客户端的真实地址告诉目标
		if _, err := up.Write(ppHeader(hello.PP, hello.Src, hello.Dst)); err != nil {
			up.Close()
			reject("ERR " + err.Error())
			return
		}
	}
	if !isUDP && rule.next == nil {
		if rule.originTLS {
			up, err = originTLS(up, hello.Target, rule.originName)
		}
		if rule.failover {
			targetResult(hello.Target, err, rule.maxFail, rule.failTimeout)
		}
		if err != nil {
			reject("ERR " + err.Error())
			return
		}
	}
	if _, err := c.Write([]byte("OK\n")); err != nil {
		c.Close()
		up.Close()
		return
	}
	c.SetDeadline(time.Time{})
	if isUDP && rule.next == nil {
		relayUDP(c, up, hello.Rule, true)
		return
	}
	if isUDP {
		relayCounted(c, up, hello.Rule, nil, &udpConns) // 链式出口的中间一跳，转交的是 UDP 流量
		return
	}
	relay(c, up, hello.Rule, nil)
}
