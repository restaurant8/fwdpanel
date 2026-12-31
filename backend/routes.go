package main

import (
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
)

const maxRouteMetrics = 128

func validSchedule(mode string) bool {
	switch mode {
	case "", "least_load", "latency", "bandwidth", "smart", "global":
		return true
	}
	return false
}
func scheduleOrDefault(mode string) string {
	if mode == "" || !validSchedule(mode) {
		return "least_load"
	}
	return mode
}

// 只接收数值与有限状态。组名、设备名、权重和容量由服务端补全。
// 不在普通用户的探针、开放接口或原始 status 字段中附带路由拓扑。
type routeMetric struct {
	OpsPct              int     `json:"ops_pct,omitempty"`
	GroupID             uint    `json:"group_id"`
	NodeID              uint    `json:"node_id"`
	Transport           string  `json:"transport"`
	State               string  `json:"state"`
	Schedule            string  `json:"schedule"`
	LatencyMS           float64 `json:"latency_ms"`
	JitterMS            float64 `json:"jitter_ms"`
	FailurePct          float64 `json:"failure_pct"`
	LossPct             float64 `json:"loss_pct"`
	LossSamples         int     `json:"loss_samples"`
	Score               int     `json:"score"`
	Samples             int     `json:"samples"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	Active              int     `json:"active"`
	RateBPS             int64   `json:"rate_bps"`
	CapacityMbps        int     `json:"capacity_mbps"`
	Selected            uint64  `json:"selected"`
	LastCheck           int64   `json:"last_check"`
	RetryAt             int64   `json:"retry_at"`
	Backup              bool    `json:"backup"`
	Weight              int     `json:"weight"`
}

type routeID struct {
	group, node uint
	udp, backup bool
}

type routeSpec struct {
	schedule         string
	weight, capacity int
}

type routeLive struct {
	opsCapable    bool
	globalCapable bool
	// 下发给本节点的全局调度规则，索引 0 为主组，1 为备用。
	globalRules       map[uint][2]uint
	allowed           map[routeID]routeSpec
	metrics           []routeMetric
	updated           time.Time
	active, truncated bool
}

// 线路白名单只从本轮确实下发的路由生成。组配置改变时自动撤销旧的上报范围。
func newRouteLive(req *syncReq, resp *syncResp) *routeLive {
	if !req.RouteReport {
		return nil
	}
	l := &routeLive{allowed: map[routeID]routeSpec{}, active: req.ActiveChecks, globalCapable: req.GlobalCapable, opsCapable: req.OpsCapable}
	if l.globalCapable {
		l.globalRules = map[uint][2]uint{}
	}
	seen := map[*syncOut]bool{}
	for i := range resp.Rules {
		rule := &resp.Rules[i]
		for _, root := range []*syncOut{rule.Out, rule.Next} {
			if l.globalCapable && root != nil {
				var ids [2]uint
				if !root.Reverse && root.Schedule == "global" {
					ids[0] = root.GroupID
				}
				if fb := root.Fallback; fb != nil && !fb.Reverse && fb.Schedule == "global" {
					ids[1] = fb.GroupID
				}
				if ids != [2]uint{} {
					l.globalRules[rule.ID] = ids
				}
			}
			for out := root; out != nil && !seen[out]; out = out.Fallback {
				seen[out] = true
				if out.Reverse {
					continue
				}
				for j, id := range out.NodeIDs {
					if j >= len(out.Addrs) {
						break
					}
					spec := routeSpec{schedule: scheduleOrDefault(out.Schedule), weight: 1}
					if j < len(out.Weights) {
						spec.weight = max(1, out.Weights[j])
					}
					if j < len(out.CapacityMbps) {
						spec.capacity = out.CapacityMbps[j]
					}
					key := routeID{group: out.GroupID, node: id, backup: out != root}
					l.allowed[key] = spec
					if j < len(out.UDPAddrs) && out.UDPAddrs[j] != "" {
						key.udp = true
						l.allowed[key] = spec
					}
				}
			}
		}
	}
	return l.snapshot(req.Routes, req.Truncated, time.Now())
}

// 新快照与读者已持有的快照互不修改。异常指标不影响业务配置同步。
func (l *routeLive) snapshot(in []routeMetric, truncated bool, now time.Time) *routeLive {
	next := *l
	next.updated = now
	next.truncated = truncated || len(in) > maxRouteMetrics
	next.metrics = make([]routeMetric, 0, min(len(in), maxRouteMetrics))
	seen := map[routeID]bool{}
	for _, m := range in[:min(len(in), maxRouteMetrics)] {
		if m.Transport != "tcp" && m.Transport != "udp" {
			continue
		}
		key := routeID{m.GroupID, m.NodeID, m.Transport == "udp", m.Backup}
		spec, ok := l.allowed[key]
		if !ok || seen[key] {
			continue
		}
		switch m.State {
		case "unknown", "healthy", "degraded", "down", "recovering":
		default:
			continue
		}
		if m.LossPct < 0 || m.LossPct > 100 || m.LossSamples < 0 || m.LossSamples > 20 || m.Samples > 20 {
			continue
		}
		if m.Transport != "udp" || m.LossSamples == 0 {
			m.LossPct, m.LossSamples = 0, 0
		}
		if m.Score < 0 || m.Score > 100 || m.Samples < 0 || m.FailurePct < 0 || m.FailurePct > 100 || m.Active < 0 || m.Active > maxReportedActive || m.ConsecutiveFailures < 0 || m.RateBPS < 0 || m.RateBPS > maxReportedRate || m.LatencyMS < 0 || m.LatencyMS > 600000 || m.JitterMS < 0 || m.JitterMS > 600000 {
			continue
		}
		if !l.opsCapable || spec.schedule != "global" || m.OpsPct < 0 || m.OpsPct > 100 {
			m.OpsPct = 0
		}
		m.Schedule, m.Weight, m.CapacityMbps = spec.schedule, spec.weight, spec.capacity
		m.LastCheck = min(max(m.LastCheck, 0), now.Unix())
		m.RetryAt = min(max(m.RetryAt, 0), now.Add(24*time.Hour).Unix())
		seen[key] = true
		next.metrics = append(next.metrics, m)
	}
	return &next
}

// 5 秒一次的增量状态走已有控制连接，不为刷新页面重新查库和下发全部规则。
func updateRouteLive(id uint, rows []routeMetric, truncated bool) *routeLive {
	current := getLive(id).Routes
	if current == nil {
		return nil
	}
	now := time.Now()
	if now.Sub(current.updated) < time.Second {
		return nil
	}
	next := current.snapshot(rows, truncated, now)
	liveMu.Lock()
	defer liveMu.Unlock()
	l, ok := live[id]
	if ok && l.Routes == current {
		l.Routes = next
		live[id] = l
		return next
	}
	return nil
}

type routeRow struct {
	routeMetric
	GroupName string `json:"group_name"`
	NodeName  string `json:"node_name"`
}
type routeSource struct {
	ID           uint       `json:"id"`
	Name         string     `json:"name"`
	GroupID      uint       `json:"group_id"`
	GroupName    string     `json:"group_name"`
	Online       bool       `json:"online"`
	Version      string     `json:"version"`
	UpdatedAt    int64      `json:"updated_at"`
	Reporting    bool       `json:"reporting"`
	ActiveChecks bool       `json:"active_checks"`
	Truncated    bool       `json:"truncated"`
	Routes       []routeRow `json:"routes"`
}

func handleAdminRoutes(c *gin.Context) {
	u := me(c)
	if !u.Admin {
		fail(c, http.StatusForbidden, "需要管理员权限")
		return
	}
	var allGroups []DeviceGroup
	var allNodes []Node
	if dbFail(c, db.Select("id", "name", "type", "hide_in_status").Find(&allGroups).Error) ||
		dbFail(c, db.Select("id", "name", "group_id", "version", "last_seen").Order("id").Find(&allNodes).Error) {
		return
	}
	groups := map[uint]DeviceGroup{}
	for _, g := range allGroups {
		if statusVisible(&g, u) {
			groups[g.ID] = g
		}
	}
	nodes := map[uint]Node{}
	for _, n := range allNodes {
		nodes[n.ID] = n
	}
	rows := []routeSource{}
	for _, n := range allNodes {
		g, ok := groups[n.GroupID]
		if !ok {
			continue
		}
		live := getLive(n.ID).Routes
		// 主入口都列出。仅当出口承担链式转发时，才把它作为另一条线路的上游。
		if g.Type != GroupIn && !(g.Type == GroupOut && live != nil && len(live.allowed) > 0) {
			continue
		}
		r := routeSource{ID: n.ID, Name: n.Name, GroupID: n.GroupID, GroupName: g.Name, Version: n.Version, Online: n.online(), Routes: []routeRow{}}
		if live != nil {
			r.Reporting, r.ActiveChecks, r.UpdatedAt, r.Truncated = true, live.active, live.updated.Unix(), live.truncated
			for _, m := range live.metrics {
				group, found := groups[m.GroupID]
				if !found || group.Type != GroupOut {
					continue
				}
				name := "固定地址"
				if m.NodeID != 0 {
					target, exists := nodes[m.NodeID]
					if !exists || target.GroupID != m.GroupID {
						continue
					}
					name = target.Name
				}
				r.Routes = append(r.Routes, routeRow{m, group.Name, name})
			}
			sort.Slice(r.Routes, func(i, j int) bool {
				a, b := r.Routes[i], r.Routes[j]
				if a.Backup != b.Backup {
					return !a.Backup
				}
				if a.GroupID != b.GroupID {
					return a.GroupID < b.GroupID
				}
				if a.NodeID != b.NodeID {
					return a.NodeID < b.NodeID
				}
				return a.Transport < b.Transport
			})
		}
		rows = append(rows, r)
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, gin.H{"now": time.Now().Unix(), "sources": rows})
}

func handleAdminNodeCapacity(c *gin.Context) {
	if !me(c).Admin {
		fail(c, http.StatusForbidden, "需要管理员权限")
		return
	}
	id, err := strconv.ParseUint(c.Param("id"), 10, strconv.IntSize)
	if err != nil || id == 0 {
		fail(c, 400, "无效的节点编号")
		return
	}
	var req struct {
		Capacity *int `json:"capacity_mbps"`
	}
	if c.ShouldBindJSON(&req) != nil || req.Capacity == nil || *req.Capacity < 0 || *req.Capacity > 1000000 {
		fail(c, 400, "容量请输入 0 到 1000000 之间的整数，单位 Mbps")
		return
	}
	var n Node
	if db.First(&n, uint(id)).Error != nil {
		fail(c, 404, "节点不存在")
		return
	}
	g := loadGroup(n.GroupID)
	if g == nil || g.Type != GroupOut {
		fail(c, 400, "仅出口节点可设置容量")
		return
	}
	if dbFail(c, db.Model(&n).UpdateColumn("capacity_mbps", *req.Capacity).Error) {
		return
	}
	nudgeAll()
	c.JSON(200, gin.H{"ok": true, "capacity_mbps": *req.Capacity})
}
