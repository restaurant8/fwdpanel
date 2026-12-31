package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
)

// ---------- 统计 ----------

type dayStat struct {
	Date  string `json:"date"`
	Bytes int64  `json:"bytes"`
}

// lastDays 返回最近 n 天（含今天）的流量，userID 为 0 时统计全站。
func lastDays(n int, userID uint) []dayStat {
	out := make([]dayStat, n)
	idx := map[string]int{}
	now := time.Now()
	for i := 0; i < n; i++ {
		d := now.AddDate(0, 0, i-n+1).Format("2006-01-02")
		out[i] = dayStat{Date: d}
		idx[d] = i
	}
	q := db.Model(&TrafficDaily{}).Select("date, SUM(bytes) AS bytes").
		Where("date >= ?", out[0].Date).Group("date")
	if userID != 0 {
		q = q.Where("user_id = ?", userID)
	}
	var rows []dayStat
	q.Scan(&rows)
	for _, r := range rows {
		if i, ok := idx[r.Date]; ok {
			out[i].Bytes = r.Bytes
		}
	}
	return out
}

func handleUserStats(c *gin.Context) {
	u := me(c)
	var rules int64
	db.Model(&Rule{}).Where("user_id = ?", u.ID).Count(&rules)
	c.JSON(200, gin.H{"rules": rules, "days": lastDays(7, u.ID)})
}

type rankRow struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

// 先取前十名再关联名称。用户或设备组已删除时仍显示原有流量和编号。
func trafficRank(tx *gorm.DB, date string, groups bool) ([]rankRow, error) {
	top := tx.Model(&TrafficDaily{}).Select("user_id AS id, bytes")
	label, join := "users.username", "LEFT JOIN users ON users.id = ranked.id"
	if groups {
		top = tx.Model(&GroupTrafficDaily{}).Select("group_id AS id, bytes")
		label, join = "device_groups.name", "LEFT JOIN device_groups ON device_groups.id = ranked.id"
	}
	top = top.Where("date = ? AND bytes > 0", date).Order("bytes DESC, id ASC").Limit(10)
	var ranks []struct {
		ID    uint
		Name  string
		Bytes int64
	}
	err := tx.Table("(?) AS ranked", top).Joins(join).
		Select("ranked.id, ranked.bytes, COALESCE(" + label + ", '') AS name").
		Order("ranked.bytes DESC, ranked.id ASC").Scan(&ranks).Error
	if err != nil {
		return nil, err
	}
	rows := make([]rankRow, len(ranks))
	for i, r := range ranks {
		rows[i] = rankRow{fmt.Sprintf("%s (#%d)", r.Name, r.ID), r.Bytes}
	}
	return rows, nil
}

func queryAdminStats(tx *gorm.DB, now time.Time) (gin.H, error) {
	today, yesterday := now.Format(time.DateOnly), now.AddDate(0, 0, -1).Format(time.DateOnly)
	var users int64
	if err := tx.Model(&User{}).Count(&users).Error; err != nil {
		return nil, err
	}
	var traffic struct{ Today, Yesterday int64 }
	if err := tx.Model(&TrafficDaily{}).Where("date IN ?", []string{today, yesterday}).
		Select(`COALESCE(SUM(CASE WHEN date = ? THEN bytes END),0) AS today,
			COALESCE(SUM(CASE WHEN date = ? THEN bytes END),0) AS yesterday`, today, yesterday).
		Scan(&traffic).Error; err != nil {
		return nil, err
	}

	// 已完成的充值按到账时间和面板本地自然日、自然月计算。
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	var paid struct{ Today, Yesterday, ThisMonth, LastMonth float64 }
	if err := tx.Model(&Order{}).Where("type = ? AND status = ? AND paid_at >= ? AND paid_at < ?",
		"充值", "已完成", month.AddDate(0, -1, 0), month.AddDate(0, 1, 0)).
		Select(`COALESCE(SUM(CASE WHEN paid_at >= ? AND paid_at < ? THEN amount END),0) AS today,
			COALESCE(SUM(CASE WHEN paid_at >= ? AND paid_at < ? THEN amount END),0) AS yesterday,
			COALESCE(SUM(CASE WHEN paid_at >= ? THEN amount END),0) AS this_month,
			COALESCE(SUM(CASE WHEN paid_at < ? THEN amount END),0) AS last_month`,
			day, day.AddDate(0, 0, 1), day.AddDate(0, 0, -1), day, month, month).
		Scan(&paid).Error; err != nil {
		return nil, err
	}
	stats := gin.H{"users": users, "today_bytes": traffic.Today, "yesterday_bytes": traffic.Yesterday,
		"recharge_today": paid.Today, "recharge_yesterday": paid.Yesterday,
		"recharge_month": paid.ThisMonth, "recharge_last_month": paid.LastMonth}
	for _, rank := range []struct {
		key, date string
		groups    bool
	}{
		{"user_rank_today", today, false}, {"user_rank_yesterday", yesterday, false},
		{"node_rank_today", today, true}, {"node_rank_yesterday", yesterday, true},
	} {
		rows, err := trafficRank(tx, rank.date, rank.groups)
		if err != nil {
			return nil, err
		}
		stats[rank.key] = rows
	}
	return stats, nil
}

var adminStatsQueries singleflight.Group

// 仅合并同库、同日、正在执行的管理员查询。单个浏览器断开不影响其他请求，
// 完成后不缓存。每个响应独立读取队列状态。
func loadAdminStats(ctx context.Context, tx *gorm.DB, now time.Time) (gin.H, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !lightMode() {
		return queryAdminStats(tx.WithContext(ctx), now)
	}
	key := fmt.Sprintf("%p/%s", tx, now.Format(time.DateOnly))
	result := adminStatsQueries.DoChan(key, func() (any, error) {
		queryCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return queryAdminStats(tx.WithContext(queryCtx), now)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-result:
		if r.Err != nil {
			return nil, r.Err
		}
		return maps.Clone(r.Val.(gin.H)), nil
	}
}

func handleAdminStats(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	stats, err := loadAdminStats(c.Request.Context(), db, time.Now())
	if err != nil || !panelCluster.ready() {
		fail(c, 503, "暂时无法读取统计数据，请稍后重试")
		return
	}
	stats["traffic_queue"] = queueStats()
	c.JSON(200, stats)
}

// ---------- 用户 ----------

type userReq struct {
	ProfileVersion string     `json:"profile_version"`
	AllowDevice    *bool      `json:"allow_device"`
	Username       string     `json:"username"`
	Password       string     `json:"password"`
	Admin          bool       `json:"admin"`
	Enabled        bool       `json:"enabled"`
	TrafficLimit   int64      `json:"traffic_limit"`
	MaxRules       int        `json:"max_rules"`
	GroupID        uint       `json:"group_id"`
	SpeedLimit     int64      `json:"speed_limit"`
	IPLimit        int        `json:"ip_limit"`
	ConnLimit      int        `json:"conn_limit"`
	Balance        float64    `json:"balance"`
	Note           string     `json:"note"`
	TrafficUsed    *int64     `json:"traffic_used"`
	ExpireAt       *time.Time `json:"expire_at"`
}

func (r *userReq) validate() string {
	if len(r.Note) > 4096 {
		return "备注过长"
	}
	if r.TrafficLimit < 0 || r.MaxRules < 0 || r.SpeedLimit < 0 || r.IPLimit < 0 || r.ConnLimit < 0 {
		return "限制不能为负数"
	}
	return ""
}

func handleAdminListUsers(c *gin.Context) {
	var users []User
	if dbFail(c, db.Order("id").Find(&users).Error) {
		return
	}
	rows := make([]userProfile, 0, len(users))
	for i := range users {
		rows = append(rows, userProfile{users[i], profileVersion(&users[i])})
	}
	c.JSON(200, rows)
}

// handleAdminCreateUser 新建用户。界面上只填用户名：密码随机生成并在响应里返回一次，
// 其余属性用默认值，之后再通过「编辑」修改。
func handleAdminCreateUser(c *gin.Context) {
	var req userReq
	if c.ShouldBindJSON(&req) != nil {
		fail(c, 400, "请求格式错误")
		return
	}
	generated := req.Password == ""
	if generated {
		req.Password = randHex(8)
		req.Enabled = true
	}
	if msg := validateCred(req.Username, req.Password); msg != "" {
		fail(c, 400, msg)
		return
	}
	if msg := req.validate(); msg != "" {
		fail(c, 400, msg)
		return
	}
	u := User{Username: req.Username, PasswordHash: hashPassword(req.Password), Admin: req.Admin,
		Enabled: req.Enabled, TrafficLimit: req.TrafficLimit, MaxRules: req.MaxRules, ExpireAt: req.ExpireAt,
		GroupID: req.GroupID, SpeedLimit: req.SpeedLimit, IPLimit: req.IPLimit, ConnLimit: req.ConnLimit,
		Note: req.Note}
	if req.AllowDevice != nil {
		u.AllowDevice = *req.AllowDevice
	}
	if !validCents(req.Balance) {
		fail(c, 400, "初始余额必须为非负金额，最多两位小数")
		return
	}
	err := adminWrite(c, func(tx *gorm.DB) error {
		if e := tx.Create(&u).Error; e != nil {
			return writeError{409, "创建失败，请检查用户名是否已存在"}
		}
		if req.Balance == 0 {
			return nil
		}
		if e := walletChange(tx, &u, req.Balance); e != nil {
			return e
		}
		return addOrder(tx, u.ID, "手动记账", "初始余额", req.Balance)
	})
	if writeFailed(c, err, "用户不存在") {
		return
	}
	resp := gin.H{"user": u}
	if generated {
		resp["password"] = req.Password
	}
	c.JSON(200, resp)
}

// ---------- 用户组 ----------

// 未排过序的新增记录仍保留原先的相对顺序。
func orderGroups[T any](key string, groups []T, id func(T) uint) {
	var ids []uint
	if !getKV(key, &ids) || len(ids) == 0 {
		return
	}
	rank := map[uint]int{}
	for i, n := range ids {
		rank[n] = i - len(ids)
	}
	sort.SliceStable(groups, func(i, j int) bool { return rank[id(groups[i])] < rank[id(groups[j])] })
}

func handleAdminListUserGroups(c *gin.Context) {
	groups := []UserGroup{}
	db.Order("id desc").Find(&groups)
	orderGroups("usergroup_order", groups, func(g UserGroup) uint { return g.ID })
	type row struct {
		UserGroup
		Users int64 `json:"users"`
	}
	out := make([]row, 0, len(groups))
	for _, g := range groups {
		var n int64
		db.Model(&User{}).Where("group_id = ?", g.ID).Count(&n)
		out = append(out, row{g, n})
	}
	c.JSON(200, out)
}

// handleAdminSaveUserGroup 同时处理新建 (POST) 和改名 (PUT)。新建时可以指定 ID，留空自动生成。
func handleAdminSaveUserGroup(c *gin.Context) {
	var req struct {
		ID   uint   `json:"id"`
		Name string `json:"name"`
	}
	if c.ShouldBindJSON(&req) != nil {
		fail(c, 400, "请求格式错误")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if len(req.Name) > 64 {
		fail(c, 400, "名称最多 64 个字符")
		return
	}
	if req.ID > 4294967295 {
		fail(c, 400, "请填写有效的用户组 ID")
		return
	}
	var g UserGroup
	err := adminWrite(c, func(tx *gorm.DB) error {
		if id := c.Param("id"); id != "" {
			if err := lockRow(tx).First(&g, "id=?", id).Error; err != nil {
				return err
			}
			g.Name = req.Name
			return tx.Model(&g).Update("name", req.Name).Error
		}
		if req.ID != 0 {
			var n int64
			if err := tx.Model(&UserGroup{}).Where("id=?", req.ID).Count(&n).Error; err != nil {
				return err
			}
			if n != 0 {
				return writeError{409, "这个用户组 ID 已存在"}
			}
		}
		g.ID, g.Name = req.ID, req.Name
		return tx.Create(&g).Error
	})
	if writeFailed(c, err, "用户组不存在") {
		return
	}
	c.JSON(200, g)
}

func handleAdminDeleteUserGroup(c *gin.Context) {
	var g UserGroup
	var ids []uint
	err := adminWrite(c, func(tx *gorm.DB) error {
		if err := lockRow(tx).First(&g, "id=?", c.Param("id")).Error; err != nil {
			return err
		}
		if err := lockRow(tx).Model(&User{}).Where("group_id=?", g.ID).Order("id").Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) > 0 {
			if err := tx.Where("user_id IN (?)", tx.Model(&User{}).Select("id").Where("group_id=?", g.ID)).Delete(&Session{}).Error; err != nil {
				return err
			}
			if err := tx.Model(&User{}).Where("group_id=?", g.ID).Updates(map[string]any{"group_id": 0, "api_key": "", "tg_bind_code": ""}).Error; err != nil {
				return err
			}
		}
		return tx.Delete(&g).Error
	})
	if writeFailed(c, err, "用户组不存在") {
		return
	}
	for _, id := range ids {
		revokeTerminals(id, "")
	}
	nudgeAll()
	c.JSON(200, gin.H{"ok": true})
}

// ---------- 设备组 ----------

type groupReq struct {
	Name        string  `json:"name"`
	Type        string  `json:"type"`
	Ratio       float64 `json:"ratio"`
	Note        string  `json:"note"`
	AllowGroups []uint  `json:"allow_groups"`
	// 入口
	OutLimit       string `json:"out_limit"`
	SplitOutPolicy *bool  `json:"split_out_policy"`
	ConnectAddr    string `json:"connect_addr"`
	PortRange      string `json:"port_range"`
	DirectPolicy   int    `json:"direct_policy"`
	UDPSmartBind   bool   `json:"udp_smart_bind"`
	// 出口 / 链式出口
	InLimit         string `json:"in_limit"`
	TunnelProto     string `json:"tunnel_proto"`
	OfflineDrain    int    `json:"offline_drain"`
	FailoverGroupID uint   `json:"failover_group_id"`
	Hops            []uint `json:"hops"`

	HideInStatus int `json:"hide_in_status"`
}

// apply 把通过校验的请求写入设备组（不保存）。
func (r *groupReq) apply(g *DeviceGroup) {
	g.Name, g.Ratio, g.Note, g.HideInStatus = r.Name, r.Ratio, r.Note, r.HideInStatus
	g.AllowGroups, g.AllowGroupIDs = joinIDs(r.AllowGroups), r.AllowGroups
	if g.AllowGroupIDs == nil {
		g.AllowGroupIDs = []uint{}
	}
	g.HopIDs = []uint{}
	switch g.Type {
	case GroupIn:
		if g.ID == 0 {
			g.SplitOutPolicy = true
		} else if r.SplitOutPolicy != nil {
			g.SplitOutPolicy = *r.SplitOutPolicy
		}
		g.OutLimit, g.ConnectAddr, g.PortRange = r.OutLimit, r.ConnectAddr, r.PortRange
		g.DirectPolicy, g.UDPSmartBind = r.DirectPolicy, r.UDPSmartBind
	case GroupOut:
		g.InLimit, g.TunnelProto, g.OfflineDrain, g.FailoverGroupID = r.InLimit, r.TunnelProto, r.OfflineDrain, r.FailoverGroupID
	case GroupChain:
		g.InLimit, g.Hops, g.HopIDs = r.InLimit, joinIDs(r.Hops), r.Hops
	}
}

func (r *groupReq) validate(tx *gorm.DB, self *DeviceGroup) string {
	selfID := self.ID
	if len(r.Note) > 4096 || len(r.AllowGroups) > 4096 {
		return "备注或用户组列表过长"
	}
	for _, id := range r.AllowGroups {
		if id == 0 || id > 4294967295 {
			return "请填写有效的用户组 ID"
		}
	}
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" || len(r.Name) > 64 {
		return "名称需为 1-64 个字符"
	}
	if r.Ratio < 0 || r.Ratio > 1000 {
		return "倍率需在 0-1000 之间"
	}
	if r.HideInStatus < 0 || r.HideInStatus > 2 {
		return "「在探针中隐藏」取值错误"
	}
	idList := func(s, what string) string {
		for _, p := range strings.Split(strings.ReplaceAll(s, "，", ","), ",") {
			if p = strings.TrimSpace(p); p == "" {
				continue
			}
			if n, err := strconv.ParseUint(p, 10, 32); err != nil || n == 0 {
				return what + "应为设备组 ID，多个用逗号分隔"
			}
		}
		return ""
	}
	switch r.Type {
	case GroupMonitor:
	case GroupIn:
		r.OutLimit = strings.TrimSpace(r.OutLimit)
		if _, err := parseOutLimit(r.OutLimit); err != nil {
			return err.Error()
		}
		r.PortRange = strings.TrimSpace(r.PortRange)
		if _, err := parsePortRange(r.PortRange); err != nil {
			return err.Error()
		}
		if r.DirectPolicy < 0 || r.DirectPolicy > 2 {
			return "直接转发策略取值错误"
		}
	case GroupOut:
		if msg := idList(r.InLimit, "限制入口"); msg != "" {
			return msg
		}
		switch r.TunnelProto {
		case "":
			return "请选择协议"
		case "ws", "http", "tls_simple", "direct":
		default:
			return "协议需为 ws、http、direct 或 tls_simple"
		}
		if r.OfflineDrain != 0 && (r.OfflineDrain < 20 || r.OfflineDrain > 2147483647) {
			return "负载下线至少 20 秒"
		}
		if r.FailoverGroupID != 0 {
			if r.FailoverGroupID == selfID {
				return "故障转移组不能是自己"
			}
			seen := map[uint]bool{selfID: true}
			for id := r.FailoverGroupID; id != 0; {
				if seen[id] {
					return "故障转移组不能形成循环"
				}
				seen[id] = true
				var next DeviceGroup
				if lockRow(tx).First(&next, "id=? AND type=?", id, GroupOut).Error != nil || next.OwnerID != self.OwnerID {
					return "故障转移组必须为相同所有者的出口"
				}
				id = next.FailoverGroupID
			}
		}
	case GroupChain:
		if msg := idList(r.InLimit, "限制入口"); msg != "" {
			return msg
		}
		if len(r.Hops) < 2 || len(r.Hops) > maxChainHops {
			return fmt.Sprintf("链式出口需要配置 2~%d 跳", maxChainHops)
		}
		seen := map[uint]bool{}
		for i, id := range r.Hops {
			if seen[id] {
				return "同一个出口不能在链路里出现两次"
			}
			seen[id] = true
			if lockRow(tx).First(&DeviceGroup{}, "id = ? AND type = ? AND COALESCE(owner_id,0)=0", id, GroupOut).Error != nil {
				return fmt.Sprintf("第 %d 跳必须选择一个站点出口组", i+1)
			}
		}
	default:
		return "类型需为 monitor、in、out 或 chain"
	}
	return ""
}

// groupConfig 是设备组「高级编辑」里的 JSON，都是界面表单上没有的设置。
type tunnelOptions struct {
	SNI  string   `json:"sni,omitempty"`
	ALPN []string `json:"alpn,omitempty"`
}
type groupConfig struct {
	Schedule     string         `json:"schedule,omitempty"` // 出口组的选路策略
	Protocol     string         `json:"protocol,omitempty"`
	TLS          *tunnelOptions `json:"tls,omitempty"`
	UDPOverTCP   bool           `json:"udp_over_tcp,omitempty"`
	TimeoutAlias *int           `json:"fail_timout_sec,omitempty"`
	// ---- 入口 ----
	DisableUDP *bool `json:"disable_udp,omitempty"`
	// 入站屏蔽（只对 TCP 生效，后缀匹配）
	BlockedProtocol []string `json:"blocked_protocol,omitempty"` // socks / http / tls
	BlockedHost     []string `json:"blocked_host,omitempty"`
	AllowedHost     []string `json:"allowed_host,omitempty"`
	BlockedPath     []string `json:"blocked_path,omitempty"`
	// 出口故障判定：连续失败 max_fail 次后暂停分配新连接，fail_timeout_sec 为空时自动退避
	MaxFail        int `json:"max_fail,omitempty"`
	FailTimeoutSec int `json:"fail_timeout_sec,omitempty"`
	// 连接这些出口组时优先用 IPv6。填出口组 ID；[0] 表示全部优先 IPv6，
	// [0, 1, 2] 表示全部优先 IPv6、但 1 和 2 仍用 IPv4。出口没有 IPv6 地址时回落到 IPv4
	IPv6Group []uint `json:"ipv6_group,omitempty"`
	// 反向隧道：这些出口组由出口主动连入口（出口在内网时用）。填出口组 ID，[0] 表示所有出口组。
	// 只对启动时带了 -rev-port 的入口节点生效
	ReverseGroup []uint `json:"reverse_group,omitempty"`
	// TLS 入站策略：0 不限制；1 只允许 TLS 入站规则；2 只允许管理员配置 TLS 入站
	TLSInboundPolicy int `json:"tls_inbound_policy,omitempty"`
	// 拒绝不带 SNI 的 TLS 连接（防扫描）
	TLSRejectEmptySNI bool `json:"tls_reject_empty_sni,omitempty"`

	// ---- 出口 ----
	TunnelPort *int `json:"tunnel_port,omitempty"`
	// connect_type：static 时入口固定连接 connect_address:connect_port（经 CDN、NAT 或端口映射时用）；
	// dyn_ip4 强制用节点的 IPv4；dyn_ip6 强制用节点的 IPv6（没有 IPv6 的节点不会被使用，不回落）
	ConnectType    string `json:"connect_type,omitempty"`
	ConnectAddress string `json:"connect_address,omitempty"`
	ConnectPort    int    `json:"connect_port,omitempty"`
	WS             *struct {
		Host string `json:"host,omitempty"`
		Path string `json:"path,omitempty"`
	} `json:"ws,omitempty"`
	Mux *bool `json:"mux,omitempty"` // 连接复用，默认开启
}

func (g *DeviceGroup) cfg() groupConfig {
	var c groupConfig
	if g.Config != "" {
		json.Unmarshal([]byte(g.Config), &c)
	}
	return c
}

func (c *groupConfig) validate() string {
	if !validSchedule(c.Schedule) {
		return "schedule 支持 least_load、latency、bandwidth、smart 或 global"
	}
	if c.TimeoutAlias != nil {
		if c.FailTimeoutSec != 0 && c.FailTimeoutSec != *c.TimeoutAlias {
			return "请勿填写两个不同的超时值"
		}
		c.FailTimeoutSec = *c.TimeoutAlias
		c.TimeoutAlias = nil
	}
	switch c.Protocol {
	case "", "tls", "tls_simple", "http", "ws", "direct":
	default:
		return "protocol 支持 tls、tls_simple、http、ws、direct"
	}
	if c.TLS != nil {
		if len(c.TLS.SNI) > 253 || strings.ContainsAny(c.TLS.SNI, " /\\\r\n") {
			return "TLS SNI 格式不正确"
		}
		for _, v := range c.TLS.ALPN {
			if len(v) < 1 || len(v) > 255 {
				return "ALPN 长度应为 1 到 255 字节"
			}
		}
	}
	for _, p := range c.BlockedProtocol {
		if p != "socks" && p != "http" && p != "tls" {
			return "blocked_protocol 只能包含 socks、http、tls"
		}
	}
	if len(c.AllowedHost) > 0 && len(c.BlockedHost)+len(c.BlockedProtocol)+len(c.BlockedPath) > 0 {
		return "allowed_host（白名单）不能和其他屏蔽选项同时使用"
	}
	if c.TLSInboundPolicy < 0 || c.TLSInboundPolicy > 2 {
		return "tls_inbound_policy 取值为 0、1 或 2"
	}
	if c.MaxFail < 0 || c.FailTimeoutSec < 0 || c.FailTimeoutSec > 86400 {
		return "max_fail 不能为负数，fail_timeout_sec 需在 0 到 86400 秒之间"
	}
	if c.TunnelPort != nil && (*c.TunnelPort < 1 || *c.TunnelPort > 65535) {
		return "tunnel_port 需在 1-65535 之间"
	}
	switch c.ConnectType {
	case "":
	case "dyn_ip4", "dyn_ip6":
	case "static":
		if c.ConnectAddress == "" {
			return "connect_type 为 static 时需要填写 connect_address"
		}
		if c.ConnectPort < 0 || c.ConnectPort > 65535 {
			return "connect_port 需在 1-65535 之间"
		}
	default:
		return "connect_type 可取 static、dyn_ip4、dyn_ip6（留空表示默认）"
	}
	return ""
}

// handleAdminGroupConfig 保存「高级编辑」的 JSON。
func handleAdminGroupConfig(c *gin.Context) {
	var g DeviceGroup
	if db.First(&g, "id = ?", c.Param("id")).Error != nil {
		fail(c, 404, "设备组不存在")
		return
	}
	before := groupVersion(g)
	if v := c.Query("v"); v != "" && v != before {
		fail(c, 409, "设备组已变更，请刷新后重试")
		return
	}
	var cfg groupConfig
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 128<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
		fail(c, 400, "设置格式错误、字段未知或超过 128 KiB")
		return
	}
	if msg := cfg.validate(); msg != "" {
		fail(c, 400, msg)
		return
	}
	if g.Type != GroupOut && cfg.Schedule != "" {
		fail(c, 400, "仅出口组支持调度策略")
		return
	}
	if g.Type == GroupIn {
		g.BlockUDP = cfg.DisableUDP != nil && *cfg.DisableUDP
	}
	if g.Type == GroupIn && (cfg.Protocol == "http" || cfg.Protocol == "ws" || cfg.Protocol == "direct") {
		fail(c, 400, "反向隧道目前仅支持 TLS")
		return
	}
	if g.Type == GroupOut && cfg.Protocol != "" {
		g.TunnelProto = cfg.Protocol
		if g.TunnelProto == "tls" {
			g.TunnelProto = "tls_simple"
		}
		cfg.Protocol = ""
	}
	if g.Type == GroupOut && cfg.TunnelPort != nil {
		g.TunnelPort = *cfg.TunnelPort
	}
	raw, _ := json.Marshal(cfg)
	g.Config = string(raw)
	err := sessionTransaction(c, func(tx *gorm.DB) error {
		var locked DeviceGroup
		if e := lockRow(tx).First(&locked, g.ID).Error; e != nil {
			return e
		}
		if before != groupVersion(locked) {
			return writeError{409, "设备组已变更，请刷新后重试"}
		}
		if e := tx.Model(&locked).Select("Config", "BlockUDP", "TunnelPort", "TunnelProto").Updates(&g).Error; e != nil {
			return e
		}
		return tx.First(&g, g.ID).Error
	})
	if writeFailed(c, err, "设备组不存在") {
		return
	}
	nudgeAll()
	c.JSON(200, g)
}

type groupPublic struct {
	BlockedProtocol  []string `json:"blocked_protocol,omitempty"`
	BlockedHost      []string `json:"blocked_host,omitempty"`
	AllowedHost      []string `json:"allowed_host,omitempty"`
	BlockedPath      []string `json:"blocked_path,omitempty"`
	TLSInboundPolicy int      `json:"tls_inbound_policy,omitempty"`
	ID               uint     `json:"id"`
	Name             string   `json:"name"`
	Type             string   `json:"type"`
	Ratio            float64  `json:"ratio"`
	Online           int      `json:"online"`
	// 仅入口组
	DirectPolicy   int    `json:"direct_policy"`
	Personal       bool   `json:"personal"`
	SplitOutPolicy bool   `json:"split_out_policy"`
	NoPersonal     bool   `json:"no_personal"`
	AllowedOut     []uint `json:"allowed_out"` // 空表示不限
	BlockUDP       bool   `json:"block_udp"`
	ConnectAddr    string `json:"connect_addr"`
	PortRange      string `json:"port_range"`
	// 仅出口 / 链式出口
	AllowedIn []uint `json:"allowed_in"` // 空表示不限
	Hops      int    `json:"hops"`       // 链式出口的跳数
}

func onlineCounts() map[uint]int {
	var nodes []Node
	db.Find(&nodes)
	m := map[uint]int{}
	for i := range nodes {
		if nodes[i].online() {
			m[nodes[i].GroupID]++
		}
	}
	return m
}

// handleListGroupsPublic 给普通用户选择设备组用，不含对接密钥。
func handleListGroupsPublic(c *gin.Context) {
	var groups []DeviceGroup
	db.Order("id").Find(&groups)
	orderGroups("device_order", groups, func(g DeviceGroup) uint { return g.ID })
	on := onlineCounts()
	out := make([]groupPublic, 0, len(groups))
	byID := map[uint]*DeviceGroup{}
	for i := range groups {
		byID[groups[i].ID] = &groups[i]
	}
	u := me(c)
	for _, g := range groups {
		if g.Type == GroupMonitor || !groupAllowsUser(&g, u) {
			continue
		}
		lim, _ := parseOutLimit(g.OutLimit)
		if lim.IDs == nil {
			lim.IDs = []uint{}
		}
		dp := g.DirectPolicy
		if !g.SplitOutPolicy && lim.NoPersonal {
			dp = 0
		}
		online := on[g.ID]
		if g.Type == GroupChain {
			path := outPath(&g, func(id uint) *DeviceGroup { return byID[id] })
			if len(path) == 0 {
				continue
			}
			permitted := true
			for _, hop := range path {
				if !groupAllowsUser(hop, u) {
					permitted = false
					break
				}
			}
			if !permitted {
				continue
			}
			online = on[path[0].ID]
		}
		policy := g.cfg()
		out = append(out, groupPublic{BlockedProtocol: policy.BlockedProtocol, BlockedHost: policy.BlockedHost, AllowedHost: policy.AllowedHost, BlockedPath: policy.BlockedPath, TLSInboundPolicy: policy.TLSInboundPolicy, ID: g.ID, Name: g.Name, Type: g.Type, Ratio: g.Ratio, Online: online,
			DirectPolicy: dp, SplitOutPolicy: g.SplitOutPolicy, NoPersonal: lim.NoPersonal, Personal: g.OwnerID != 0, AllowedOut: lim.IDs, BlockUDP: g.BlockUDP, ConnectAddr: g.ConnectAddr,
			PortRange: g.PortRange, AllowedIn: parseIDs(g.InLimit), Hops: len(parseIDs(g.Hops))})
	}
	c.JSON(200, out)
}

func handleAdminListGroups(c *gin.Context) {
	var groups []DeviceGroup
	db.Order("id desc").Find(&groups)
	orderGroups("device_order", groups, func(g DeviceGroup) uint { return g.ID })
	on := onlineCounts()
	type row struct {
		DeviceGroup
		Online  int    `json:"online"`
		Version string `json:"group_version"`
	}
	out := make([]row, 0, len(groups))
	for _, g := range groups {
		out = append(out, row{g, on[g.ID], groupVersion(g)})
	}
	c.JSON(200, out)
}

// handleAdminResetGroupToken 重置对接密钥，已对接的节点需要用新密钥重新对接。
func handleAdminResetGroupToken(c *gin.Context) {
	var g DeviceGroup
	if db.First(&g, "id = ?", c.Param("id")).Error != nil {
		fail(c, 404, "设备组不存在")
		return
	}
	if writeFailed(c, resetSessionCredentials(c, &g), "设备组不存在或凭据已变更") {
		return
	}
	kickGroup(g.ID)
	nudgeAll()
	c.JSON(200, g)
}

// ---------- 节点 ----------

func handleAdminListNodes(c *gin.Context) {
	var nodes []Node
	db.Order("group_id, id").Find(&nodes)
	type row struct {
		Node
		Online   bool            `json:"online"`
		Status   json.RawMessage `json:"status"`   // 探针数据，节点原样上报
		Terminal bool            `json:"terminal"` // 节点是否开启了在线终端且长连接在线
	}
	out := make([]row, 0, len(nodes))
	for _, n := range nodes {
		lv := getLive(n.ID)
		r := row{n, n.online(), lv.Status, lv.Terminal && nodeConnected(n.ID)}
		if !r.Online || len(r.Status) == 0 {
			r.Status = json.RawMessage("null")
		}
		out = append(out, r)
	}
	c.JSON(200, out)
}

func handleAdminDeleteNode(c *gin.Context) {
	var n Node
	err := adminWrite(c, func(tx *gorm.DB) error {
		if err := withoutPendingUninstall(lockRow(tx).Where("id=?", c.Param("id"))).First(&n).Error; err != nil {
			return err
		}
		return removeRegistration(tx, &n)
	})
	if writeFailed(c, err, "节点不存在或正在卸载") {
		return
	}
	disconnectNode(n.ID)
	nudgeAll()
	c.JSON(200, gin.H{"ok": true})
}

// handleAdminDeleteOfflineNodes 在删除时用探针页的在线时限检查最后心跳。
func handleAdminDeleteOfflineNodes(c *gin.Context) {
	var req struct {
		ID  uint `json:"id"`
		All bool `json:"all"`
	}
	if c.ShouldBindJSON(&req) != nil || (req.ID == 0 && !req.All) || (req.ID != 0 && req.All) {
		fail(c, 400, "请选择一个节点或所有离线节点")
		return
	}
	var deleted int64
	err := adminWrite(c, func(tx *gorm.DB) error {
		var err error
		deleted, err = pruneNodeRows(tx, time.Now().Add(-nodeOnlineWindow), 0, req.ID)
		return err
	})
	if writeFailed(c, err, "节点不存在") {
		return
	}
	if !req.All && deleted == 0 {
		fail(c, 409, "节点已恢复在线、已被删除或正在卸载")
		return
	}
	if deleted > 0 {
		nudgeAll()
	}
	c.JSON(200, gin.H{"deleted": deleted})
}

// handleAdminNodeWeight 设置出口节点的负载均衡权重。0 表示恢复默认（节点启动参数 -weight，没有则为 1）。
func handleAdminNodeWeight(c *gin.Context) {
	var req struct {
		Weight *int `json:"weight"`
	}
	if c.ShouldBindJSON(&req) != nil || req.Weight == nil || *req.Weight < 0 || *req.Weight > 10000 {
		fail(c, 400, "权重应为 0 到 10000 的整数")
		return
	}
	n, ok := updateProbeNode(c, "panel_weight", *req.Weight)
	if !ok {
		return
	}
	nudgeAll()
	n.PanelWeight = *req.Weight
	c.JSON(200, gin.H{"ok": true, "weight": n.weight()})
}

// handleAdminNodeNote 设置节点的备注。
func handleAdminNodeNote(c *gin.Context) {
	var req struct {
		Note *string `json:"note"`
	}
	if c.ShouldBindJSON(&req) != nil || req.Note == nil {
		fail(c, 400, "请求格式错误")
		return
	}
	note := strings.TrimSpace(*req.Note)
	if len([]rune(note)) > 80 {
		fail(c, 400, "备注最多 80 个字")
		return
	}
	if _, ok := updateProbeNode(c, "note", note); !ok {
		return
	}
	c.JSON(200, gin.H{"ok": true, "note": note})
}

// handleAdminResetGroupTraffic 清空选中设备组的已用流量统计。
func handleAdminResetGroupTraffic(c *gin.Context) {
	var req struct {
		IDs []uint `json:"ids"`
	}
	if c.ShouldBindJSON(&req) != nil || len(req.IDs) == 0 || len(req.IDs) > 4096 {
		fail(c, 400, "请求格式错误")
		return
	}
	err := adminWrite(c, func(tx *gorm.DB) error {
		return tx.Model(&DeviceGroup{}).Where("id IN ?", req.IDs).Update("traffic_used", 0).Error
	})
	if writeFailed(c, err, "设备组不存在") {
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

// freeTunnelPort 给新的出口组挑一个隧道端口：随机，避开其他设备组已经用了的，
// 也避开系统给出站连接临时分配的端口范围（Linux 默认 32768 起）。
func freeTunnelPort(tx *gorm.DB) (int, error) {
	var used []int
	if err := tx.Model(&DeviceGroup{}).Where("tunnel_port > 0").Pluck("tunnel_port", &used).Error; err != nil {
		return 0, err
	}
	taken := map[int]bool{}
	for _, p := range used {
		taken[p] = true
	}
	start := rand.IntN(22000)
	for i := 0; i < 22000; i++ {
		if p := 10000 + (start+i)%22000; !taken[p] {
			return p, nil
		}
	}
	return 0, writeError{409, "没有可分配的隧道端口"}
}

// handleAdminSetGroupCat 把选中的设备组放进某个分组（0 表示未分组）。分组列表保存在设置项 dg_cats 里。
func handleAdminSetGroupCat(c *gin.Context) {
	var req struct {
		IDs []uint `json:"ids"`
		Cat uint   `json:"cat"`
	}
	if c.ShouldBindJSON(&req) != nil || len(req.IDs) == 0 || len(req.IDs) > 4096 {
		fail(c, 400, "请求格式错误")
		return
	}
	err := adminWrite(c, func(tx *gorm.DB) error {
		return tx.Model(&DeviceGroup{}).Where("id IN ?", req.IDs).Update("cat_id", req.Cat).Error
	})
	if writeFailed(c, err, "设备组不存在") {
		return
	}
	c.JSON(200, gin.H{"ok": true})
}
