package main

import (
	"encoding/json"
	"math"
	"sort"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
)

const (
	scheduleTTL       = 15 * time.Second
	scheduleWindow    = 15 * 60
	bytesPerMbps      = 125000
	maxReportedRate   = 1_000_000_000_000 // 单条线路最多 8 Tbps，聚合前拒绝离谱计数
	maxReportedActive = 100_000_000
)

// 下发只包含本入口有权使用的出口，不包含别的入口的标识或连接信息。
// other_* 已扣除本机，节点在选路锁内补上实时值（含拨号预留）。
type globalHint struct {
	OpsTCPPct     int     `json:"ops_tcp_pct,omitempty"`
	OpsUDPPct     int     `json:"ops_udp_pct,omitempty"`
	OpsFloorPct   int     `json:"ops_floor_pct,omitempty"`
	OpsRampSec    int     `json:"ops_ramp_sec,omitempty"`
	GroupID       uint    `json:"group_id"`
	NodeID        uint    `json:"node_id"`
	OtherBPS      int64   `json:"other_bps"`
	OtherActive   int     `json:"other_active"`
	ReserveBPS    int64   `json:"reserve_bps"`
	EstimatedMbps float64 `json:"estimated_mbps"`
	RiskPct       float64 `json:"risk_pct"`
	Sources       int     `json:"sources"`
}

type exitKey struct{ group, node uint }
type pathLoad struct {
	RateBPS       int64   `json:"rate_bps"`
	Active        int     `json:"active"`
	RiskPct       float64 `json:"risk_pct"`
	GlobalCapable bool    `json:"global_capable"`
	Schedule      string  `json:"schedule"`
	UpdatedAt     int64   `json:"updated_at"`
}
type ratePoint struct {
	At      int64 `json:"at"`
	RateBPS int64 `json:"rate_bps"`
}
type exitLoad struct {
	RateBPS       int64       `json:"rate_bps"`
	Active        int         `json:"active"`
	ReserveBPS    int64       `json:"reserve_bps"`
	CapacityMbps  int         `json:"capacity_mbps"`
	EstimatedMbps float64     `json:"estimated_mbps"`
	AvailableMbps float64     `json:"available_mbps"`
	State         string      `json:"state"`
	Samples       int         `json:"samples"`
	TrendReady    bool        `json:"trend_ready"`
	Trend         []ratePoint `json:"trend"`
	paths         map[uint]*pathLoad
	expires       time.Time
}

type loadMap map[exitKey]*exitLoad
type scheduleView struct {
	ops   *operationView
	at    time.Time
	exits loadMap
}

var scheduleSnapshot atomic.Pointer[scheduleView]

// 授权按这次同步的路由重新判断，过期时间取实际最老上报的剩余寿命。
// 配置重下发或 WebSocket 重连不会给旧负载续期。
func (v *scheduleView) hints(id uint, l *routeLive, now time.Time) ([]globalHint, int) {
	if v == nil || l == nil || l.truncated || !l.globalCapable || len(l.globalRules) == 0 || now.Before(v.at) || now.Sub(v.at) >= scheduleTTL {
		return nil, 0
	}
	ttl := int(scheduleTTL / time.Second)
	var out []globalHint
	seen := map[exitKey]bool{}
	for rid, spec := range l.allowed {
		if spec.schedule != "global" {
			continue
		}
		k := exitKey{rid.group, rid.node}
		e := v.exits[k]
		if seen[k] || e == nil {
			continue
		}
		p := e.paths[id]
		life := int(e.expires.Sub(now) / time.Second)
		if p == nil || life < 1 {
			continue
		}
		seen[k] = true
		ttl = min(ttl, life)
		hint := globalHint{GroupID: k.group, NodeID: k.node, OtherBPS: e.RateBPS - p.RateBPS, OtherActive: e.Active - p.Active, ReserveBPS: e.ReserveBPS, EstimatedMbps: e.EstimatedMbps, RiskPct: p.RiskPct, Sources: len(e.paths)}
		if v.ops != nil && l.opsCapable {
			v.ops.annotate(id, &hint, l)
		}
		out = append(out, hint)
		if len(out) == maxRouteMetrics {
			break
		}
	}
	if len(out) == 0 {
		return nil, 0
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].GroupID != out[j].GroupID {
			return out[i].GroupID < out[j].GroupID
		}
		return out[i].NodeID < out[j].NodeID
	})
	return out, ttl
}

// 复用监控的同一套数值定义。缺测不等于零风险，历史风险只作用于该入口。
// 失败、丢包、持续高时延和抖动取最严重的一项，避免同一故障被多次放大。
func pathRisk(v monitorValue) float64 {
	if v.state == "down" {
		return 100
	}
	risk := -1.0
	if v.Count[6] > 0 {
		risk = 100 - *v.mean(6)
	}
	if v.Count[0] > 0 {
		latency := *v.mean(0)
		if v.Count[1] > 0 {
			latency += 2 * (*v.mean(1))
		}
		risk = max(risk, min(100, max(0, (latency-80)/4)))
	}
	for _, i := range []int{2, 3} {
		if v.Count[i] > 0 {
			risk = max(risk, min(100, 2*(*v.mean(i))))
		}
	}
	return risk
}

// 每个采样桶只有一条同源、同组、同节点、同承载记录。主备复用不重复累加，
// TCP 与原生 UDP 合用出口容量。历史回放和在线运算共用这个入口。
func (loads loadMap) add(s HistoryStream, v monitorValue) *pathLoad {
	if v.Count[4] == 0 || v.Count[5] == 0 {
		return nil
	}
	rate, active := *v.mean(4), *v.mean(5)
	if rate < 0 || rate > maxReportedRate || active < 0 || active > maxReportedActive {
		return nil
	}
	k := exitKey{s.GroupID, s.TargetID}
	e := loads[k]
	if e == nil {
		e = &exitLoad{paths: map[uint]*pathLoad{}}
		loads[k] = e
	}
	p := e.paths[s.SourceID]
	if p == nil {
		p = &pathLoad{RiskPct: -1}
		e.paths[s.SourceID] = p
	}
	p.RateBPS += int64(rate)
	p.Active += int(active)
	p.RiskPct = max(p.RiskPct, pathRisk(v))
	e.RateBPS += int64(rate)
	e.Active += int(active)
	return p
}

type riskPoint struct {
	at   int64
	risk float64
}
type exitHistory struct {
	rates []ratePoint
	risks map[uint][]riskPoint
}
type scheduleHistory map[exitKey]*exitHistory

// 只由监控协程修改，读路径只访问原子发布的不可变快照。
func (h scheduleHistory) record(at int64, loads loadMap) {
	cutoff := at - scheduleWindow
	for k, s := range h {
		for len(s.rates) > 0 && s.rates[0].At <= cutoff {
			s.rates = s.rates[1:]
		}
		for id, points := range s.risks {
			for len(points) > 0 && points[0].at <= cutoff {
				points = points[1:]
			}
			if len(points) == 0 {
				delete(s.risks, id)
			} else {
				s.risks[id] = points
			}
		}
		if len(s.rates) == 0 {
			delete(h, k)
		}
	}
	for k, e := range loads {
		s := h[k]
		if s == nil {
			s = &exitHistory{risks: map[uint][]riskPoint{}}
			h[k] = s
		}
		if n := len(s.rates); n > 0 && s.rates[n-1].At >= at {
			continue
		}
		s.rates = append(s.rates, ratePoint{at, e.RateBPS})
		for id, p := range e.paths {
			if p.RiskPct >= 0 {
				s.risks[id] = append(s.risks[id], riskPoint{at, p.RiskPct})
			}
		}
	}
}

// 仅用有实际业务量的区间。被动观测到的 P95 加 25% 余量只是调度参考，
// 空闲流量不能证明链路很窄，也不将这个值写入手动容量或限速配置。
func passiveCapacity(rates []ratePoint) float64 {
	used := make([]int64, 0, len(rates))
	for _, r := range rates {
		if r.RateBPS >= bytesPerMbps/4 {
			used = append(used, r.RateBPS)
		}
	}
	if len(used) < 6 {
		return 0
	}
	sort.Slice(used, func(i, j int) bool { return used[i] < used[j] })
	p95 := used[(len(used)*95-1)/100]
	return min(1_000_000, max(1, math.Round(125*float64(p95)/bytesPerMbps)/100))
}

// 连续三个 5 秒点才外推。两个增量取较小者，最多预留当前速率的一倍。
// 不跨缺口外推，单个尖峰或下降期不保留增长压力。
func forecast(rates []ratePoint) (int64, bool) {
	if len(rates) < 3 {
		return 0, false
	}
	last := rates[len(rates)-3:]
	a, b, c := last[0], last[1], last[2]
	if b.At-a.At != historyInterval || c.At-b.At != historyInterval {
		return 0, false
	}
	return min(c.RateBPS, 2*max(0, min(b.RateBPS-a.RateBPS, c.RateBPS-b.RateBPS))), true
}

func (e *exitLoad) classify() {
	cap := float64(e.CapacityMbps)
	if cap <= 0 {
		cap = e.EstimatedMbps
	}
	e.AvailableMbps, e.State = -1, "unknown"
	if cap <= 0 {
		return
	}
	current := float64(e.RateBPS) / bytesPerMbps
	projected := current + float64(e.ReserveBPS)/bytesPerMbps
	e.AvailableMbps = max(0, cap-projected)
	switch {
	case current >= cap*0.9:
		e.State = "congested"
	case projected >= cap*0.8:
		e.State = "warning"
	default:
		e.State = "healthy"
	}
}

func (h scheduleHistory) view(now time.Time, nodes []Node, current map[uint]*routeLive, readings map[HistoryStream]monitorValue) *scheduleView {
	byID := make(map[uint]Node, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	// 每个上游的上报上限为 128 条。遇到截断时宁可由相关组按本地智能
	// 选路，也不能把未知的另一种承载或其他上游的负载计成零。
	incomplete := map[uint]bool{}
	for id, l := range current {
		if !l.truncated || now.Sub(l.updated) >= scheduleTTL || now.Sub(byID[id].LastSeen) >= nodeOnlineWindow {
			continue
		}
		for rid := range l.allowed {
			incomplete[rid.group] = true
		}
	}
	loads := loadMap{}
	for key, v := range readings {
		if key.Transport == "" || incomplete[key.GroupID] {
			continue
		}
		l := current[key.SourceID]
		if l == nil || l.updated.After(now) || now.Sub(l.updated) >= scheduleTTL {
			continue
		}
		if key.TargetID != 0 && byID[key.TargetID].GroupID != key.GroupID {
			continue
		}
		p := loads.add(key, v)
		if p == nil {
			continue
		}
		e := loads[exitKey{key.GroupID, key.TargetID}]
		expiry := l.updated.Add(scheduleTTL)
		if e.expires.IsZero() || expiry.Before(e.expires) {
			e.expires = expiry
		}
		p.UpdatedAt = l.updated.Unix()
		p.GlobalCapable = l.globalCapable
		rid := routeID{key.GroupID, key.TargetID, key.Transport == "udp", false}
		spec, ok := l.allowed[rid]
		if !ok {
			rid.backup = true
			spec = l.allowed[rid]
		}
		p.Schedule = spec.schedule
	}
	at := historyFloor(now.Unix(), historyInterval)
	h.record(at, loads)
	for k, e := range loads {
		s := h[k]
		e.CapacityMbps = byID[k.node].CapacityMbps
		e.Samples = len(s.rates)
		e.EstimatedMbps = passiveCapacity(s.rates)
		e.ReserveBPS, e.TrendReady = forecast(s.rates)
		for _, r := range s.rates {
			if r.At > at-120 {
				e.Trend = append(e.Trend, r)
			}
		}
		for id, p := range e.paths {
			var sum float64
			for _, v := range s.risks[id] {
				sum += v.risk
			}
			p.RiskPct = math.Round(100*sum/float64(max(1, len(s.risks[id])))) / 100
		}
		e.classify()
	}
	return &scheduleView{at: now, exits: loads}
}

// 重启后只读取近期五秒明细，限制读取规模。若截断则丢弃最早的不完整桶。
// 历史数据仅恢复趋势和风险，必须等节点重新上报才会产生当前负载提示。
func (h scheduleHistory) restore(tx *gorm.DB, now time.Time) error {
	const maxRows = 50000
	at := historyFloor(now.Unix(), historyInterval)
	rows, err := tx.Table("history_points AS p").
		Select("p.at, p.state, p.data, s.source_id, s.group_id, s.target_id, s.transport").
		Joins("JOIN history_streams AS s ON s.id=p.stream_id").
		Where("p.span=? AND p.at>? AND p.at<? AND s.transport IN ?", historyInterval, at-scheduleWindow, at, []string{"tcp", "udp"}).
		Order("p.at DESC").Limit(maxRows).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	buckets := map[int64]loadMap{}
	count := 0
	var t int64
	for rows.Next() {
		var v monitorValue
		var data string
		var key HistoryStream
		if err := rows.Scan(&t, &v.state, &data, &key.SourceID, &key.GroupID, &key.TargetID, &key.Transport); err != nil {
			return err
		}
		count++
		if json.Unmarshal([]byte(data), &v.observations) != nil {
			continue
		}
		if buckets[t] == nil {
			buckets[t] = loadMap{}
		}
		buckets[t].add(key, v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count == maxRows {
		delete(buckets, t)
	}
	for tick := at - scheduleWindow + historyInterval; tick < at; tick += historyInterval {
		if b := buckets[tick]; len(b) > 0 {
			h.record(tick, b)
		}
	}
	return nil
}
