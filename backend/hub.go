package main

import (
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
	ws *websocket.Conn
	mu sync.Mutex
}

func (p *wsPeer) send(m ctlMsg) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !panelCluster.ready() {
		return http.ErrServerClosed
	}
	p.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return p.ws.WriteJSON(m)
}

type nodeConn struct {
	service serviceSession
	wsPeer
	nodeID      uint
	groupID     uint
	serviceName string
	panelHost   string
	tmu         sync.Mutex
	terms       map[string]*wsPeer // 终端会话 ID -> 管理员浏览器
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
	live[id] = l
	liveMu.Unlock()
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
	if errors.Is(err, gorm.ErrRecordNotFound) {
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
	nc := &nodeConn{wsPeer: wsPeer{ws: ws}, nodeID: node.ID, groupID: g.ID, panelHost: c.Request.Host, terms: map[string]*wsPeer{}}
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
		// 节点掉线，结束它身上所有的终端会话
		nc.tmu.Lock()
		for _, b := range nc.terms {
			b.send(ctlMsg{T: "exit", D: "节点连接已断开"})
			b.ws.Close()
		}
		nc.terms = map[string]*wsPeer{}
		nc.tmu.Unlock()
	}()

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
					log.Printf("节点 #%d 升级回执保存失败: %v", node.ID, err)
				}
			}
		case "service", "service_ack":
			if getNodeConnection(node.ID) == nc {
				if err := receiveService(db, nc, m, time.Now().Unix()); err != nil {
					log.Printf("保存节点 #%d 运维回报失败: %v", node.ID, err)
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
				b.send(ctlMsg{T: "out", D: m.D})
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

// handleAdminTerminal 把管理员浏览器接到节点上的一个 shell。
// 浏览器的第一条消息必须是 {t:"auth", token, cols, rows}。
func handleAdminTerminal(c *gin.Context) {
	ws, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	ws.SetReadLimit(1 << 20)
	b := &wsPeer{ws: ws}
	deny := func(msg string) { b.send(ctlMsg{T: "exit", D: msg}) }

	ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	var auth ctlMsg
	if ws.ReadJSON(&auth) != nil || auth.T != "auth" {
		return
	}
	var s Session
	var u User
	if auth.Token == "" || db.First(&s, "token = ? AND expire_at > ?", auth.Token, time.Now()).Error != nil ||
		db.First(&u, s.UserID).Error != nil || !u.Enabled || !u.Admin {
		deny("需要管理员权限")
		return
	}
	id, _ := strconv.ParseUint(c.Param("id"), 10, 32)
	hubMu.Lock()
	nc := hub[uint(id)]
	hubMu.Unlock()
	if nc == nil {
		deny("节点不在线")
		return
	}
	if !getLive(nc.nodeID).Terminal {
		deny("该节点没有开启在线终端（在节点的 start.sh 里给启动命令加上 -enable-terminal 后重启服务）")
		return
	}

	sid := randHex(8)
	nc.tmu.Lock()
	nc.terms[sid] = b
	nc.tmu.Unlock()
	defer func() {
		nc.dropTerm(sid)
		nc.send(ctlMsg{T: "close", SID: sid})
	}()
	log.Printf("管理员 %s 打开了节点 #%d 的在线终端 (来自 %s)", u.Username, nc.nodeID, c.ClientIP())
	if nc.send(ctlMsg{T: "open", SID: sid, Cols: auth.Cols, Rows: auth.Rows}) != nil {
		deny("节点连接已断开")
		return
	}

	ws.SetReadDeadline(time.Time{})
	for {
		var m ctlMsg
		if ws.ReadJSON(&m) != nil {
			return
		}
		switch m.T {
		case "in":
			nc.send(ctlMsg{T: "in", SID: sid, D: base64.StdEncoding.EncodeToString([]byte(m.D))})
		case "resize":
			nc.send(ctlMsg{T: "resize", SID: sid, Cols: m.Cols, Rows: m.Rows})
		}
	}
}

// ---------- 规则诊断 ----------

var (
	diagMu   sync.Mutex
	diagWait = map[string]chan string{}
)

type diagNode struct {
	Node    string          `json:"node"`
	Results json.RawMessage `json:"results"` // 节点返回的 [{target, ok, ms, err}]
	Err     string          `json:"err,omitempty"`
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
			case res := <-ch:
				out[i].Results = json.RawMessage(res)
			case <-time.After(40 * time.Second):
				out[i].Err = "等待节点返回超时"
			}
		}(i, nc)
	}
	wg.Wait()
	// 按站点设置隐藏目标地址：1 对非管理员隐藏，2 对所有人隐藏
	if hide := loadSite().DiagnoseHideIP; hide == 2 || (hide == 1 && !me(c).Admin) {
		for i := range out {
			var rs []map[string]any
			if json.Unmarshal(out[i].Results, &rs) == nil {
				for j := range rs {
					rs[j]["target"] = "目标 " + strconv.Itoa(j+1)
					if e, _ := rs[j]["err"].(string); e != "" {
						rs[j]["err"] = "连接失败"
					}
				}
				out[i].Results, _ = json.Marshal(rs)
			}
		}
	}
	c.JSON(200, gin.H{"nodes": out})
}
