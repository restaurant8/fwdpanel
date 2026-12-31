package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const syncInterval = 20 // 秒

type syncReq struct {
	PanelBackup     *backupReport   `json:"panel_backup,omitempty"`
	PanelURL        string          `json:"panel_url,omitempty"`
	PanelMoveStatus string          `json:"panel_move_status,omitempty"`
	TLSSPKI         string          `json:"tls_spki,omitempty"`
	OpsCapable      bool            `json:"ops_capable,omitempty"`
	GlobalCapable   bool            `json:"global_capable,omitempty"`
	Decisions       []routeDecision `json:"decisions,omitempty"`
	RouteReport     bool            `json:"route_report,omitempty"`
	ActiveChecks    bool            `json:"active_checks,omitempty"`
	Routes          []routeMetric   `json:"routes,omitempty"`
	Truncated       bool            `json:"routes_truncated,omitempty"`
	PortReport      bool            `json:"port_report,omitempty"`
	DirectPort      int             `json:"direct_port,omitempty"`
	Heartbeat       bool            `json:"heartbeat,omitempty"`
	WSPort          int             `json:"ws_port,omitempty"`
	TLSPort         int             `json:"tls_port,omitempty"`
	UDPPort         int             `json:"udp_port,omitempty"`
	LocalGroup      json.RawMessage `json:"local_group,omitempty"`

	UID       string `json:"uid"`
	Name      string `json:"name"`
	Version   string `json:"version"`
	Advertise string `json:"advertise"`
	Conns     int    `json:"conns"`     // TCP 连接数 + UDP 会话数
	ConnsUDP  int    `json:"conns_udp"` // 其中的 UDP 会话数；旧版节点不带，全部算作 TCP
	// 入口节点上报的各规则监听状态
	Rules map[uint]struct {
		OK  bool   `json:"ok"`
		Msg string `json:"msg"`
	} `json:"rules"`
	// 自上次同步以来各规则的流量增量（字节，上下行合计）
	Traffic   map[uint]int64 `json:"traffic"`
	TrafficID string         `json:"traffic_id,omitempty"`
	// 探针数据，面板不解析，原样交给前端
	Status json.RawMessage `json:"status"`
	// 节点是否开启了在线终端
	Terminal bool `json:"terminal"`
	// 出口节点自己指定的隧道端口和权重
	TunnelPort int    `json:"tunnel_port"`
	Weight     int    `json:"weight"`
	RevPort    int    `json:"rev_port"`
	IPv6       string `json:"ipv6"`
	IPv4       string `json:"ipv4"` // 节点自己探测到的公网 IPv4，旧版节点不带
}

type syncOut struct {
	Schedule     string         `json:"schedule,omitempty"`
	NodeIDs      []uint         `json:"node_ids,omitempty"`
	CapacityMbps []int          `json:"capacity_mbps,omitempty"`
	UDPAddrs     []string       `json:"udp_addrs,omitempty"`
	TLS          *tunnelOptions `json:"tls,omitempty"`
	Proto        string         `json:"proto"`
	Key          string         `json:"key"`
	Addrs        []string       `json:"addrs"`
	Weights      []int          `json:"weights,omitempty"` // 与 addrs 一一对应
	Mux          bool           `json:"mux"`
	WSHost       string         `json:"ws_host,omitempty"`
	WSPath       string         `json:"ws_path,omitempty"`
	Fallback     *syncOut       `json:"fallback,omitempty"` // 出口故障转移组
	// 反向隧道：入口不主动连出口，而是使用出口连进来的连接
	Reverse bool `json:"reverse,omitempty"`
	GroupID uint `json:"group_id,omitempty"`
	// 故障判定参数，来自入口组的高级配置
	MaxFail     int `json:"max_fail,omitempty"`
	FailTimeout int `json:"fail_timeout,omitempty"`
}

// syncTLS 是下发给入口节点的 TLS 入站设置。
type syncTLS struct {
	ruleTLS
	SNIs           []string `json:"snis"`
	RejectEmptySNI bool     `json:"reject_empty_sni,omitempty"`
}

// syncFilter 是入口组高级配置里的入站屏蔽设置。
type syncFilter struct {
	BlockedProtocol []string `json:"blocked_protocol,omitempty"`
	BlockedHost     []string `json:"blocked_host,omitempty"`
	AllowedHost     []string `json:"allowed_host,omitempty"`
	BlockedPath     []string `json:"blocked_path,omitempty"`
}

type syncRule struct {
	TLSFromGroup uint   `json:"tls_from_group,omitempty"` // 此规则允许的上一跳节点组
	SmartBind    bool   `json:"udp_smart_bind,omitempty"`
	OriginTLS    bool   `json:"origin_tls,omitempty"`
	OriginName   string `json:"origin_name,omitempty"`
	MaxFail      int    `json:"max_fail,omitempty"`
	FailTimeout  int    `json:"fail_timeout,omitempty"`

	ID         uint        `json:"id"`
	ListenPort int         `json:"listen_port,omitempty"`
	Proto      string      `json:"proto,omitempty"`
	Targets    []string    `json:"targets"`
	LB         string      `json:"lb,omitempty"`
	UserID     uint        `json:"user_id,omitempty"`
	UserSpeed  int64       `json:"user_speed,omitempty"`
	RuleSpeed  int64       `json:"rule_speed,omitempty"`
	IPLimit    int         `json:"ip_limit,omitempty"`
	UserConns  int         `json:"user_conn_limit,omitempty"`
	Next       *syncOut    `json:"next,omitempty"` // 出口侧：链式出口里本跳之后的下一跳
	RuleIPs    int         `json:"rule_ip_limit,omitempty"`
	ConnLimit  int         `json:"conn_limit,omitempty"`
	AcceptPP   bool        `json:"accept_pp,omitempty"`
	SendPP     int         `json:"send_pp,omitempty"`
	Out        *syncOut    `json:"out,omitempty"`
	Filter     *syncFilter `json:"filter,omitempty"`
	TLS        *syncTLS    `json:"tls,omitempty"`
}

type syncResp struct {
	PanelBackups    *panelBackups            `json:"panel_backups,omitempty"`
	PanelMove       *panelMove               `json:"panel_move,omitempty"`
	TLSPeers        map[uint]map[uint]string `json:"tls_peers,omitempty"`
	ReversePins     map[string]string        `json:"reverse_pins,omitempty"`
	Global          []globalHint             `json:"global,omitempty"`
	GlobalTTL       int                      `json:"global_ttl,omitempty"`
	FixedTunnelPort bool                     `json:"fixed_tunnel_port,omitempty"`
	EnableUDP       bool                     `json:"enable_udp,omitempty"`
	TunnelALPN      []string                 `json:"tunnel_alpn,omitempty"`
	Type            string                   `json:"type"`
	Interval        int                      `json:"interval"`
	TunnelPort      int                      `json:"tunnel_port,omitempty"`
	TunnelKey       string                   `json:"tunnel_key,omitempty"`
	TunnelProto     string                   `json:"tunnel_proto,omitempty"`
	// 出口侧：本组 ID，以及需要主动连过去的入口反向地址
	GroupID uint       `json:"group_id,omitempty"`
	Reverse []string   `json:"reverse,omitempty"`
	Rules   []syncRule `json:"rules"`
}

// 节点收到 401 会删除本地恢复配置并停止监听。只有确认凭据失效才能返回 401，
// 数据库故障、主备切换中的查询中断一律保留上次成功同步的配置，等待重试。
func nodeDBFail(c *gin.Context, err error) bool {
	if err == nil {
		return false
	}
	c.Header("Retry-After", "2")
	fail(c, 503, "节点数据暂时不可用，请稍后重试")
	return true
}

func authenticateNode(c *gin.Context, g *DeviceGroup) bool {
	tok := bearer(c)
	if tok != "" {
		err := db.WithContext(c.Request.Context()).First(g, "token = ?", tok).Error
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return !nodeDBFail(c, err)
		}
	}
	if !panelCluster.ready() && !standbyProbe(c) {
		nodeDBFail(c, errLostLease)
		return false
	}
	fail(c, 401, "对接密钥无效")
	return false
}

// handleNodeSync 是节点与面板之间的主要接口：
// 节点上报状态与流量，面板返回该节点应当生效的全部规则。
func handleNodeSync(c *gin.Context) {
	var g DeviceGroup
	if !authenticateNode(c, &g) {
		return
	}
	tok := g.Token
	var req syncReq
	if c.ShouldBindJSON(&req) != nil || req.UID == "" || len(req.UID) > 64 || len(req.Status) > 8192 {
		fail(c, 400, "请求格式错误")
		return
	}
	if req.TLSSPKI != "" && !validTLSPin(req.TLSSPKI) {
		fail(c, 400, "无效的节点 TLS 公钥指纹")
		return
	}
	receipt, validTraffic := parseTrafficID(g.ID, req.UID, req.TrafficID)
	if !validTraffic {
		fail(c, 422, "无效的流量批次编号")
		return
	}

	myCfg := g.cfg()
	override := ""
	if g.Type == GroupIn && len(req.LocalGroup) > 0 {
		if len(req.LocalGroup) > 65536 {
			fail(c, 400, "本地入口配置过大")
			return
		}
		dec := json.NewDecoder(strings.NewReader(string(req.LocalGroup)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&myCfg); err != nil {
			fail(c, 400, "group.json 格式错误 "+err.Error())
			return
		}
		if msg := myCfg.validate(); msg != "" {
			fail(c, 400, "group.json "+msg)
			return
		}
		if myCfg.Protocol == "http" || myCfg.Protocol == "ws" || myCfg.Protocol == "direct" {
			fail(c, 400, "反向隧道目前仅支持 TLS")
			return
		}
		var fields map[string]json.RawMessage
		json.Unmarshal(req.LocalGroup, &fields)
		if _, ok := fields["reverse_group"]; ok {
			b, _ := json.Marshal(myCfg.ReverseGroup)
			override = string(b)
		}
	}
	for _, port := range []int{req.DirectPort, req.WSPort, req.TLSPort, req.RevPort, req.UDPPort, req.TunnelPort, req.Weight} {
		if port < 0 || port > 65535 {
			fail(c, 400, "无效的节点端口或权重")
			return
		}
	}
	q := db.WithContext(c.Request.Context())
	var node Node
	if nodeDBFail(c, q.Where(Node{GroupID: g.ID, UID: req.UID}).FirstOrCreate(&node).Error) {
		return
	}
	previous := node
	node.TLSSPKI = req.TLSSPKI
	node.PortReport, node.DirectPort, node.WSPort, node.TLSPort = req.PortReport, req.DirectPort, req.WSPort, req.TLSPort
	node.Name, node.Version, node.Advertise = req.Name, req.Version, req.Advertise
	node.IP, node.Conns, node.LastSeen = nodeIP(c.ClientIP(), req.IPv4), req.Conns, time.Now()
	node.TunnelPort, node.Weight, node.RevPort = req.TunnelPort, req.Weight, req.RevPort
	node.UDPPort, node.ReverseOverride = req.UDPPort, override
	if req.PortReport {
		node.TunnelPort = node.transportPort(tunnelProto(&g))
	}
	node.ConnsUDP = min(max(req.ConnsUDP, 0), req.Conns)
	node.IP6 = ""
	if ip := net.ParseIP(req.IPv6); ip != nil && ip.To4() == nil {
		node.IP6 = ip.String()
	}
	// 只更新已有记录。卸载回报和最后一次心跳并发时，心跳不能重新插入已删除的记录。
	// 写入指纹时再次约束对接密钥，避免密钥重置前已开始的旧请求重新登记。
	validGroup := q.Model(&DeviceGroup{}).Select("1").Where("id = ? AND token = ?", g.ID, tok)
	saved := q.Model(&node).Where("EXISTS (?)", validGroup).Select("*").Omit("ID", "PanelWeight", "CapacityMbps", "Note").Updates(&node)
	if nodeDBFail(c, saved.Error) {
		return
	}
	if saved.RowsAffected == 0 {
		// MySQL 对内容没有变化的更新也可能返回零。
		var count int64
		if nodeDBFail(c, q.Model(&Node{}).Where("id = ? AND EXISTS (?)", node.ID, validGroup).Count(&count).Error) {
			return
		}
		if count == 0 {
			if !panelCluster.ready() {
				nodeDBFail(c, errLostLease)
				return
			}
			fail(c, 401, "节点已删除或对接密钥已变更")
			return
		}
	}
	if nodeRouteChanged(&g, &previous, &node) {
		nudgeAll()
	}
	lv := nodeLive{Status: req.Status, Terminal: req.Terminal,
		PanelURL: cleanPanelOrigin(req.PanelURL, true), PanelMoveStatus: cleanMoveStatus(req.PanelMoveStatus)}

	if nodeDBFail(c, submitTraffic(&g, req.Traffic, receipt)) {
		return
	}

	resp := syncResp{Type: g.Type, Interval: syncInterval, Rules: []syncRule{}}
	policy := currentAddress()
	home := lv.PanelURL
	if lv.PanelMoveStatus != "manual" && strings.HasPrefix(home, "https://") {
		lv.Backup = sanitizeBackupReport(req.PanelBackup, policy)
		if lv.Backup != nil {
			home = lv.Backup.Primary
			resp.PanelBackups = backupOffer(policy)
		}
	}
	// Being on a temporary backup must not retrigger a completed migration.
	resp.PanelMove = newPanelMove(policy, node.ID, home, lv.PanelMoveStatus, time.Now())
	if !req.Heartbeat || !nodeConnected(node.ID) {
		resp.Interval = 10
	} // 旧节点或控制连接尚未建立
	if g.Type != GroupIn && g.Type != GroupOut {
		// 仅监控（以及没有节点的链式出口）：只收探针数据
		respondNodeSync(c, node.ID, lv, &resp)
		return
	}

	// 结算流量后，在同一快照中读取权限、规则、出口和指纹。提交失败也不返回半份配置。
	err := q.Transaction(func(tx *gorm.DB) error {
		var current DeviceGroup
		if err := tx.First(&current, "id = ? AND token = ?", g.ID, tok).Error; err != nil {
			return err
		}
		if current.Type != g.Type || current.Config != g.Config {
			return errors.New("同步期间设备组配置已变更")
		}
		if current.Type == GroupIn && len(req.LocalGroup) > 0 && myCfg.DisableUDP != nil {
			current.BlockUDP = *myCfg.DisableUDP
		}
		return resp.buildRules(tx, &req, &node, current, myCfg)
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if nodeDBFail(c, err) {
		return
	}
	if g.Type == GroupIn {
		for id, s := range req.Rules {
			setRuleStatus(id, node.ID, s.OK, s.Msg)
		}
	}
	lv.Routes = newRouteLive(&req, &resp)
	if lv.Routes != nil && len(lv.Routes.globalRules) > 0 {
		now := time.Now()
		decisions.accept(node.ID, lv.Routes, req.Decisions, now)
		resp.Global, resp.GlobalTTL = scheduleSnapshot.Load().hints(node.ID, lv.Routes, now)
	}
	if lv.Routes != nil && len(lv.Routes.allowed) > 0 && (!req.Heartbeat || !nodeConnected(node.ID)) {
		resp.Interval = 5
	}
	respondNodeSync(c, node.ID, lv, &resp)
}

func respondNodeSync(c *gin.Context, nodeID uint, lv nodeLive, resp *syncResp) {
	// 请求期间可能发生切主，过期的进程不能将旧配置恢复给节点。
	if !panelCluster.ready() {
		nodeDBFail(c, errLostLease)
		return
	}
	setLive(nodeID, lv)
	c.JSON(200, resp)
}

// 接管后大量节点会同时重连。只查询规则需要的用户字段和设备组，
// 按批次读取，避免每个用户、每个设备组都单独往返一次远端数据库。
func syncRuleDependencies(tx *gorm.DB, g *DeviceGroup, rules []Rule) (map[uint]*User, map[uint]*DeviceGroup, error) {
	const batchSize = 500
	users := make(map[uint]*User)
	for _, r := range rules {
		if !r.TLSUnsupported {
			users[r.UserID] = nil
		}
	}
	for ids := range slices.Chunk(slices.Collect(maps.Keys(users)), batchSize) {
		var rows []User
		if err := tx.Select("id", "group_id", "enabled", "admin", "traffic_used", "traffic_limit", "expire_at",
			"speed_limit", "ip_limit", "conn_limit").Where("id IN ?", ids).Find(&rows).Error; err != nil {
			return nil, nil, err
		}
		for i := range rows {
			users[rows[i].ID] = &rows[i]
		}
	}

	groups := map[uint]*DeviceGroup{g.ID: g}
	pending := make(map[uint]bool)
	add := func(id uint) {
		if id != 0 && groups[id] == nil {
			pending[id] = true
		}
	}
	load := func() error {
		for ids := range slices.Chunk(slices.Collect(maps.Keys(pending)), batchSize) {
			var rows []DeviceGroup
			if err := tx.Where("id IN ?", ids).Find(&rows).Error; err != nil {
				return err
			}
			for i := range rows {
				groups[rows[i].ID] = &rows[i]
			}
		}
		clear(pending)
		return nil
	}
	for _, r := range rules {
		if u := users[r.UserID]; r.TLSUnsupported || u == nil || !u.usable() {
			continue
		}
		add(r.InGroupID)
		add(r.OutGroupID)
	}
	if err := load(); err != nil {
		return nil, nil, err
	}
	// 仅允许普通出口作为链中各跳和备用组，第二批已覆盖所有有效路径。
	for _, group := range groups {
		switch group.Type {
		case GroupChain:
			for _, id := range group.HopIDs {
				add(id)
			}
		case GroupOut:
			if g.Type == GroupIn {
				add(group.FailoverGroupID)
			}
		}
	}
	if err := load(); err != nil {
		return nil, nil, err
	}
	return users, groups, nil
}

func (resp *syncResp) buildRules(tx *gorm.DB, req *syncReq, node *Node, g DeviceGroup, myCfg groupConfig) error {
	// 按本次同步已校验的出口和备用组缓存，链式出口不使用故障转移或独立 UDP。
	type routeKey struct {
		primary, backup *DeviceGroup
		chain           bool
	}
	outs := map[routeKey]*syncOut{}
	outFor := func(og, fb *DeviceGroup, chain bool) (*syncOut, error) {
		key := routeKey{og, fb, chain}
		o, ok := outs[key]
		if !ok {
			v6 := g.Type == GroupIn && prefersV6(myCfg.IPv6Group, og.ID)
			var err error
			o, err = outInfo(tx, og, v6)
			if err != nil {
				return nil, err
			}
			if g.Type == GroupOut && og.cfg().Mux == nil {
				o.Mux = false
			}
			if fb != nil {
				o.Fallback, err = outInfo(tx, fb, g.Type == GroupIn && prefersV6(myCfg.IPv6Group, fb.ID))
				if err != nil {
					return nil, err
				}
				o.Fallback.MaxFail, o.Fallback.FailTimeout = myCfg.MaxFail, myCfg.FailTimeoutSec
			}
			o.MaxFail, o.FailTimeout = myCfg.MaxFail, myCfg.FailTimeoutSec
			// 本入口节点开了反向端口，且入口组配置了这个出口组走反向隧道
			if g.Type == GroupIn && node.RevPort > 0 && wantsReverse(myCfg.ReverseGroup, og.ID) {
				o.Reverse, o.GroupID = true, og.ID
			}
			for t := o; t != nil; t = t.Fallback {
				// 旧节点将无法识别的策略视为最少连接，兼容下发本地智能。
				if t.Schedule == "global" && (!req.GlobalCapable || !req.RouteReport) {
					t.Schedule = "smart"
				}
				if g.Type != GroupIn || chain || myCfg.UDPOverTCP || t.Reverse {
					t.UDPAddrs = nil
				}
			}
			// 主组通过双向 TLS 传 UDP 时，带原生 UDP 端口的 TLS 备用组也必须走同样的承载。
			if req.TLSSPKI != "" && o.Fallback != nil && o.Fallback.Proto == "tls" && (o.Reverse || (o.Proto == "tls" && len(o.UDPAddrs) == 0)) {
				o.Fallback.UDPAddrs = nil
			}
			outs[key] = o
		}
		return o, nil
	}
	var filter *syncFilter
	if len(myCfg.BlockedProtocol)+len(myCfg.BlockedHost)+len(myCfg.AllowedHost)+len(myCfg.BlockedPath) > 0 {
		filter = &syncFilter{myCfg.BlockedProtocol, myCfg.BlockedHost, myCfg.AllowedHost, myCfg.BlockedPath}
	}

	var rules []Rule
	var reverseSources map[uint]bool
	if g.Type == GroupIn {
		if err := tx.Where("in_group_id = ? AND paused = ?", g.ID, false).Order("id").Find(&rules).Error; err != nil {
			return err
		}
	} else {
		resp.TunnelPort, resp.TunnelKey, resp.TunnelProto = g.TunnelPort, g.TunnelKey, tunnelProto(&g)
		// 静态地址依赖稳定的后端监听端口，显式配置的组端口也应优先于随机分配。
		resp.FixedTunnelPort = myCfg.ConnectType == "static" || myCfg.TunnelPort != nil
		resp.GroupID = g.ID
		if req.TLSSPKI != "" {
			reverseSources = make(map[uint]bool)
		}
		// 普通正向出口只有实际需要 UDP 的规则才开启额外的监听。
		if myCfg.TLS != nil {
			resp.TunnelALPN = myCfg.TLS.ALPN
		}
		if err := tx.Where("out_group_id <> 0 AND paused = ?", false).Order("id").Find(&rules).Error; err != nil {
			return err
		}
	}

	users, groups, err := syncRuleDependencies(tx, &g, rules)
	if err != nil {
		return err
	}
	group := func(id uint) *DeviceGroup { return groups[id] }
	for _, r := range rules {
		if r.TLSUnsupported {
			continue
		}
		u := users[r.UserID]
		if u == nil || !u.usable() {
			continue
		}
		in := group(r.InGroupID)
		var out *DeviceGroup
		var path []*DeviceGroup
		chain := false
		if r.OutGroupID != 0 {
			out = group(r.OutGroupID)
			if path = outPath(out, group); path == nil {
				continue // 出口组已不存在，或链式出口没配置完整
			}
			chain = out.Type == GroupChain
			// 出口节点只拿经过自己的规则
			if g.Type == GroupOut && !pathServedBy(path, &g, !chain) {
				continue
			}
		}
		if in == nil || checkRulePerm(u, in, out) != nil {
			continue
		}
		if g.Type == GroupOut && g.OwnerID != 0 && g.ID != r.OutGroupID && checkRulePerm(u, in, &g) != nil {
			continue // 备用个人出口也必须满足该入口的访问限制。
		}
		ic := in.cfg()
		if g.Type == GroupIn {
			ic = myCfg
		}
		if (ic.TLSInboundPolicy > 0 && r.TLS == nil) || (ic.TLSInboundPolicy == 2 && !u.Admin) {
			continue
		}
		sr := syncRule{ID: r.ID, Targets: strings.Split(r.Targets, "\n"), LB: r.LB, MaxFail: ic.MaxFail, FailTimeout: ic.FailTimeoutSec}
		if r.TLS != nil {
			sr.OriginTLS, sr.OriginName = r.TLS.OriginTLS, r.TLS.OriginName
		}
		if g.Type == GroupIn {
			sr.SmartBind = in.UDPSmartBind
			sr.ListenPort, sr.Proto = r.ListenPort, "both"
			if in.BlockUDP {
				sr.Proto = "tcp"
			}
			sr.RuleIPs, sr.ConnLimit, sr.AcceptPP, sr.SendPP = r.IPLimit, r.ConnLimit, r.AcceptPP, r.SendPP
			sr.UserID, sr.UserSpeed, sr.RuleSpeed, sr.IPLimit = u.ID, u.SpeedLimit, r.SpeedLimit, u.IPLimit
			sr.UserConns = u.ConnLimit
			sr.Filter = filter
			if r.TLS != nil {
				sr.TLS = &syncTLS{ruleTLS: *r.TLS, SNIs: r.TLS.sniList(), RejectEmptySNI: myCfg.TLSRejectEmptySNI}
			}
			if out != nil {
				var backup *DeviceGroup
				if !chain && out.FailoverGroupID != 0 {
					if fb := group(out.FailoverGroupID); validFallback(out, fb) && (fb.OwnerID == 0 || checkRulePerm(u, in, fb) == nil) {
						backup = fb
					}
				}
				var err error
				sr.Out, err = outFor(path[0], backup, chain)
				if err != nil {
					return err
				}
			}
		} else {
			if req.TLSSPKI != "" {
				sr.TLSFromGroup = in.ID
				if path[0].ID == g.ID {
					// 只有第一跳可以反向连入口。备用组和后续链路仍走正向。
					reverseSources[in.ID] = true
				}
			}
			if !chain && !in.BlockUDP && r.TLS == nil && !myCfg.UDPOverTCP && myCfg.ConnectType != "static" {
				resp.EnableUDP = true
			}
			// 链式出口：本组不是最后一跳时，把流量转交给下一跳
			for i, p := range path {
				if p.ID != g.ID {
					continue
				}
				if req.TLSSPKI != "" && i > 0 {
					sr.TLSFromGroup = path[i-1].ID
				}
				if i+1 < len(path) {
					var err error
					sr.Next, err = outFor(path[i+1], nil, true)
					if err != nil {
						return err
					}
				}
				break
			}
		}
		resp.Rules = append(resp.Rules, sr)
	}
	if g.Type == GroupOut {
		if err := resp.addReverseTargets(tx, reverseSources); err != nil {
			return err
		}
	}
	if req.TLSSPKI != "" {
		return resp.addTLSPeers(tx)
	}
	return nil
}

var nonPublicV4 = func() []*net.IPNet {
	var out []*net.IPNet
	for _, s := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
	} {
		_, n, _ := net.ParseCIDR(s)
		out = append(out, n)
	}
	return out
}()

// isPublicV4 判断是不是可以从公网直接访问的 IPv4 地址。
func isPublicV4(ip net.IP) bool {
	ip = ip.To4()
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, n := range nonPublicV4 {
		if n.Contains(ip) {
			return false
		}
	}
	return true
}

// nodeIP 决定节点的 IPv4 地址：优先用节点自己探测并上报的公网地址，没有才用面板看到的来源地址。
// 来源地址在这些情况下不是节点的真实地址：节点与面板同机（127.0.0.1）、面板在 CDN 或反向代理之后、
// 节点经代理访问面板、节点经 IPv6 访问面板。
func nodeIP(seen, reported string) string {
	if ip := net.ParseIP(reported); isPublicV4(ip) {
		return ip.To4().String()
	}
	return seen
}

func (n *Node) transportPort(proto string) int {
	switch proto {
	case "direct":
		return n.DirectPort
	case "tls", "tls_simple":
		return n.TLSPort
	case "ws", "http":
		return n.WSPort
	}
	return 0
}

// 旧节点上报的 TunnelPort 是通用端口。必须保留它，以便切换协议时
// 不把之前的 WS 或 TLS 专用端口误用作另一种协议的默认端口。
func (n *Node) outboundPort(g *DeviceGroup) int {
	proto := tunnelProto(g)
	if proto == "direct" && !n.PortReport {
		return 0
	}
	if p := n.transportPort(proto); n.PortReport || p > 0 {
		return p // 新节点报告 0 表示该端口尚未就绪。
	}
	if n.TunnelPort > 0 {
		return n.TunnelPort
	}
	return g.TunnelPort
}

func nodeRouteChanged(g *DeviceGroup, old, current *Node) bool {
	if old.TLSSPKI != current.TLSSPKI && (g.Type == GroupIn || g.Type == GroupOut) {
		return true
	}
	switch g.Type {
	case GroupOut:
		before, after := old.outboundPort(g), current.outboundPort(g)
		return before != after || after > 0 && (!availableForLoad(g, old) || old.UDPPort != current.UDPPort ||
			old.host() != current.host() || old.IP6 != current.IP6 || old.weight() != current.weight())
	case GroupIn:
		return old.RevPort != current.RevPort || current.RevPort > 0 && (!old.online() ||
			old.host() != current.host() || old.ReverseOverride != current.ReverseOverride)
	}
	return false
}

// tunnelProto 把界面上的协议名映射成节点端实际使用的传输方式。
func tunnelProto(g *DeviceGroup) string {
	if g.TunnelProto == "ws" || g.TunnelProto == "http" || g.TunnelProto == "direct" {
		return g.TunnelProto
	}
	return "tls"
}

func wantsReverse(list []uint, outID uint) bool {
	return prefersV6(list, outID)
}

// prefersV6 解读入口组的 ipv6_group：列表里有 0 表示"全部出口优先 IPv6，其余列出的例外"，
// 否则表示"只有列出的出口优先 IPv6"。
func prefersV6(list []uint, outID uint) bool {
	if !containsID(list, 0) {
		return containsID(list, outID)
	}
	for _, id := range list {
		if id != 0 && id == outID {
			return false
		}
	}
	return true
}

// connectHost 决定入口连接某个出口节点时用哪个地址，优先级从高到低：
//  1. 节点自己指定的连接地址（-advertise）
//  2. 出口组 connect_type = dyn_ip4：IPv4
//  3. 入口组的 ipv6_group 选中了这个出口组：IPv6，节点没有 IPv6 时回落到 IPv4
//  4. 出口组 connect_type = dyn_ip6：IPv6，节点没有 IPv6 时不使用这个节点（不回落）
//  5. 默认：面板看到的节点地址
//
// 返回空串表示这个节点不可用。
func connectHost(n *Node, connectType string, preferV6 bool) string {
	switch {
	case n.Advertise != "":
		return n.Advertise
	case connectType == "dyn_ip4":
		return n.IP
	case preferV6 && n.IP6 != "":
		return n.IP6
	case connectType == "dyn_ip6":
		return n.IP6
	}
	return n.IP
}

// 设备状态的离线时间和从出口负载移除的时间独立计算。
func availableForLoad(g *DeviceGroup, n *Node) bool {
	window := nodeOnlineWindow
	if g.OfflineDrain >= 20 {
		window = time.Duration(g.OfflineDrain) * time.Second
	}
	return routeAvailable(n.LastSeen, window, time.Now())
}

// outInfo 返回入口连接某个出口组所需的信息：协议、密钥，以及每个在线节点的地址和权重。
// 出口组设置了 static 连接地址时，所有入口都固定连那个地址。preferV6 来自入口组的 ipv6_group。
func outInfo(tx *gorm.DB, g *DeviceGroup, preferV6 bool) (*syncOut, error) {
	cfg := g.cfg()
	o := &syncOut{GroupID: g.ID, Schedule: scheduleOrDefault(cfg.Schedule), TLS: cfg.TLS, Proto: tunnelProto(g), Key: g.TunnelKey, Addrs: []string{}, Mux: cfg.Mux == nil || *cfg.Mux}
	if cfg.WS != nil {
		o.WSHost, o.WSPath = cfg.WS.Host, cfg.WS.Path
	}
	if cfg.ConnectType == "static" {
		port := cfg.ConnectPort
		if port == 0 {
			port = g.TunnelPort
		}
		o.Addrs = append(o.Addrs, net.JoinHostPort(cfg.ConnectAddress, strconv.Itoa(port)))
		o.NodeIDs, o.CapacityMbps = []uint{0}, []int{0}
		return o, nil
	}
	var nodes []Node
	if err := tx.Where("group_id = ?", g.ID).Order("id").Find(&nodes).Error; err != nil {
		return nil, err
	}
	for i := range nodes {
		n := &nodes[i]
		if !availableForLoad(g, n) {
			continue
		}
		host := connectHost(n, cfg.ConnectType, preferV6)
		if host == "" {
			continue
		}
		port := n.outboundPort(g)
		if port == 0 {
			continue
		}
		o.Addrs = append(o.Addrs, net.JoinHostPort(host, strconv.Itoa(port)))
		o.Weights = append(o.Weights, n.weight())
		o.NodeIDs = append(o.NodeIDs, n.ID)
		o.CapacityMbps = append(o.CapacityMbps, n.CapacityMbps)
		if n.UDPPort > 0 && !cfg.UDPOverTCP {
			o.UDPAddrs = append(o.UDPAddrs, net.JoinHostPort(host, strconv.Itoa(n.UDPPort)))
		} else {
			o.UDPAddrs = append(o.UDPAddrs, "")
		}
	}
	// 混用旧版节点时保持整组的 TCP 分帧方式。
	for _, a := range o.UDPAddrs {
		if a == "" {
			o.UDPAddrs = nil
			break
		}
	}
	return o, nil
}

// recordTraffic 记账：
//   - 规则流量、每日统计只取入口上报的实际流量
//   - 用户已用流量 = 入口实际流量*入口倍率 + 出口实际流量*出口倍率
func writeTraffic(db *gorm.DB, g *DeviceGroup, traffic map[uint]int64) error {
	var loadErr error
	loadGroup := func(id uint) *DeviceGroup {
		if id == 0 {
			return nil
		}
		var x DeviceGroup
		if err := db.First(&x, id).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				loadErr = err
			}
			return nil
		}
		return &x
	}
	today := time.Now().Format("2006-01-02")
	var total int64
	for id, d := range traffic {
		if d <= 0 {
			continue
		}
		var r Rule
		if err := db.First(&r, id).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			continue
		}
		if g.Type == GroupIn && r.InGroupID != g.ID {
			continue
		}
		ratio := g.Ratio
		if g.Type != GroupIn {
			// 出口侧：必须是这条规则链路上的一跳，或（非链式时）某一跳的故障转移组
			out := loadGroup(r.OutGroupID)
			path := outPath(out, loadGroup)
			if loadErr != nil {
				return loadErr
			}
			chain := out != nil && out.Type == GroupChain
			if g.Type != GroupOut || g.OwnerID != 0 && g.OwnerID != r.UserID || !pathServedBy(path, g, !chain) {
				continue
			}
			if chain {
				// 链式出口按链式出口本身的倍率计费一次（取第一跳的上报），忽略各跳自己的倍率
				ratio = 0
				if path[0].ID == g.ID {
					ratio = out.Ratio
				}
			}
		}
		total += d
		if err := db.Model(&User{}).Where("id = ?", r.UserID).
			Update("traffic_used", gorm.Expr("traffic_used + ?", int64(float64(d)*ratio))).Error; err != nil {
			return err
		}
		if g.Type == GroupIn {
			if err := db.Model(&Rule{}).Where("id = ?", r.ID).
				UpdateColumn("traffic_used", gorm.Expr("traffic_used + ?", d)).Error; err != nil {
				return err
			}
			if err := db.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "date"}, {Name: "user_id"}},
				DoUpdates: clause.Assignments(map[string]any{"bytes": gorm.Expr("traffic_dailies.bytes + ?", d)}),
			}).Create(&TrafficDaily{Date: today, UserID: r.UserID, Bytes: d}).Error; err != nil {
				return err
			}
			if err := db.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "date"}, {Name: "group_id"}},
				DoUpdates: clause.Assignments(map[string]any{"bytes": gorm.Expr("group_traffic_dailies.bytes + ?", d)}),
			}).Create(&GroupTrafficDaily{Date: today, GroupID: g.ID, Bytes: d}).Error; err != nil {
				return err
			}
		}
	}
	if total > 0 {
		return db.Model(&DeviceGroup{}).Where("id = ?", g.ID).
			Update("traffic_used", gorm.Expr("traffic_used + ?", total)).Error
	}
	return nil
}
