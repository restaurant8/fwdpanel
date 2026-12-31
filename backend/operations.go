package main

import (
	"errors"
	"math"
	"slices"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 运维状态按实际隧道承载独立计算。复用的主备路径沿用同一条线路。
type opKey struct {
	source, group, node uint
	transport           string
}

// 只持久化已离开正常状态的线路。重启后重新收集有效样本，断线时长不能折算为健康时长。
type OperationState struct {
	ID         uint64 `gorm:"primaryKey"`
	SourceID   uint   `gorm:"uniqueIndex:idx_op_path"`
	GroupID    uint   `gorm:"uniqueIndex:idx_op_path"`
	NodeID     uint   `gorm:"uniqueIndex:idx_op_path"`
	Transport  string `gorm:"size:4;uniqueIndex:idx_op_path"`
	Stage      string `gorm:"size:16"`
	Reason     string `gorm:"size:16"`
	Pct        int
	Since      int64
	LastAt     int64
	LastReport int64
	LastProbe  int64
	Elapsed    int
	Clear      bool
}

func (s OperationState) key() opKey { return opKey{s.SourceID, s.GroupID, s.NodeID, s.Transport} }

type OperationEvent struct {
	ID          uint64 `gorm:"primaryKey" json:"id"`
	At          int64  `gorm:"index" json:"at"`
	SourceID    uint   `json:"source_id"`
	GroupID     uint   `json:"group_id"`
	NodeID      uint   `json:"node_id"`
	Transport   string `gorm:"size:4" json:"transport"`
	Stage       string `gorm:"size:16" json:"stage"`
	Reason      string `gorm:"size:16" json:"reason"`
	Pct         int    `json:"pct"`
	PreviousPct int    `json:"previous_pct"`
}

func (s OperationState) event(at int64, stage, reason string, pct int) OperationEvent {
	return OperationEvent{At: at, SourceID: s.SourceID, GroupID: s.GroupID, NodeID: s.NodeID, Transport: s.Transport,
		Stage: stage, Reason: reason, Pct: pct, PreviousPct: s.Pct}
}

type operationReading struct {
	State          string   `json:"state"`
	UpdatedAt      int64    `json:"updated_at"`
	Weight         int      `json:"weight"`
	AppliedPct     int      `json:"applied_pct"`
	LatencyMS      *float64 `json:"latency_ms"`
	FailurePct     *float64 `json:"failure_pct"`
	LossPct        *float64 `json:"loss_pct"`
	UtilizationPct *float64 `json:"utilization_pct"`
	Stage          string   `json:"stage"`
	Reason         string   `json:"reason"`
	Pct            int      `json:"pct"`
	ProgressPct    int      `json:"progress_pct"`
	Since          int64    `json:"since"`
	report, probe  int64
}

type operationView struct {
	policy operationPolicy
	routes map[opKey]operationReading
}

func (v *operationView) annotate(id uint, h *globalHint, l *routeLive) {
	get := func(tr string) int {
		rid := routeID{group: h.GroupID, node: h.NodeID, udp: tr == "udp"}
		if l.allowed[rid].schedule != "global" {
			rid.backup = true
			if l.allowed[rid].schedule != "global" {
				return 0
			}
		}
		return v.routes[opKey{id, h.GroupID, h.NodeID, tr}].Pct
	}
	h.OpsTCPPct = get("tcp")
	h.OpsUDPPct = get("udp")
	if h.OpsTCPPct > 0 || h.OpsUDPPct > 0 {
		h.OpsFloorPct, h.OpsRampSec = v.policy.FloorPct, v.policy.RampSec
	}
}

func (p operationPolicy) includes(group uint) bool {
	if len(p.GroupIDs) == 0 {
		return true
	}
	_, ok := slices.BinarySearch(p.GroupIDs, group)
	return ok
}

// 进入和解除用不同阈值。缺少触发降权的指标时，不能把它当成已恢复。
// 当多个异常同时存在时优先报告断路，其次为线路质量和出口拥塞。
func (r operationReading) classify(p operationPolicy, prior string) (reason string, clear bool) {
	if r.State == "down" || r.State == "recovering" {
		return "down", false
	}
	clear = true
	if p.QualityEnabled {
		for _, m := range []struct {
			kind  string
			v     *float64
			limit int
		}{{"failure", r.FailurePct, p.FailurePct}, {"loss", r.LossPct, p.LossPct}, {"latency", r.LatencyMS, p.LatencyMS}} {
			if m.v == nil {
				if prior == m.kind {
					clear = false
				}
				continue
			}
			if *m.v >= float64(m.limit) {
				return m.kind, false
			}
			if *m.v >= 0.8*float64(m.limit) {
				clear = false
			}
		}
	}
	if p.CongestionEnabled {
		if r.UtilizationPct != nil {
			if *r.UtilizationPct >= float64(p.CongestionPct) {
				return "congestion", false
			}
			if *r.UtilizationPct >= float64(p.CongestionPct-10) {
				clear = false
			}
		} else if prior == "congestion" {
			clear = false
		}
	}
	if prior != "" && prior != "congestion" && r.State != "healthy" {
		clear = false
	}
	return "", clear
}

func (s OperationState) progress(p operationPolicy) int {
	span := p.HealthySec
	switch s.Stage {
	case "watch":
		span = p.HoldSec
	case "recovering":
		span = p.RampSec
	case "normal":
		return 100
	}
	return min(100, s.Elapsed*100/span)
}

// 只允许新观测推进时间，不依赖页面轮询或连接请求数量。故障复发直接降权。
// 降权、开始回升、回升完成各记一次，过程中的每个权重刻度不写动作日志。
func (s *OperationState) advance(p operationPolicy, r operationReading, now int64) *OperationEvent {
	if s.LastReport >= r.report {
		return nil
	}
	// 新路由上报可以携带同一探针。仅更新上报连续性，不累加观测时间。
	continuous := r.UpdatedAt > 0 && s.LastReport > 0 && r.report-s.LastReport < int64(scheduleTTL)
	bad, clear := r.classify(p, s.Reason)
	if bad != "down" && bad != "congestion" && (bad != "" || s.Reason == "latency" || s.Reason == "loss" || s.Reason == "failure") &&
		r.probe > 0 && r.probe == s.LastProbe {
		if continuous {
			s.LastReport = r.report
		}
		return nil
	}
	dt := int(now - s.LastAt)
	gap := dt < 0 || dt >= int(scheduleTTL/time.Second)
	if continuous && dt >= 0 && dt <= 45 && s.LastProbe > 0 && r.probe > s.LastProbe && r.probe-s.LastProbe <= 45 {
		gap = false
	}
	s.LastReport, s.LastAt, s.LastProbe = r.report, now, r.probe
	if gap {
		dt = 0
		s.Clear = false
		if s.Stage == "watch" || s.Stage == "reduced" {
			s.Elapsed = 0
		}
	}
	change := func(stage, reason string, pct int) *OperationEvent {
		event := s.event(now, stage, reason, pct)
		s.Stage, s.Reason, s.Pct, s.Since, s.Elapsed, s.Clear = stage, reason, pct, now, 0, stage == "recovering"
		return &event
	}
	if bad == "down" && s.Stage != "reduced" {
		return change("reduced", "down", p.FloorPct)
	}
	switch s.Stage {
	case "normal", "watch":
		if bad == "" {
			if s.Stage == "watch" {
				change("normal", "none", 100)
			}
		} else if s.Stage == "normal" || s.Reason != bad || gap {
			change("watch", bad, 100)
		} else {
			s.Elapsed += dt
			if s.Elapsed >= p.HoldSec {
				return change("reduced", bad, p.FloorPct)
			}
		}
	case "reduced":
		if bad != "" {
			s.Reason = bad
		}
		if !clear {
			s.Elapsed, s.Clear = 0, false
			return nil
		}
		if s.Clear {
			s.Elapsed += dt
		}
		s.Clear = true
		if s.Elapsed >= p.HealthySec {
			return change("recovering", s.Reason, p.FloorPct)
		}
	case "recovering":
		if bad != "" {
			return change("reduced", bad, p.FloorPct)
		}
		if clear && s.Clear && !gap {
			s.Elapsed += dt
			if s.Elapsed >= p.RampSec {
				return change("normal", s.Reason, 100)
			}
			s.Pct = p.FloorPct + (100-p.FloorPct)*s.Elapsed/p.RampSec
		}
		s.Clear = clear
	}
	return nil
}

func operationReadings(v *scheduleView, live map[uint]*routeLive, p operationPolicy) map[opKey]operationReading {
	rows := make(map[opKey]operationReading)
	for id, l := range live {
		if l == nil || v.at.Sub(l.updated) >= scheduleTTL || v.at.Before(l.updated) {
			continue
		}
		for _, m := range l.metrics {
			if m.Schedule != "global" {
				continue
			}
			k := opKey{id, m.GroupID, m.NodeID, m.Transport}
			if _, ok := rows[k]; ok && m.Backup {
				continue
			}
			sample := routeObservation(v.at, m, l.active)
			r := operationReading{State: m.State, UpdatedAt: l.updated.Unix(), Weight: m.Weight, AppliedPct: m.OpsPct,
				LatencyMS: sample.mean(0), LossPct: sample.mean(2), FailurePct: sample.mean(3),
				report: l.updated.UnixNano(), probe: m.LastCheck, Stage: "inactive"}
			exit := v.exits[exitKey{m.GroupID, m.NodeID}]
			if exit != nil {
				cap := float64(exit.CapacityMbps)
				if cap == 0 {
					cap = exit.EstimatedMbps
				}
				if cap > 0 {
					usage := math.Round(float64(exit.RateBPS)*10000/bytesPerMbps/cap) / 100
					r.UtilizationPct = &usage
				}
			}
			switch {
			case !p.Enabled:
				r.Reason = "disabled"
			case !p.includes(m.GroupID):
				r.Reason = "excluded"
			case !l.opsCapable:
				r.Reason = "unsupported"
			case exit == nil || exit.paths[id] == nil || !l.globalCapable || l.truncated:
				r.Reason = "missing"
			default:
				r.Stage, r.Reason, r.Pct = "normal", "none", 100
			}
			rows[k] = r
		}
	}
	return rows
}

type opsChanges struct {
	states []OperationState
	events []OperationEvent
	remove []uint64
}

func (w *opsChanges) reset(s OperationState, now int64) {
	if s.Stage != "watch" {
		w.events = append(w.events, s.event(now, "reset", "reset", 100))
	}
	w.remove = append(w.remove, s.ID)
}

func (w *opsChanges) persist(tx *gorm.DB) error {
	for len(w.remove) > 0 {
		n := min(500, len(w.remove))
		if err := tx.Delete(&OperationState{}, w.remove[:n]).Error; err != nil {
			return err
		}
		w.remove = w.remove[n:]
	}
	// 拥塞时多台上游会同时降权。用同一事务分批更新，避免每条承载各写一次。
	if len(w.states) > 0 {
		upsert := clause.OnConflict{
			Columns:   []clause.Column{{Name: "source_id"}, {Name: "group_id"}, {Name: "node_id"}, {Name: "transport"}},
			DoUpdates: clause.AssignmentColumns([]string{"stage", "reason", "pct", "since", "last_at", "last_report", "last_probe", "elapsed", "clear"}),
		}
		if err := tx.Omit("ID").Clauses(upsert).CreateInBatches(&w.states, 50).Error; err != nil {
			return err
		}
	}
	if len(w.events) > 0 {
		return tx.CreateInBatches(&w.events, 100).Error
	}
	return nil
}

func operationTick(tx *gorm.DB, v *scheduleView, live map[uint]*routeLive, p operationPolicy) (*operationView, error) {
	out := &operationView{policy: p, routes: operationReadings(v, live, p)}
	if !p.Enabled {
		return out, nil
	}
	var states []OperationState
	if err := tx.Find(&states).Error; err != nil {
		return nil, err
	}
	last := make(map[opKey]OperationState, len(states))
	for _, s := range states {
		last[s.key()] = s
	}
	var w opsChanges
	at := v.at.Unix()
	for k, r := range out.routes {
		if r.Stage == "inactive" {
			continue
		}
		s, ok := last[k]
		if !ok {
			s = OperationState{SourceID: k.source, GroupID: k.group, NodeID: k.node, Transport: k.transport,
				Stage: "normal", Pct: 100, Since: at}
		}
		before := s
		if event := s.advance(p, r, at); event != nil {
			w.events = append(w.events, *event)
		}
		if s.Stage == "normal" {
			if ok {
				w.remove = append(w.remove, s.ID)
			}
			r.ProgressPct = 100
		} else {
			if before != s {
				w.states = append(w.states, s)
			}
			r.Stage, r.Reason, r.Pct, r.Since, r.ProgressPct = s.Stage, s.Reason, s.Pct, s.Since, s.progress(p)
		}
		delete(last, k)
		out.routes[k] = r
	}
	// 短时重启或缺测保留降权，不凭空生成恢复事件。已撤销的规则及长期缺测会清退。
	for k, s := range last {
		l := live[k.source]
		revoked := l != nil && l.updated.Unix() > s.LastAt && !l.truncated && l.opsCapable
		if revoked {
			key := routeID{k.group, k.node, k.transport == "udp", false}
			backup := key
			backup.backup = true
			revoked = l.allowed[key].schedule != "global" && l.allowed[backup].schedule != "global"
		}
		if revoked || at-s.LastAt > 1800 || !p.includes(k.group) {
			w.reset(s, at)
		}
	}
	if len(w.states)+len(w.remove)+len(w.events) > 0 {
		if err := tx.Transaction(w.persist); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// 策略保存和快照发布串行，避免保存停用后，旧一轮运算重新下发降权。
// 运维写库失败不阻塞已有全局调度，未提交的动作不能发给节点。
var operationsMu sync.Mutex

func publishScheduling(tx *gorm.DB, v *scheduleView, live map[uint]*routeLive) error {
	operationsMu.Lock()
	defer operationsMu.Unlock()
	p, err := readOperationPolicy(tx)
	if err == nil {
		v.ops, err = operationTick(tx, v, live, p)
	}
	scheduleSnapshot.Store(v)
	if err != nil {
		return errors.Join(errors.New("更新运维状态失败"), err)
	}
	return nil
}
