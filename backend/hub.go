package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"
)

// 节点除了定时同步，还会保持一条到面板的 WebSocket 长连接，用来：
//   - 规则变化时让节点立即同步（不用等 10 秒）
//   - 承载管理员的在线终端
//
// 长连接上的消息都是 JSON：
//
//	面板 -> 节点  {t:"sync"} {t:"pong"}
//	              {t:"open",sid,cols,rows} {t:"in",sid,d:base64} {t:"resize",sid,cols,rows} {t:"close",sid}
//	节点 -> 面板  {t:"ping"} {t:"out",sid,d:base64} {t:"exit",sid,d:原因}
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
	Token       string          `json:"token,omitempty"`
	ServiceName string          `json:"service_name,omitempty"`
	Rule        uint            `json:"rule,omitempty"`
}

type wsPeer struct {
	userID  uint
	session string
	ws      *websocket.Conn
	mu      sync.Mutex
}

func (p *wsPeer) send(m ctlMsg) error {
	_, err := p.sendWhen(m, nil)
	return err
}

func (p *wsPeer) sendWhen(m ctlMsg, allowed func() bool) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if allowed != nil && !allowed() {
		return false, nil
	}
	if !panelCluster.ready() {
		return true, http.ErrServerClosed
	}
	p.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return true, p.ws.WriteJSON(m)
}

type nodeConn struct {
	service serviceSession
	wsPeer
	nodeID         uint
	groupID        uint
	serviceName    string
	credentialHash string
	panelHost      string
	tmu            sync.Mutex
	terms          map[string]*wsPeer // 终端会话 ID -> 管理员浏览器
}

func (nc *nodeConn) term(sid string) *wsPeer {
	nc.tmu.Lock()
	defer nc.tmu.Unlock()
	return nc.terms[sid]
}

func (nc *nodeConn) dropTerm(sid string) {
	nc.tmu.Lock()
	delete(nc.terms, sid)
	nc.tmu.Unlock()
}

var (
	hubMu sync.Mutex
	hub   = map[uint]*nodeConn{}

	liveMu sync.Mutex
	live   = map[uint]nodeLive{}

	upgrader = websocket.Upgrader{ReadBufferSize: 4096, WriteBufferSize: 4096}
)

// nodeLive 是节点最近一次同步带上来的、不需要落库的信息。
type nodeLive struct {
	Backup                    *backupReport
	PanelURL, PanelMoveStatus string
	lastSync                  time.Time
	Routes                    *routeLive
	Status                    json.RawMessage
	Terminal                  bool
}

// 超时很久的状态从内存释放，断线重连时随首次同步重建。
func pruneStaleLive(now time.Time) {
	liveMu.Lock()
	defer liveMu.Unlock()
	for id, l := range live {
		if now.Sub(l.lastSync) > 10*time.Minute {
			delete(live, id)
		}
	}
}

func setLive(id uint, l nodeLive) {
	l.lastSync = time.Now()
	liveMu.Lock()
	previous := live[id]
	live[id] = l
	liveMu.Unlock()
	if previous.Terminal && !l.Terminal {
		if nc := getNodeConnection(id); nc != nil {
			nc.closeTerminals(0, "")
		}
	}
}

func getLive(id uint) nodeLive {
	liveMu.Lock()
	defer liveMu.Unlock()
	return live[id]
}

func getNodeConnection(id uint) *nodeConn {
	hubMu.Lock()
	defer hubMu.Unlock()
	return hub[id]
}

func nodeConnected(id uint) bool { return getNodeConnection(id) != nil }

// nudgeAll 让所有在线节点立即同步一次。规则、用户、设备组有改动时调用。
func nudgeAll() {
	hubMu.Lock()
	conns := make([]*nodeConn, 0, len(hub))
	for _, nc := range hub {
		conns = append(conns, nc)
	}
	hubMu.Unlock()
	for _, nc := range conns {
		go nc.send(ctlMsg{T: "sync"})
	}
}

// kickGroup 断开某个设备组所有节点的长连接（对接密钥重置后使用）。
func kickGroup(groupID uint) {
	hubMu.Lock()
	defer hubMu.Unlock()
	for _, nc := range hub {
		if nc.groupID == groupID {
			nc.ws.Close()
		}
	}
}

func handleNodeWS(c *gin.Context) {
	var g DeviceGroup
	if !authenticateNode(c, &g) {
		return
	}
	uid, probe := c.GetHeader("X-Node-UID"), c.GetHeader("X-Node-Check-UID")
	if probe != "" {
		if uid != "" {
			fail(c, 400, "控制连接参数冲突")
			return
		}
		uid = probe
	}
	var node Node
	if uid == "" {
		fail(c, 404, "节点尚未同步过")
		return
	}
	err := db.WithContext(c.Request.Context()).First(&node, "group_id = ? AND uid = ?", g.ID, uid).Error
	if errors.Is(err, gorm.ErrRecordNotFound) && probe != "" && backupWSTarget(c.GetHeader("X-Node-Check-Mode"), c.Request.Host) {
		err = checkRegistration(db.WithContext(c.Request.Context()), &g, uid)
	}
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && node.ID != 0 && node.UID != uid) {
		fail(c, 404, "节点尚未同步过")
		return
	}
	if nodeDBFail(c, err) {
		return
	}
	if probe != "" {
		// Test WebSocket forwarding without registering a second live session.
		// The probe omits the normal UID, so stripped headers also fail closed.
		if !moveTarget(currentAddress(), node.ID, c.Request.Host) && !backupWSTarget(c.GetHeader("X-Node-Check-Mode"), c.Request.Host) {
			c.Status(403)
			return
		}
		if ws, err := upgrader.Upgrade(c.Writer, c.Request, nil); err == nil {
			defer ws.Close()
			ws.SetWriteDeadline(time.Now().Add(3 * time.Second))
			_ = ws.WriteJSON(ctlMsg{T: "origin_ready"})
		}
		return
	}
	ws, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	ws.SetReadLimit(1 << 20)
	nc := &nodeConn{wsPeer: wsPeer{ws: ws}, nodeID: node.ID, groupID: g.ID, credentialHash: uninstallTokenHash(g.Token), panelHost: c.Request.Host, terms: map[string]*wsPeer{}}
	if service := c.GetHeader("X-Node-Service"); serviceNameRE.MatchString(service) {
		nc.serviceName = service
	}

	hubMu.Lock()
	if old := hub[node.ID]; old != nil {
		old.ws.Close()
	}
	hub[node.ID] = nc
	hubMu.Unlock()
	defer func() {
		hubMu.Lock()
		if hub[node.ID] == nc {
			delete(hub, node.ID)
		}
		hubMu.Unlock()
		nc.closeTerminals(0, "")
	}()
	// 若在鉴权和挂入 hub 之间发生密钥重置或节点删除，不能留下一个漏掉 kickGroup 的旧控制连接。
	var current DeviceGroup
	if db.WithContext(c.Request.Context()).Select("device_groups.id", "device_groups.token").
		Joins("JOIN nodes ON nodes.group_id = device_groups.id").
		Where("nodes.id = ? AND device_groups.id = ? AND nodes.uid = ?", node.ID, g.ID, uid).Take(&current).Error != nil || current.Token != g.Token {
		return
	}

	for {
		ws.SetReadDeadline(time.Now().Add(70 * time.Second))
		var m ctlMsg
		if ws.ReadJSON(&m) != nil {
			return
		}
		switch m.T {
		case "rollout_ack":
			if getNodeConnection(node.ID) == nc {
				if err := receiveRolloutAck(db, nc, m, time.Now().Unix()); err != nil {
					log.Printf("节点 #%d 升级回执保存失败", node.ID)
				}
			}
		case "service", "service_ack":
			if getNodeConnection(node.ID) == nc {
				if err := receiveService(db, nc, m, time.Now().Unix()); err != nil {
					log.Printf("保存节点 #%d 运维回报失败", node.ID)
				}
			}
		case "routes":
			if getNodeConnection(node.ID) == nc {
				if l := updateRouteLive(node.ID, m.Routes, m.Truncated); l != nil && len(l.globalRules) > 0 {
					now := time.Now()
					decisions.accept(node.ID, l, m.Decisions, now)
					hints, ttl := scheduleSnapshot.Load().hints(node.ID, l, now)
					if nc.send(ctlMsg{T: "global", Global: hints, GlobalTTL: ttl}) != nil {
						return
					}
				}
			}
		case "ping":
			// 规则每 20 秒同步，期间的已鉴权心跳也计为在线。同步刚刷新过时避免额外写盘。
			now := time.Now()
			if err := db.Model(&Node{}).Where("id = ? AND group_id = ? AND last_seen < ?", node.ID, g.ID, now.Add(-8*time.Second)).UpdateColumn("last_seen", now).Error; err != nil {
				return // 不在面板写库失效后继续确认心跳，节点应尽快重连。
			}
			if err := nc.send(ctlMsg{T: "pong"}); err != nil {
				return
			}
		case "out":
			if b := nc.term(m.SID); b != nil {
				if b.send(ctlMsg{T: "out", D: m.D}) != nil {
					b.ws.Close()
				}
			}
		case "diag_result":
			diagMu.Lock()
			ch := diagWait[m.SID]
			diagMu.Unlock()
			if ch != nil {
				select {
				case ch <- m.D:
				default:
				}
			}
		case "exit":
			if b := nc.term(m.SID); b != nil {
				b.send(ctlMsg{T: "exit", D: m.D})
				b.ws.Close()
				nc.dropTerm(m.SID)
			}
		}
	}
}

// 在锁外关闭浏览器，唤醒阻塞的 ReadJSON；终端处理函数统一负责向节点发送 close。
func (nc *nodeConn) closeTerminals(uid uint, token string) {
	nc.tmu.Lock()
	var peers []*wsPeer
	for sid, b := range nc.terms {
		if (uid == 0 || b.userID == uid) && (token == "" || b.session == token) {
			delete(nc.terms, sid)
			peers = append(peers, b)
		}
	}
	nc.tmu.Unlock()
	for _, b := range peers {
		b.ws.Close()
	}
}

func revokeTerminals(uid uint, token string) {
	hubMu.Lock()
	conns := make([]*nodeConn, 0, len(hub))
	for _, nc := range hub {
		conns = append(conns, nc)
	}
	hubMu.Unlock()
	for _, nc := range conns {
		nc.closeTerminals(uid, token)
	}
}

func terminalAuthorized(ctx context.Context, nc *nodeConn, b *wsPeer) bool {
	if !panelCluster.ready() || getNodeConnection(nc.nodeID) != nc || !getLive(nc.nodeID).Terminal {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// 浏览器会话与探针可见性在同一次查询中检查。节点不同步时不允许继续远程管理。
	var n int64
	err := db.WithContext(ctx).Table("sessions").
		Joins("JOIN users ON users.id=sessions.user_id").
		Joins("JOIN nodes ON nodes.id=? AND nodes.group_id=?", nc.nodeID, nc.groupID).
		Joins("JOIN device_groups ON device_groups.id=nodes.group_id").
		Where("sessions.token=? AND sessions.user_id=? AND sessions.expire_at>?", b.session, b.userID, time.Now()).
		Where("users.admin=? AND users.enabled=? AND COALESCE(device_groups.hide_in_status,0)<>? AND device_groups.type<>?", true, true, 2, GroupChain).Count(&n).Error
	return err == nil && n == 1
}

// 直接退出和权限变更主动关闭；周期检查覆盖 CLI 修改、外部撤销等跨进程变更。
func watchTerminal(ctx context.Context, nc *nodeConn, b *wsPeer, sid string) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for i := 1; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if !terminalAuthorized(ctx, nc, b) || (i%5 == 0 && b.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(2*time.Second)) != nil) {
				nc.dropTerm(sid)
				b.ws.Close()
				return
			}
		}
	}
}

func handleAdminTerminal(c *gin.Context) {
	id, e := strconv.ParseUint(c.Param("id"), 10, 32)
	if e != nil || id == 0 {
		fail(c, 404, "节点不存在")
		return
	}
	ws, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	ws.SetReadLimit(4096)
	b := &wsPeer{ws: ws}
	deny := func(msg string) { b.send(ctlMsg{T: "exit", D: msg}) }
	ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	var auth ctlMsg
	if ws.ReadJSON(&auth) != nil || auth.T != "auth" {
		return
	}
	s, u, err := sessionUser(db.WithContext(c.Request.Context()), auth.Token)
	if err != nil || !u.Admin {
		deny("需要管理员权限")
		return
	}
	nc := getNodeConnection(uint(id))
	if nc == nil {
		deny("节点不在线")
		return
	}
	if !getLive(nc.nodeID).Terminal {
		deny("该节点没有开启在线终端，请在节点 Linux 菜单中单独授权")
		return
	}
	b.userID, b.session = u.ID, s.Token
	sid := randHex(16)
	nc.tmu.Lock()
	if nc.terms[sid] != nil || len(nc.terms) >= 32 {
		nc.tmu.Unlock()
		deny("终端会话过多，请先关闭闲置窗口")
		return
	}
	nc.terms[sid] = b
	nc.tmu.Unlock()
	defer nc.dropTerm(sid)
	// 先登记再核对，确保注销和登录竞态下没有遗漏的会话。
	sent, err := nc.sendWhen(ctlMsg{T: "open", SID: sid, Cols: auth.Cols, Rows: auth.Rows}, func() bool {
		return terminalAuthorized(c.Request.Context(), nc, b) && nc.term(sid) == b
	})
	if !sent {
		deny("终端授权已失效")
		return
	}
	if err != nil {
		nc.ws.Close()
		deny("节点连接已断开")
		return
	}
	log.Printf("管理员 #%d 打开节点 #%d 的在线终端，来源 %s", u.ID, nc.nodeID, c.ClientIP())
	defer func() {
		if nc.send(ctlMsg{T: "close", SID: sid}) != nil {
			nc.ws.Close()
		}
		log.Printf("管理员 #%d 关闭节点 #%d 的在线终端", u.ID, nc.nodeID)
	}()
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	go watchTerminal(ctx, nc, b, sid)
	ws.SetReadLimit(1 << 20)
	heartbeat := func(string) error {
		deadline := time.Now().Add(70 * time.Second)
		if s.ExpireAt.Before(deadline) {
			deadline = s.ExpireAt
		}
		return ws.SetReadDeadline(deadline)
	}
	if heartbeat("") != nil {
		return
	}
	ws.SetPongHandler(heartbeat)
	stillOpen := func() bool {
		return nc.term(sid) == b && time.Now().Before(s.ExpireAt) && getNodeConnection(nc.nodeID) == nc && getLive(nc.nodeID).Terminal
	}
	for {
		var m ctlMsg
		if ws.ReadJSON(&m) != nil || nc.term(sid) != b || time.Now().After(s.ExpireAt) {
			return
		}
		switch m.T {
		case "in":
			sent, err = nc.sendWhen(ctlMsg{T: "in", SID: sid, D: base64.StdEncoding.EncodeToString([]byte(m.D))}, stillOpen)
		case "resize":
			sent, err = nc.sendWhen(ctlMsg{T: "resize", SID: sid, Cols: m.Cols, Rows: m.Rows}, stillOpen)
		}
		if err != nil || !sent {
			return
		}
	}
}

// ---------- 规则诊断 ----------

var (
	diagMu   sync.Mutex
	diagWait = map[string]chan string{}
)

type diagNode struct {
	Node    string            `json:"node"`
	Results []diagnosedTarget `json:"results"`
	Err     string            `json:"err,omitempty"`
}

type diagnosedTarget struct {
	Target string `json:"target"`
	OK     bool   `json:"ok"`
	MS     int64  `json:"ms"`
	Err    string `json:"err,omitempty"`
}

// handleDiagnose 让规则所在入口组的每个在线节点实际连一次目标（走真实转发路径），返回耗时。
func handleDiagnose(c *gin.Context) {
	r := loadOwnRule(c)
	if r == nil {
		return
	}
	if r.TLSUnsupported {
		fail(c, 400, unsupportedTLSMessage)
		return
	}
	owner := me(c)
	if owner.ID != r.UserID {
		owner = &User{}
		if writeFailed(c, db.First(owner, "id=?", r.UserID).Error, "规则所属用户不存在") {
			return
		}
	}
	in := loadGroup(r.InGroupID)
	var exitGroup *DeviceGroup
	if r.OutGroupID != 0 {
		exitGroup = loadGroup(r.OutGroupID)
	}
	if !owner.usable() || r.Paused || in == nil || r.OutGroupID != 0 && exitGroup == nil || checkRulePath(owner, in, exitGroup, outPath(exitGroup, loadGroup)) != nil {
		fail(c, 403, "规则不可用或所属用户已失去线路权限")
		return
	}
	hubMu.Lock()
	var conns []*nodeConn
	for _, nc := range hub {
		if nc.groupID == r.InGroupID {
			conns = append(conns, nc)
		}
	}
	hubMu.Unlock()
	out := make([]diagNode, len(conns))
	var wg sync.WaitGroup
	for i, nc := range conns {
		wg.Add(1)
		go func(i int, nc *nodeConn) {
			defer wg.Done()
			var n Node
			db.Select("name").First(&n, nc.nodeID)
			out[i].Node = n.Name
			sid := randHex(8)
			ch := make(chan string, 1)
			diagMu.Lock()
			diagWait[sid] = ch
			diagMu.Unlock()
			defer func() {
				diagMu.Lock()
				delete(diagWait, sid)
				diagMu.Unlock()
			}()
			if nc.send(ctlMsg{T: "diag", SID: sid, Rule: r.ID}) != nil {
				out[i].Err = "节点连接已断开"
				return
			}
			select {
			case <-c.Request.Context().Done():
				return
			case res := <-ch:
				var results []diagnosedTarget
				if len(res) > 64<<10 || json.Unmarshal([]byte(res), &results) != nil || len(results) == 0 || len(results) > 16 {
					out[i].Err = "节点返回的诊断数据无效"
					return
				}
				out[i].Results = results
			case <-time.After(40 * time.Second):
				out[i].Err = "等待节点返回超时"
			}
		}(i, nc)
	}
	wg.Wait()
	// 只返回已知诊断字段。隐藏目标时同时去掉可能带地址的拨号错误。
	var site siteSettings
	if err := readKV(db, "site", &site); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		dbFail(c, err)
		return
	}
	hide := site.DiagnoseHideIP == 2 || site.DiagnoseHideIP == 1 && !me(c).Admin
	for i := range out {
		for j := range out[i].Results {
			row := &out[i].Results[j]
			if hide {
				row.Target = "目标 " + strconv.Itoa(j+1)
			}
			if row.Err != "" && (hide || !me(c).Admin) {
				row.Err = "连接失败"
			}
		}
	}
	c.JSON(200, gin.H{"nodes": out})
}
