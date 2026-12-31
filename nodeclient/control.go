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
	pty *os.File
	cmd *exec.Cmd
}

type control struct {
	service         *serviceState
	url, token, uid string
	enableTerm      bool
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
		if service, err := managedNodeService(); err == nil {
			hdr.Set("X-Node-Service", service)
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
		go c.uninstall(m)
	case "open":
		c.openTerm(m)
	case "in":
		if s := c.term(m.SID); s != nil {
			if data, err := base64.StdEncoding.DecodeString(m.D); err == nil {
				s.pty.Write(data)
			}
		}
	case "resize":
		if s := c.term(m.SID); s != nil && m.Cols > 0 && m.Rows > 0 {
			pty.Setsize(s.pty, &pty.Winsize{Cols: uint16(m.Cols), Rows: uint16(m.Rows)})
		}
	case "close":
		c.closeTerm(m.SID)
	}
}

func (c *control) term(sid string) *termSession {
	c.tmu.Lock()
	defer c.tmu.Unlock()
	return c.terms[sid]
}

func (c *control) openTerm(m ctlMsg) {
	if !c.enableTerm || blockSystemCommands() {
		c.send(ctlMsg{T: "exit", SID: m.SID, D: "该节点没有开启在线终端"})
		return
	}
	if !c.maintenance.TryLock() {
		c.send(ctlMsg{T: "exit", SID: m.SID, D: "节点正在维护"})
		return
	}
	defer c.maintenance.Unlock()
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
	if m.Cols > 0 && m.Rows > 0 {
		size = &pty.Winsize{Cols: uint16(m.Cols), Rows: uint16(m.Rows)}
	}
	f, err := pty.StartWithSize(cmd, size)
	if err != nil {
		c.send(ctlMsg{T: "exit", SID: m.SID, D: "启动 shell 失败: " + err.Error()})
		return
	}
	log.Printf("在线终端 %s 已打开", m.SID)
	s := &termSession{pty: f, cmd: cmd}
	c.tmu.Lock()
	c.terms[m.SID] = s
	c.tmu.Unlock()
	go func() {
		buf := make([]byte, 8192)
		for {
			n, err := f.Read(buf)
			if n > 0 {
				c.send(ctlMsg{T: "out", SID: m.SID, D: base64.StdEncoding.EncodeToString(buf[:n])})
			}
			if err != nil {
				break
			}
		}
		c.closeTerm(m.SID)
		c.send(ctlMsg{T: "exit", SID: m.SID, D: "shell 已退出"})
	}()
}

func (c *control) closeTerm(sid string) {
	c.tmu.Lock()
	s := c.terms[sid]
	delete(c.terms, sid)
	c.tmu.Unlock()
	if s != nil {
		s.pty.Close()
		s.cmd.Process.Kill()
		s.cmd.Wait()
		log.Printf("在线终端 %s 已关闭", sid)
	}
}

func (c *control) closeAllTerms() {
	c.tmu.Lock()
	ids := make([]string, 0, len(c.terms))
	for id := range c.terms {
		ids = append(ids, id)
	}
	c.tmu.Unlock()
	for _, id := range ids {
		c.closeTerm(id)
	}
}

// buildArch 在构建时由 -ldflags 写入（如 linux_amd64v3），用来找到面板上对应的安装包。
var buildArch = runtime.GOOS + "_" + runtime.GOARCH
