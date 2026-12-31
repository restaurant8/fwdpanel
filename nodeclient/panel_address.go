package main

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type panelMove struct {
	URL       string `json:"url"`
	Challenge string `json:"challenge"`
	Proof     string `json:"proof"`
}

// 只有主同步循环持有迁移状态。手工指定的地址不受远程迁移影响。
// 已迁移的地址与初次安装参数绑定，重启时不请求可能已经让出的原域名。
type panelAddress struct {
	backup               *backupState
	base, origin, status string
	path                 string
	aead                 cipher.AEAD
	target               string
	retry                time.Time
}

const syncPath = "/api/v1/node/sync"

// 上报只含协议、主机、端口。自动迁移的目的地必须是标准 HTTPS 源。
func panelOrigin(raw string, target bool) string {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") ||
		u.Scheme != "https" && (target || u.Scheme != "http") {
		return ""
	}
	if target && (len(raw) > 320 || strings.ContainsAny(raw, "@#?%\\,\r\n\t ") || u.Path != "" && u.Path != "/") {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if strings.HasPrefix(u.Host, "[") != strings.Contains(host, ":") {
		return ""
	}
	if ip := net.ParseIP(host); ip == nil {
		if len(host) > 253 || strings.HasPrefix(u.Host, "[") {
			return ""
		}
		// 不同客户端可能把非标准数字主机名解释成不同的 IPv4。
		last := host[strings.LastIndexByte(host, '.')+1:]
		if strings.Trim(last, "0123456789") == "" || strings.HasPrefix(last, "0x") && strings.Trim(last[2:], "0123456789abcdef") == "" {
			return ""
		}
		for _, label := range strings.Split(host, ".") {
			if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return ""
			}
			for _, ch := range label {
				if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
					return ""
				}
			}
		}
	}
	port := u.Port()
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 || port[0] == '0' {
			return ""
		}
		if u.Scheme == "https" && port == "443" || u.Scheme == "http" && port == "80" {
			port = ""
		}
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return u.Scheme + "://" + host
}

func panelOverride() (string, error) {
	raw, ok := os.LookupEnv("NODE_PANEL_URL")
	if !ok {
		return "", nil
	}
	if origin := panelOrigin(raw, true); origin != "" {
		return origin, nil
	}
	return "", errors.New("NODE_PANEL_URL 应为完整 HTTPS 地址，可带端口，不含账号、路径或参数")
}

func loadPanelAddress(base, idFile, token, uid string, manual, ech bool) (*panelAddress, error) {
	base = strings.TrimRight(base, "/")
	a := &panelAddress{base: base, origin: panelOrigin(base, false)}
	if manual || idFile == "" || idFile == os.DevNull {
		a.status = "manual"
		return a, nil
	}
	a.path = idFile + ".panel"
	var err error
	a.aead, err = nodeFileCipher("fwdpanel/node-address/v1", token, base, uid)
	if err != nil {
		return nil, err
	}
	data, err := readPrivateNodeFile(a.path, 1024)
	if !errors.Is(err, os.ErrNotExist) {
		invalid := errors.New("节点通信地址文件无效或对接参数已变更，拒绝自动退回旧地址。请核实配置或显式设置 NODE_PANEL_URL")
		if err != nil {
			return nil, invalid
		}
		plain, err := a.aead.Open(nil, nil, data, nil)
		if err != nil || len(plain) == 0 || panelOrigin(string(plain), true) != string(plain) {
			return nil, invalid
		}
		a.base, a.origin, a.status = string(plain), string(plain), "moved"
	}
	if ech || !trustedIdentitySource(a.base) || a.origin == "" {
		a.status = "manual"
	}
	a.initBackups(token, uid, true)
	return a, nil
}

func moveFieldOK(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// 新地址最初只收到一次性 challenge。面板凭据和期望值绝不随探测发送。
// 独立试同步不重放计费增量，在本地原子提交前仍上报旧地址。
func verifyPanelMove(client *http.Client, move *panelMove, req *syncReq, token, role string) *syncResp {
	if move.URL == "" || panelOrigin(move.URL, true) != move.URL || !moveFieldOK(move.Challenge) || !moveFieldOK(move.Proof) {
		return nil
	}
	test := *client
	test.Timeout = 4 * time.Second
	test.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	body, _ := json.Marshal(map[string]string{"challenge": move.Challenge})
	res, err := test.Post(move.URL+"/api/v1/node/check-origin", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 1025))
	res.Body.Close()
	var proof struct {
		Proof string `json:"proof"`
	}
	if err != nil || len(data) > 1024 || res.StatusCode != http.StatusOK || res.TLS == nil || len(res.TLS.VerifiedChains) == 0 ||
		json.Unmarshal(data, &proof) != nil || !hmac.Equal([]byte(proof.Proof), []byte(move.Proof)) {
		return nil
	}
	trial := *req
	trial.Traffic, trial.TrafficID = nil, ""
	trial.PanelMoveStatus = "pending"
	cfg, err := doSync(&test, move.URL+syncPath, token, &trial)
	if err != nil || cfg.Type != role || !verifyPanelControl(&test, move.URL, token, req.UID) {
		return nil
	}
	cfg.PanelMove = nil
	return cfg
}

// 使用临时探测身份，避免反向代理不支持 WebSocket 时迁走节点。
// 探测不发送普通控制连接的 UID，丢失探测头也不会踢掉原连接。
func verifyPanelControl(client *http.Client, base, token, uid string) bool {
	return verifyControlContext(context.Background(), client, base, token, uid, "")
}
func verifyControlContext(parent context.Context, client *http.Client, base, token, uid, mode string) bool {
	if uid == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	defer cancel()
	var cfg *tls.Config
	// 显式信任私有 CA 的 HTTP 客户端沿用相同的根证书，始终验证目标域名。
	if tr, ok := client.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
		cfg = &tls.Config{RootCAs: tr.TLSClientConfig.RootCAs}
	}
	hdr := make(http.Header)
	hdr.Set("Authorization", "Bearer "+token)
	hdr.Set("X-Node-Check-UID", uid)
	if mode != "" {
		hdr.Set("X-Node-Check-Mode", mode)
	}
	ws, err := dialPanelWebSocket(ctx, base+"/api/v1/node/ws", hdr, env.proxy, cfg)
	if err != nil {
		return false
	}
	defer ws.Close()
	stop := context.AfterFunc(ctx, func() { ws.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	ws.SetReadLimit(1024)
	if ws.SetReadDeadline(deadline) != nil || ws.SetWriteDeadline(deadline) != nil {
		return false
	}
	var ready struct {
		T string `json:"t"`
	}
	return ws.ReadJSON(&ready) == nil && ready.T == "origin_ready" && ctx.Err() == nil
}

func (a *panelAddress) migrate(c *control, client *http.Client, req *syncReq, resp *syncResp) *syncResp {
	move := resp.PanelMove
	resp.PanelMove = nil
	if a.status == "manual" {
		return nil
	}
	if move == nil || move.URL == a.home() {
		if a.status == "failed" || a.status == "pending" {
			a.status = ""
		}
		a.target = ""
		return nil
	}
	if move.URL == a.target && time.Now().Before(a.retry) {
		return nil
	}
	a.status = "pending"
	if !c.maintenance.TryLock() {
		return nil
	}
	defer c.maintenance.Unlock()
	if c.uninstallInProgress() {
		return nil
	}
	c.tmu.Lock()
	busy := len(c.terms) > 0
	c.tmu.Unlock()
	if busy {
		return nil
	}
	cfg := verifyPanelMove(client, move, req, c.token, resp.Type)
	if cfg == nil || writeRecovery(a.path, a.aead.Seal(nil, nil, []byte(move.URL), nil)) != nil {
		a.target, a.retry, a.status = move.URL, time.Now().Add(30*time.Second), "failed"
		log.Print("节点通信地址验证或保存失败，保留原连接并稍后重试")
		return nil
	}
	a.base, a.origin, a.target, a.status = move.URL, move.URL, "", "moved"
	a.initBackups(c.token, c.uid, false)
	a.backup.update(cfg.PanelBackups, cfg.Type)
	c.setBackupGuard(a.backup, client)
	c.switchPanel(move.URL)
	client.CloseIdleConnections()
	log.Print("已验证并保存新的节点通信地址，正在切换控制连接")
	return cfg
}
