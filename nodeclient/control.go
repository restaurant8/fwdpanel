package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/gorilla/websocket"
)

// 与面板之间的长连接，消息格式见面板端 hub.go。
type ctlMsg struct {
	Upgrade     *upgradeSpec    `json:"upgrade,omitempty"`
	Service     *serviceReport  `json:"service,omitempty"`
	Boot        string          `json:"boot,omitempty"`
	Force       bool            `json:"force,omitempty"`
	Auto        bool            `json:"auto,omitempty"`
	Global      []globalHint    `json:"global,omitempty"`
	GlobalTTL   int             `json:"global_ttl,omitempty"`
	Decisions   []routeDecision `json:"decisions,omitempty"`
	Routes      []routeMetric   `json:"routes,omitempty"`
	Truncated   bool            `json:"routes_truncated,omitempty"`
	T           string          `json:"t"`
	SID         string          `json:"sid,omitempty"`
	D           string          `json:"d,omitempty"`
	Cols        int             `json:"cols,omitempty"`
	Rows        int             `json:"rows,omitempty"`
	Rule        int             `json:"rule,omitempty"`
	Token       string          `json:"token,omitempty"`
	ServiceName string          `json:"service_name,omitempty"`
}

type termSession struct {
	pty     *os.File
	cmd     *exec.Cmd
	ws      *websocket.Conn
	input   chan []byte
	done    chan struct{}
	closing bool
}

type control struct {
	service         *serviceState
	url, token, uid string
	enableTerm      bool
	enableUninstall bool
	in              *ingress
	nudge           chan struct{} // 面板要求立即同步

	wmu              sync.Mutex
	parked           chan struct{}
	backupGuard      *backupCheck
	dialCancel       context.CancelFunc
	ws               *websocket.Conn
	tmu              sync.Mutex
	terms            map[string]*termSession
	maintenance      sync.Mutex
	uninstallRequest string
	uninstallPending bool // 由 wmu 保护，限制异步调度和失败回执的并发数
}

func (c *control) connected() bool { c.wmu.Lock(); defer c.wmu.Unlock(); return c.ws != nil }

func (c *control) send(m ctlMsg) { c.writeTo(nil, m) }

// 有副作用的操作只允许在接收任务的原连接上回执。重连后不能补发旧任务。
func (c *control) writeTo(ws *websocket.Conn, m ctlMsg) bool {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.writeLocked(ws, m, time.Now().Add(10*time.Second))
}

func (c *control) writeLocked(ws *websocket.Conn, m ctlMsg, deadline time.Time) bool {
	if c.ws == nil || ws != nil && c.ws != ws || !time.Now().Before(deadline) {
		return false
	}
	c.ws.SetWriteDeadline(deadline)
	if err := c.ws.WriteJSON(m); err != nil {
		c.ws.Close()
		return false
	}
	return true
}

// 在协议转换前按 HTTP(S) 面板地址选择代理，与同步、升级下载和卸载回执一致。
// Gorilla 内置代理不支持 HTTPS 代理，使用相同的字节流拨号器再握手 WS/WSS。
func dialPanelWebSocket(ctx context.Context, endpoint string, hdr http.Header, proxy proxyFunc, cfg *tls.Config) (*websocket.Conn, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("面板控制连接地址无效")
	}
	route := panelRoute{tlsConfig: cfg}
	if proxy != nil {
		if route.proxy, err = proxy(req); err != nil {
			return nil, err
		}
	}
	d := websocket.Dialer{NetDialContext: route.dialContext, TLSClientConfig: cfg, HandshakeTimeout: 15 * time.Second}
	ws, resp, err := d.DialContext(ctx, "ws"+strings.TrimPrefix(endpoint, "http"), hdr)
	if err == nil {
		return ws, nil
	}
	if resp != nil {
		resp.Body.Close()
		return nil, fmt.Errorf("面板拒绝控制连接（HTTP %d）", resp.StatusCode)
	}
	var detail panelProxyError
	var cert *tls.CertificateVerificationError
	switch {
	case errors.As(err, &detail):
		return nil, detail
	case errors.As(err, &cert):
		return nil, errors.New("面板 TLS 证书校验失败")
	case errors.Is(err, context.DeadlineExceeded):
		return nil, context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		return nil, context.Canceled
	}
	return nil, errors.New("WebSocket 连接或握手失败")
}

func (c *control) panelURL() string {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.url
}

// 一次只能有一个控制循环。切换时唤醒旧地址的拨号或等待，
// 也让已建立的旧连接退出读循环，沿用原有会话清理逻辑。
func (c *control) switchPanel(base string) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.url = base
	if c.dialCancel != nil {
		c.dialCancel()
	}
	if c.ws != nil {
		c.ws.Close()
		c.ws = nil
	}
}
func (c *control) controlAttempt() (context.Context, string) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.dialCancel != nil {
		c.dialCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.dialCancel = cancel
	return ctx, c.url + "/api/v1/node/ws"
}
func (c *control) setBackupGuard(b *backupState, client *http.Client) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.backupGuard = nil
	if b.enabled() {
		c.backupGuard = &backupCheck{client: client, key: b.Key, primary: b.primary}
	}
}

func (c *control) verifyReconnect(ctx context.Context, endpoint string) bool {
	c.wmu.Lock()
	guard := c.backupGuard
	c.wmu.Unlock()
	if guard == nil {
		return true
	}
	host := strings.TrimSuffix(endpoint, "/api/v1/node/ws")
	return provePanel(ctx, guard.client, host, guard.key, host == guard.primary) == nil
}
func waitControlRetry(ctx context.Context, retry *retryBackoff) {
	select {
	case <-ctx.Done():
		*retry = 0
	case <-time.After(retry.next()):
	}
}

// 控制连接中断时保留转发，独立退避并在恢复后触发同步。
func (c *control) run() {
	var retry retryBackoff
	for {
		c.wmu.Lock()
		park := c.parked
		c.wmu.Unlock()
		if park != nil {
			<-park
			continue
		}
		ctx, endpoint := c.controlAttempt()
		if !c.verifyReconnect(ctx, endpoint) {
			waitControlRetry(ctx, &retry)
			continue
		}
		hdr := http.Header{"Authorization": {"Bearer " + c.token}, "X-Node-UID": {c.uid}}
		if c.canUninstall() {
			if service, err := managedNodeService(); err == nil {
				hdr.Set("X-Node-Service", service)
			}
		}
		cfg, _, err := echTLS(ctx, env.ech)
		if err != nil {
			log.Printf("面板控制连接: %v", err)
			waitControlRetry(ctx, &retry)
			continue
		}
		ws, err := dialPanelWebSocket(ctx, endpoint, hdr, env.proxy, cfg)
		if err != nil {
			if retry == 0 {
				log.Printf("面板控制连接失败，将自动重试: %v", err)
			}
			waitControlRetry(ctx, &retry)
			continue
		}
		connectedAt := time.Now()
		ws.SetReadLimit(1 << 20)
		c.wmu.Lock()
		if ctx.Err() != nil || c.parked != nil {
			c.wmu.Unlock()
			ws.Close()
			retry = 0
			continue
		}
		c.ws = ws
		c.wmu.Unlock()

		select {
		case <-c.service.updates: // 建连前的更新已包含在首份快照里
		default:
		}
		c.sendService(ws)
		c.handle(ctlMsg{T: "sync"})
		stop := make(chan struct{})
		go func() {
			t := time.NewTicker(10 * time.Second)
			metrics := time.NewTicker(5 * time.Second)
			defer t.Stop()
			defer metrics.Stop()
			for {
				select {
				case <-t.C:
					c.send(ctlMsg{T: "ping"})
				case <-c.service.updates:
					c.sendService(ws)
				case <-metrics.C:
					c.sendService(ws)
					if routes, truncated := reportRoutes(); len(routes) > 0 {
						c.send(ctlMsg{T: "routes", Routes: routes, Truncated: truncated, Decisions: decisionSnapshot()})
					}
				case <-stop:
					return
				}
			}
		}()
		for {
			ws.SetReadDeadline(time.Now().Add(35 * time.Second))
			var m ctlMsg
			if ws.ReadJSON(&m) != nil {
				break
			}
			c.handle(m)
		}
		close(stop)
		c.service.upgradeSync(false)
		// 立即使已经断开的连接不可写，取消仍在等待本轮同步的重启任务。
		ws.Close()
		expireGlobal()
		c.wmu.Lock()
		c.ws = nil
		if c.backupGuard != nil {
			notifyService(c.nudge)
		}
		c.wmu.Unlock()
		c.closeAllTerms()
		if time.Since(connectedAt) >= 20*time.Second {
			retry = 0
		}
		waitControlRetry(ctx, &retry)
	}
}

func (c *control) handle(m ctlMsg) {
	switch m.T {
	case "service_cmd":
		c.queueService(m)
	case "global":
		setGlobal(m.Global, m.GlobalTTL)
	case "sync":
		select {
		case c.nudge <- struct{}{}:
		default:
		}
	case "looking_glass":
		go func() {
			result, err := lookingGlassPing(m.D)
			response := map[string]string{"result": result}
			if err != nil {
				response["error"] = err.Error()
			}
			b, _ := json.Marshal(response)
			c.send(ctlMsg{T: "diag_result", SID: m.SID, D: string(b)})
		}()
	case "diag":
		// 诊断会真的去连目标，可能要几秒，不能堵住消息循环
		go func() {
			res, _ := json.Marshal(c.in.diagnose(uint(m.Rule)))
			c.send(ctlMsg{T: "diag_result", SID: m.SID, D: string(res)})
		}()
	case "upgrade":
		// 旧消息不携带目标版本、架构、摘要或任务身份，永远不能触发程序替换。
		log.Print("拒绝旧版升级请求，请使用滚动升级")
	case "rollout":
		c.queueUpgrade(m)
	case "uninstall":
		c.wmu.Lock()
		ws, base := c.ws, c.url
		if ws == nil || c.uninstallPending || !validUninstallToken(m.Token) || !trustedIdentitySource(base) {
			c.wmu.Unlock()
			return
		}
		c.uninstallPending = true
		c.wmu.Unlock()
		go func() {
			defer func() {
				c.wmu.Lock()
				c.uninstallPending = false
				c.wmu.Unlock()
			}()
			c.uninstall(m, ws, base)
		}()
	case "open":
		c.openTerm(m)
	case "in":
		if s := c.term(m.SID); s != nil {
			if data, err := base64.StdEncoding.DecodeString(m.D); err == nil {
				// 终端程序暂停读入时仍能处理撤销、关闭及控制通道心跳。
				select {
				case s.input <- data:
				default:
					c.endTerm(m.SID, s, "终端输入拥堵，已关闭")
				}
			}
		}
	case "resize":
		c.tmu.Lock()
		if s := c.terms[m.SID]; s != nil && !s.closing && validSize(m) {
			pty.Setsize(s.pty, &pty.Winsize{Cols: uint16(m.Cols), Rows: uint16(m.Rows)})
		}
		c.tmu.Unlock()
	case "close":
		c.closeTerm(m.SID)
	}
}

func (c *control) term(sid string) *termSession {
	c.tmu.Lock()
	defer c.tmu.Unlock()
	s := c.terms[sid]
	if s != nil && s.closing {
		return nil
	}
	return s
}

func validSize(m ctlMsg) bool {
	return m.Cols > 0 && m.Rows > 0 && m.Cols <= 65535 && m.Rows <= 65535
}

func (c *control) openTerm(m ctlMsg) {
	if !c.enableTerm || blockSystemCommands() || !trustedIdentitySource(c.panelURL()) {
		c.send(ctlMsg{T: "exit", SID: m.SID, D: "该节点没有开启在线终端"})
		return
	}
	if !c.maintenance.TryLock() {
		c.send(ctlMsg{T: "exit", SID: m.SID, D: "节点正在维护"})
		return
	}
	defer c.maintenance.Unlock()
	c.wmu.Lock()
	ws := c.ws
	c.wmu.Unlock()
	if ws == nil || m.SID == "" || len(m.SID) > 64 || strings.TrimSpace(m.SID) != m.SID {
		return
	}
	c.tmu.Lock()
	duplicate, full := c.terms[m.SID] != nil, len(c.terms) >= 32
	c.tmu.Unlock()
	if duplicate {
		return
	}
	if full || c.uninstallInProgress() {
		c.writeTo(ws, ctlMsg{T: "exit", SID: m.SID, D: "节点暂时无法建立终端"})
		return
	}
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	cmd := exec.Command(shell)
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	size := &pty.Winsize{Cols: 80, Rows: 24}
	if validSize(m) {
		size = &pty.Winsize{Cols: uint16(m.Cols), Rows: uint16(m.Rows)}
	}
	f, err := pty.StartWithSize(cmd, size)
	if err != nil {
		c.send(ctlMsg{T: "exit", SID: m.SID, D: "启动 shell 失败，请检查节点本机设置"})
		return
	}
	s := &termSession{pty: f, cmd: cmd, ws: ws, input: make(chan []byte, 8), done: make(chan struct{})}
	c.tmu.Lock()
	if c.terms == nil {
		c.terms = make(map[string]*termSession)
	}
	c.terms[m.SID] = s
	c.tmu.Unlock()
	log.Print("已启动在线终端")
	go func() {
		for {
			select {
			case <-s.done:
				return
			case data := <-s.input:
				if _, err := f.Write(data); err != nil {
					c.endTerm(m.SID, s, "终端写入失败")
					return
				}
			}
		}
	}()
	go func() {
		buf := make([]byte, 8192)
		for {
			n, err := f.Read(buf)
			if n > 0 && (c.term(m.SID) != s || !c.writeTo(ws, ctlMsg{T: "out", SID: m.SID, D: base64.StdEncoding.EncodeToString(buf[:n])})) {
				break
			}
			if err != nil {
				break
			}
		}
		c.endTerm(m.SID, s, "shell 已退出")
	}()
}

// 按会话对象回收，旧读写循环结束时不能关掉后来复用同一编号的新终端。
func (c *control) endTerm(sid string, s *termSession, reason string) {
	c.tmu.Lock()
	if s == nil || s != c.terms[sid] || s.closing {
		c.tmu.Unlock()
		return
	}
	s.closing = true
	c.tmu.Unlock()
	close(s.done)
	// pty.StartWithSize 为 shell 建立独立会话和进程组。先停止进程再关闭
	// 主端，使阻塞在终端读写上的协程可以退出，最后只由此处执行一次 Wait。
	if s.cmd.Process.Pid > 1 {
		syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
	}
	s.cmd.Process.Kill()
	s.pty.Close()
	s.cmd.Wait()
	log.Print("已关闭在线终端")
	if reason != "" {
		c.writeTo(s.ws, ctlMsg{T: "exit", SID: sid, D: reason})
	}
	c.tmu.Lock()
	if c.terms[sid] == s {
		delete(c.terms, sid)
	}
	c.tmu.Unlock()
}

func (c *control) closeTerm(sid string) { c.endTerm(sid, c.term(sid), "") }

func (c *control) closeAllTerms() {
	c.tmu.Lock()
	list := make(map[string]*termSession, len(c.terms))
	for id, s := range c.terms {
		list[id] = s
	}
	c.tmu.Unlock()
	for id, s := range list {
		c.endTerm(id, s, "")
	}
}

// buildArch 在构建时由 -ldflags 写入（如 linux_amd64v3），用来找到面板上对应的安装包。
var buildArch = runtime.GOOS + "_" + runtime.GOARCH
