package main

import (
	"encoding/json"
	"errors"
	"gorm.io/gorm"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// 用 var 而不是 const：测试在线升级时可以用 -ldflags "-X main.panelVersion=..." 构建一个"旧版本"
var panelVersion = "1.0.4"

// nodeVersion 是内嵌的节点端安装包的版本，升级计划只允许安装更高版本。
var nodeVersion = "1.0.4"

// ---------- KV：站点设置、支付通道、套餐、兑换码、推送设置 ----------

var kvKeys = map[string]bool{"site": true, "pay": true, "plans": true, "redeem": true, "invite": true, "push": true, "dg_cats": true, "device_order": true, "usergroup_order": true}

func getKV(key string, into any) bool {
	var kv KV
	if db.Where(&KV{Key: key}).First(&kv).Error != nil {
		return false
	}
	return json.Unmarshal([]byte(kv.Value), into) == nil
}

func handleAdminGetKV(c *gin.Context) {
	if !kvKeys[c.Param("key")] {
		fail(c, 404, "未知的设置项")
		return
	}
	var kv KV
	err := db.Where(&KV{Key: c.Param("key")}).First(&kv).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.Header("ETag", settingTag(""))
		c.Data(200, "application/json", []byte("null"))
		return
	}
	if dbFail(c, err) {
		return
	}
	c.Header("ETag", settingTag(kv.Value))
	c.Data(200, "application/json", []byte(kv.Value))
}

func handleAdminPutKV(c *gin.Context) {
	key := c.Param("key")
	if !kvKeys[key] {
		fail(c, 404, "未知的设置项")
		return
	}
	if key == "push" {
		handleAdminSavePush(c)
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, (1<<20)+1))
	if err != nil || len(body) > 1<<20 || !json.Valid(body) || !validSetting(key, body) {
		fail(c, 400, "设置格式、金额、重复项或取值有误")
		return
	}
	if key == "site" {
		var cfg siteSettings
		if json.Unmarshal(body, &cfg) != nil || !validNodeMirrors(cfg.NodeMirrors, cfg.NodeOverseas) {
			fail(c, 400, "请检查站点设置。节点镜像最多 6 个，海外主线路 1 个。请使用不含凭据、路径和参数的 HTTPS 地址")
			return
		}
	}
	if key == "device_order" || key == "usergroup_order" {
		var order []uint
		if json.Unmarshal(body, &order) != nil {
			fail(c, 400, "排序需为 ID 列表")
			return
		}
	}
	if key == "device_order" || key == "usergroup_order" {
		err = db.Save(&KV{Key: key, Value: string(body)}).Error
	} else {
		err = adminWrite(c, func(tx *gorm.DB) error { return saveSetting(tx, key, c.GetHeader("If-Match"), string(body)) })
	}
	if errors.Is(err, errSettingConflict) {
		fail(c, 409, err.Error())
		return
	}
	if writeFailed(c, err, "设置已失效") {
		return
	}
	c.Header("ETag", settingTag(string(body)))
	c.JSON(200, gin.H{"ok": true})
}

func saveKV(key string, v any) {
	raw, _ := json.Marshal(v)
	db.Save(&KV{Key: key, Value: string(raw)})
}

// siteSettings 是「站点设置 - 基本」和公告。
type siteSettings struct {
	PublicOnly        bool   `json:"public_only"`
	NodeMirrors       string `json:"node_mirrors"`
	NodeOverseas      string `json:"node_overseas"`
	AllowLookingGlass bool   `json:"allow_looking_glass"`
	CaptchaPolicy     int    `json:"register_captcha_policy"`
	ThemePolicy       int    `json:"theme_policy"`
	Landscape         string `json:"bg_landscape"`
	Portrait          string `json:"bg_portrait"`
	Title             string `json:"title"`
	AllowRegister     *bool  `json:"allow_register"`
	Notice            string `json:"notice"`
	DiagnoseHideIP    int    `json:"diagnose_hide_ip"`
	// 允许用户自带出口（单端隧道）
	AllowUserEgress bool `json:"allow_user_egress"`
	// 邀请注册策略：0 无限制，1 不允许邀请注册，2 仅开放邀请注册
	RegisterPolicy int `json:"register_policy"`
}

// Only the browser and node use these public origins. The panel never fetches
// operator-supplied links, and private proxy URLs do not belong in site settings.
func validNodeMirrors(raw, overseas string) bool {
	mirrors := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' || r == '，' })
	if len(mirrors) > 6 || len(raw) > 2048 || len(overseas) > 300 {
		return false
	}
	if strings.TrimSpace(overseas) != "" {
		mirrors = append(mirrors, overseas)
	}
	for _, item := range mirrors {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		u, err := url.Parse(item)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
			(u.Path != "" && u.Path != "/") || strings.ContainsAny(item, "@?#,，%") || strings.HasSuffix(u.Host, ":") {
			return false
		}
		if u.Port() != "" {
			port, err := strconv.ParseUint(u.Port(), 10, 16)
			if err != nil || port == 0 {
				return false
			}
		}
	}
	return true
}

func loadSite() siteSettings {
	var s siteSettings
	getKV("site", &s)
	if s.Title == "" {
		s.Title = "转发面板"
	}
	return s
}

// registerAllowed：启动参数 -allow-register=false 是总开关，其次看站点设置。
func registerAllowed() bool {
	if !allowRegister {
		return false
	}
	s := loadSite()
	return s.AllowRegister == nil || *s.AllowRegister
}

func handleSite(c *gin.Context) {
	s := loadSite()
	c.JSON(200, gin.H{"node_base_url": installOrigin(), "node_mirrors": s.NodeMirrors, "node_overseas": s.NodeOverseas, "title": s.Title, "allow_register": registerAllowed(), "notice": s.Notice,
		"register_captcha_policy": s.CaptchaPolicy, "theme_policy": s.ThemePolicy, "bg_landscape": s.Landscape, "bg_portrait": s.Portrait,
		"allow_looking_glass": s.AllowLookingGlass, "allow_user_egress": s.AllowUserEgress, "register_policy": s.RegisterPolicy,
		"tg_enabled": loadPush().TGEnabled, "version": panelVersion, "node_version": nodeVersion, "diagnose_hide_ip": s.DiagnoseHideIP})
}

// handleShop 返回商城页需要的数据：未隐藏的套餐、已启用的支付通道名称、最小充值金额。
func handleShop(c *gin.Context) {
	u := me(c)
	shown := []plan{}
	var mine *plan
	for _, p := range loadPlans() {
		if p.ID == u.PlanID {
			pp := p
			mine = &pp
		}
		if !p.Hidden {
			shown = append(shown, p)
		}
	}
	var pay struct {
		MinRecharge float64 `json:"min_recharge"`
		Channels    []struct {
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		} `json:"channels"`
	}
	pay.MinRecharge = 10
	getKV("pay", &pay)
	names := []string{}
	for _, ch := range pay.Channels {
		if ch.Enabled {
			names = append(names, ch.Name)
		}
	}
	// my_plan 是用户当前的套餐（即使已被隐藏），用来显示名称和续费价格
	c.JSON(200, gin.H{"plans": shown, "channels": names, "min_recharge": pay.MinRecharge, "my_plan": mine})
}

func handleAutoRenew(c *gin.Context) {
	var req struct {
		On bool `json:"on"`
	}
	if c.ShouldBindJSON(&req) != nil {
		fail(c, 400, "请求格式错误")
		return
	}
	if dbFail(c, db.Model(me(c)).Update("auto_renew", req.On).Error) {
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

// ---------- 节点状态页 ----------

// nodeRow 是探针页（以及探针开放接口）里的一个节点。
type nodeRow struct {
	UninstallEnabled bool            `json:"uninstall_enabled,omitempty"`
	RestartEnabled   bool            `json:"restart_enabled,omitempty"`
	UpgradeEnabled   bool            `json:"upgrade_enabled,omitempty"`
	HotBlock         string          `json:"hot_block,omitempty"`
	CapacityMbps     int             `json:"capacity_mbps,omitempty"`
	Ports            map[string]int  `json:"ports,omitempty"`
	ID               uint            `json:"id"`
	Name             string          `json:"name"`
	Note             string          `json:"note"` // 管理员给这台机器写的备注
	IP               string          `json:"ip"`
	IP6              string          `json:"ip6"`
	HasIPv6          bool            `json:"has_ipv6"`
	Version          string          `json:"version"`
	Conns            int             `json:"conns"`     // TCP 连接数 + UDP 会话数
	ConnsTCP         int             `json:"conns_tcp"` // TCP 连接数
	ConnsUDP         int             `json:"conns_udp"` // UDP 会话数
	Weight           int             `json:"weight"`    // 出口节点实际生效的权重
	Online           bool            `json:"online"`
	Terminal         bool            `json:"terminal"`
	ControlConnected bool            `json:"control_connected,omitempty"`
	LastSeen         time.Time       `json:"last_seen"`
	LastSync         *time.Time      `json:"last_sync,omitempty"`
	Status           json.RawMessage `json:"status"`
	ServiceName      string          `json:"service_name,omitempty"`
	ServerIP         string          `json:"server_ip,omitempty"`
	Uninstalling     bool            `json:"uninstalling,omitempty"`
	UninstallError   string          `json:"uninstall_error,omitempty"`
}

func statusRow(n *Node, admin bool) nodeRow {
	lv := getLive(n.ID)
	nr := nodeRow{ID: n.ID, Name: n.Name, Note: n.Note, IP: n.host(), IP6: n.IP6, Version: n.Version, Conns: n.Conns, ConnsTCP: n.Conns - n.ConnsUDP, ConnsUDP: n.ConnsUDP, Weight: n.weight(),
		Online: n.online(), LastSeen: n.LastSeen, HasIPv6: n.IP6 != "", Status: lv.Status}
	// WebSocket 心跳会刷新 LastSeen，只有完整同步才更新探针。
	if !lv.lastSync.IsZero() {
		nr.LastSync = &lv.lastSync
	}
	if admin {
		nr.CapacityMbps = n.CapacityMbps
	}
	if admin && nr.Online {
		nr.Ports = map[string]int{}
		for name, p := range map[string]int{"direct": n.DirectPort, "ws": n.WSPort, "tls": n.TLSPort, "udp": n.UDPPort, "reverse": n.RevPort} {
			if p > 0 {
				nr.Ports[name] = p
			}
		}
	}
	if !nr.Online || len(nr.Status) == 0 {
		nr.Status = json.RawMessage("null")
	}
	if !admin {
		nr.Note = ""
		var publicStats struct {
			historyStats
			Platform  string   `json:"platform,omitempty"`
			CPUs      int      `json:"cpus"`
			CPUModel  string   `json:"cpu_model,omitempty"`
			Load      *float64 `json:"load,omitempty"`
			Load5     *float64 `json:"load5,omitempty"`
			Load15    *float64 `json:"load15,omitempty"`
			Processes int      `json:"process_count,omitempty"`
			SwapUsed  *uint64  `json:"swap_used,omitempty"`
			SwapTotal uint64   `json:"swap_total,omitempty"`
			BootTime  int64    `json:"boot_time,omitempty"`
			Uptime    *int64   `json:"uptime,omitempty"`
			RXTotal   *uint64  `json:"net_rx_total,omitempty"`
			TXTotal   *uint64  `json:"net_tx_total,omitempty"`
			SyncMS    float64  `json:"panel_sync_ms,omitempty"`
		}
		if len(nr.Status) > 0 && string(nr.Status) != "null" && json.Unmarshal(nr.Status, &publicStats) == nil {
			nr.Status, _ = json.Marshal(publicStats)
		} else {
			nr.Status = json.RawMessage("null")
		}
		nr.IP, nr.IP6 = "", "" // 节点地址只给管理员看
	} else if nc := getNodeConnection(n.ID); nr.Online && nc != nil {
		nr.ControlConnected = true
		nr.Terminal = lv.Terminal
		if o := nc.service.snapshot(); o.fresh(time.Now().Unix()) {
			nr.RestartEnabled, nr.UpgradeEnabled, nr.HotBlock = o.RestartEnabled, o.UpgradeEnabled, o.HotBlock
			nr.UninstallEnabled = o.UninstallEnabled && nc.serviceName != ""
		}
		if !nr.UninstallEnabled {
			return nr
		}
		nr.ServiceName, nr.ServerIP = nc.serviceName, n.IP
	}
	return nr
}

// handleStatus 按设备组列出节点和探针数据。设备组可以设置对非管理员或对所有人隐藏。
func handleStatus(c *gin.Context) {
	u := me(c)
	var groups []DeviceGroup
	db.Order("id desc").Find(&groups)
	orderGroups("device_order", groups, func(g DeviceGroup) uint { return g.ID })
	var nodes []Node
	db.Order("id").Find(&nodes)
	jobs := map[uint]NodeUninstall{}
	if u.Admin {
		var uninstallJobs []NodeUninstall
		db.Select("node_id", "state", "message", "expires_at").Where("state IN ?", []string{"pending", "failed"}).Find(&uninstallJobs)
		for _, job := range uninstallJobs {
			jobs[job.NodeID] = job
		}
	}
	type groupRow struct {
		ID    uint      `json:"id"`
		Name  string    `json:"name"`
		Type  string    `json:"type"`
		Nodes []nodeRow `json:"nodes"`
	}
	out := []groupRow{}
	for _, g := range groups {
		if !statusVisible(&g, u) {
			continue
		}
		row := groupRow{ID: g.ID, Name: g.Name, Type: g.Type, Nodes: []nodeRow{}}
		for _, n := range nodes {
			if n.GroupID != g.ID {
				continue
			}
			nr := statusRow(&n, u.Admin)
			switch job := jobs[n.ID]; job.State {
			case "pending":
				nr.Uninstalling = time.Now().Before(job.ExpiresAt)
				if !nr.Uninstalling {
					nr.UninstallError = "没有收到卸载结果，请在节点服务器上核实"
				}
			case "failed":
				nr.UninstallError = job.Message
			}
			row.Nodes = append(row.Nodes, nr)
		}
		if len(row.Nodes) > 0 {
			out = append(out, row)
		}
	}
	c.JSON(200, out)
}

// ---------- 用户自带出口（单端隧道） ----------
//
// 站点开启后，用户可以建自己的出口设备组、把自己的机器对接上来。这种出口只有本人能用，倍率为 0。

const maxUserEgress = 5
