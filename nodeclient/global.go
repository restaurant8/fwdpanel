package main

import (
	"crypto/rand"
	"strconv"
	"time"
)

// 面板已扣除本上游的观测。一个出口的两种承载共用同一份外部负载。
type globalHint struct {
	GroupID       uint    `json:"group_id"`
	NodeID        uint    `json:"node_id"`
	OtherBPS      int64   `json:"other_bps"`
	OtherActive   int     `json:"other_active"`
	ReserveBPS    int64   `json:"reserve_bps"`
	EstimatedMbps float64 `json:"estimated_mbps"`
	RiskPct       float64 `json:"risk_pct"`
	Sources       int     `json:"sources"`
	OpsTCPPct     int     `json:"ops_tcp_pct,omitempty"`
	OpsUDPPct     int     `json:"ops_udp_pct,omitempty"`
	OpsRampSec    int     `json:"ops_ramp_sec,omitempty"`
	OpsFloorPct   int     `json:"ops_floor_pct,omitempty"`
}

type globalTarget struct{ group, node uint }
type globalHints map[globalTarget]globalHint

func (h globalHint) valid() bool {
	// 旧面板和未启用运维的承载都不提供系数，继续使用原始权重。
	if h.OpsTCPPct != 0 || h.OpsUDPPct != 0 {
		if h.OpsTCPPct < 0 || h.OpsTCPPct > 100 || h.OpsUDPPct < 0 || h.OpsUDPPct > 100 ||
			h.OpsRampSec < 10 || h.OpsRampSec > 1800 || h.OpsFloorPct < 1 || h.OpsFloorPct > 90 {
			return false
		}
	}
	return h.GroupID != 0 && h.Sources >= 1 && h.Sources <= 1_000_000 &&
		h.OtherBPS >= 0 && h.OtherBPS <= 1e16 && h.OtherActive >= 0 && h.OtherActive <= 2_000_000_000 &&
		h.ReserveBPS >= 0 && h.ReserveBPS <= 1e16 && h.RiskPct >= 0 && h.RiskPct <= 100 &&
		(h.EstimatedMbps == 0 || h.EstimatedMbps >= 1 && h.EstimatedMbps <= 1_000_000)
}

func (h globalHints) get(id routeKey) globalHint {
	return h[globalTarget{id.group, id.node}]
}

var panelHints struct {
	revision uint64
	byTarget globalHints
	expires  time.Time
}

// HTTP 和控制连接都下发完整快照。仅使用本机单调时钟计时，空快照立即撤销。
func setGlobal(rows []globalHint, ttl int) { setGlobalIfCurrent(rows, ttl, nil) }
func hintRevision() uint64 {
	healthMu.Lock()
	defer healthMu.Unlock()
	return panelHints.revision
}

// 不为各代面板引入时钟同步依赖。请求发出后若控制流已经刷新或撤销提示，丢弃迟到副本。
func setGlobalIfCurrent(rows []globalHint, ttl int, seen *uint64) {
	var hints globalHints
	var expires time.Time
	if ttl > 0 && len(rows) != 0 {
		expires = time.Now().Add(time.Duration(min(ttl, 15)) * time.Second)
		hints = make(globalHints, len(rows))
		for _, h := range rows {
			id := globalTarget{h.GroupID, h.NodeID}
			if _, duplicate := hints[id]; duplicate || !h.valid() {
				h = globalHint{} // 重复或异常的提示等同缺失
			}
			hints[id] = h
		}
	}
	healthMu.Lock()
	if seen != nil && *seen != panelHints.revision {
		healthMu.Unlock()
		return
	}
	panelHints.revision++
	if seen != nil {
		*seen = panelHints.revision
	}
	panelHints.byTarget, panelHints.expires = hints, expires
	if hints != nil {
		now := time.Now()
		for _, r := range orderedRoutes {
			if r.state.recovery.active {
				r.checkRecovery(now)
			}
		}
	}
	healthMu.Unlock()
}

func expireGlobal() {
	healthMu.Lock()
	panelHints.revision++
	panelHints.expires = time.Time{}
	healthMu.Unlock()
}

// 在 healthMu 下调用。逐组校验，防止缺少提示的出口因低估负载而占优。
func hintsForGroup(out *outCfg, addrs []string, now time.Time) (globalHints, string) {
	if panelHints.byTarget == nil {
		return nil, "missing"
	}
	if !now.Before(panelHints.expires) {
		return nil, "expired"
	}
	for i, addr := range addrs {
		if addr != "" && (i >= len(out.NodeIDs) || panelHints.byTarget[globalTarget{out.GroupID, out.NodeIDs[i]}].Sources == 0) {
			return nil, "missing"
		}
	}
	return panelHints.byTarget, ""
}

// 只保留选路时的数值、标识及有限状态，不携带目标地址、密钥或客户端信息。
type routeDecision struct {
	ID                    string  `json:"id"`
	At                    int64   `json:"at"`
	RuleID                uint    `json:"rule_id"`
	GroupID               uint    `json:"group_id"`
	NodeID                uint    `json:"node_id"`
	Transport             string  `json:"transport"`
	Backup                bool    `json:"backup"`
	Mode                  string  `json:"mode"`
	Reason                string  `json:"reason"`
	Candidates            int     `json:"candidates"`
	Cost                  float64 `json:"cost"`
	AlternateID           uint    `json:"alternate_id"`
	AlternateCost         float64 `json:"alternate_cost"`
	LatencyMS             float64 `json:"latency_ms"`
	LocalBPS              int64   `json:"local_bps"`
	LocalActive           int     `json:"local_active"`
	OtherBPS              int64   `json:"other_bps"`
	OtherActive           int     `json:"other_active"`
	ReserveBPS            int64   `json:"reserve_bps"`
	CapacityMbps          float64 `json:"capacity_mbps"`
	RiskPct               float64 `json:"risk_pct"`
	Sources               int     `json:"sources"`
	Weight                int     `json:"weight"`
	OpsPct                int     `json:"ops_pct"`
	AlternateBPS          int64   `json:"alternate_bps"`
	AlternateActive       int     `json:"alternate_active"`
	AlternateReserveBPS   int64   `json:"alternate_reserve_bps"`
	AlternateCapacityMbps float64 `json:"alternate_capacity_mbps"`
	AlternateLatencyMS    float64 `json:"alternate_latency_ms"`
	AlternateRiskPct      float64 `json:"alternate_risk_pct"`
	AlternateWeight       int     `json:"alternate_weight"`
	AlternateOpsPct       int     `json:"alternate_ops_pct"`
}

func (best routeCandidate) decision(second routeCandidate, n int, fallback string, hints globalHints) *routeDecision {
	h := hints.get(best.r.id)
	d := &routeDecision{
		GroupID: best.r.id.group, NodeID: best.r.id.node, Transport: "tcp", Mode: "global", Candidates: n,
		Cost: best.cost, LatencyMS: best.latency, LocalBPS: int64(best.rate), LocalActive: int(best.active),
		OtherBPS: h.OtherBPS, OtherActive: h.OtherActive, ReserveBPS: h.ReserveBPS,
		CapacityMbps: best.capacity, RiskPct: h.RiskPct, Sources: h.Sources, Weight: best.r.weight, OpsPct: best.opsPct,
	}
	if best.r.id.udp {
		d.Transport = "udp"
	}
	if second.r != nil {
		alt := hints.get(second.r.id)
		d.AlternateID, d.AlternateCost = second.r.id.node, second.cost
		d.AlternateBPS, d.AlternateActive = int64(second.rate)+alt.OtherBPS, int(second.active)+alt.OtherActive
		d.AlternateReserveBPS, d.AlternateCapacityMbps = alt.ReserveBPS, second.capacity
		d.AlternateLatencyMS, d.AlternateRiskPct, d.AlternateWeight = second.latency, alt.RiskPct, second.r.weight
		d.AlternateOpsPct = second.opsPct
	}
	switch {
	case fallback != "":
		d.Mode, d.Reason = "local", fallback
	case best.trial:
		d.Reason = "trial"
	case n == 1:
		d.Reason = "only"
	case best.cost == second.cost:
		d.Reason = "tie"
	default:
		d.Reason = "cost"
	}
	return d
}

var decisionBoot = rand.Text()[:20] + "-"

type decisionRing struct {
	rows [16]routeDecision
	seq  uint64
}

var recentDecisions decisionRing

// 与实际分派计数共用 healthMu。两条上报通道重复读取，相同 ID 由面板去重。
func (log *decisionRing) add(d routeDecision, now time.Time) {
	log.seq++
	d.ID = decisionBoot + strconv.FormatUint(log.seq, 10)
	d.At = now.Unix()
	log.rows[(log.seq-1)%uint64(len(log.rows))] = d
}

func decisionSnapshot() []routeDecision {
	healthMu.Lock()
	defer healthMu.Unlock()
	log := &recentDecisions
	size := uint64(len(log.rows))
	n := min(log.seq, size)
	rows := make([]routeDecision, n)
	for i := range n {
		rows[i] = log.rows[(log.seq-n+i)%size]
	}
	return rows
}
