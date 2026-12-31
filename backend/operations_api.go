package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const operationPolicyKey = "operation_policy"

type operationPolicy struct {
	Revision          uint64 `json:"revision"`
	Enabled           bool   `json:"enabled"`
	QualityEnabled    bool   `json:"quality_enabled"`
	CongestionEnabled bool   `json:"congestion_enabled"`
	GroupIDs          []uint `json:"group_ids"`
	LatencyMS         int    `json:"latency_ms"`
	LossPct           int    `json:"loss_pct"`
	FailurePct        int    `json:"failure_pct"`
	CongestionPct     int    `json:"congestion_pct"`
	HoldSec           int    `json:"hold_sec"`
	HealthySec        int    `json:"healthy_sec"`
	FloorPct          int    `json:"floor_pct"`
	RampSec           int    `json:"ramp_sec"`
}

func defaultOperationPolicy() operationPolicy {
	return operationPolicy{GroupIDs: []uint{}, QualityEnabled: true, CongestionEnabled: true,
		LatencyMS: 300, LossPct: 10, FailurePct: 20, CongestionPct: 90, HoldSec: 15, HealthySec: 15, FloorPct: 20, RampSec: 60}
}

func (p operationPolicy) validate() error {
	switch {
	case p.Enabled && !p.QualityEnabled && !p.CongestionEnabled:
		return errors.New("请至少启用一项异常检测")
	case p.LatencyMS < 10 || p.LatencyMS > 30000:
		return errors.New("延迟阈值应为 10 至 30000 毫秒")
	case p.LossPct < 1 || p.LossPct > 100 || p.FailurePct < 1 || p.FailurePct > 100:
		return errors.New("丢包率和失败率阈值应为 1% 至 100%")
	case p.CongestionPct < 50 || p.CongestionPct > 100:
		return errors.New("出口占用率阈值应为 50% 至 100%")
	case p.HoldSec < 5 || p.HoldSec > 600 || p.HealthySec < 5 || p.HealthySec > 600:
		return errors.New("异常和连续健康时长应为 5 至 600 秒")
	case p.FloorPct < 1 || p.FloorPct > 90:
		return errors.New("保留权重应为 1% 至 90%")
	case p.RampSec < 10 || p.RampSec > 1800:
		return errors.New("回切时长应为 10 至 1800 秒")
	case p.GroupIDs == nil || len(p.GroupIDs) > 1000:
		return errors.New("请指定出口组列表，留空列表表示所有全局智能出口组")
	}
	for i, id := range p.GroupIDs {
		if id == 0 || i > 0 && id <= p.GroupIDs[i-1] {
			return errors.New("出口组编号无效或重复")
		}
	}
	return nil
}

func readOperationPolicy(tx *gorm.DB) (operationPolicy, error) {
	var kv KV
	res := tx.Where(&KV{Key: operationPolicyKey}).Limit(1).Find(&kv)
	if res.Error != nil {
		return operationPolicy{}, res.Error
	}
	if res.RowsAffected == 0 {
		return defaultOperationPolicy(), nil
	}
	var p operationPolicy
	if err := json.Unmarshal([]byte(kv.Value), &p); err != nil {
		return p, err
	}
	return p, p.validate()
}

// 要求完整的策略，漏传范围或开关不能意外把策略应用到所有组。
func decodeOperationPolicy(body []byte) (operationPolicy, error) {
	var p operationPolicy
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil || json.Unmarshal(body, &fields) != nil {
		return p, errors.New("策略格式错误，请检查字段和整数范围")
	}
	for _, key := range []string{"revision", "enabled", "quality_enabled", "congestion_enabled", "group_ids"} {
		if f := fields[key]; len(f) == 0 || string(f) == "null" {
			return p, errors.New("请提交完整策略")
		}
	}
	slices.Sort(p.GroupIDs)
	return p, p.validate()
}

var errOperationConflict = errors.New("运维策略已被修改，请刷新后重试")

func saveOperationPolicy(tx *gorm.DB, p operationPolicy, now time.Time) (operationPolicy, error) {
	operationsMu.Lock()
	defer operationsMu.Unlock()
	adjusted := map[opKey]OperationState{}
	err := tx.Transaction(func(t *gorm.DB) error {
		old, err := readOperationPolicy(t)
		if err != nil {
			return err
		}
		if old.Revision != p.Revision {
			return errOperationConflict
		}
		p.Revision++
		data, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if err := t.Save(&KV{Key: operationPolicyKey, Value: string(data)}).Error; err != nil {
			return err
		}
		var states []OperationState
		if err := t.Find(&states).Error; err != nil {
			return err
		}
		var changes opsChanges
		for _, s := range states {
			affected := s.Reason == "congestion" && !p.CongestionEnabled ||
				(s.Reason == "failure" || s.Reason == "loss" || s.Reason == "latency") && !p.QualityEnabled
			if !p.Enabled || !p.includes(s.GroupID) || affected || s.Stage == "watch" {
				changes.reset(s, now.Unix())
				continue
			}
			// 修改阈值时，仍在保护中的线路不会瞬间满载。
			if s.Stage == "reduced" {
				s.Pct = p.FloorPct
				s.Elapsed = 0
				s.Clear = false
			}
			if s.Stage == "recovering" {
				s.Pct = max(p.FloorPct, s.Pct)
				s.Elapsed = (s.Pct - p.FloorPct) * p.RampSec / (100 - p.FloorPct)
			}
			adjusted[s.key()] = s
			changes.states = append(changes.states, s)
		}
		return changes.persist(t)
	})
	if err == nil {
		// 立即撤销停用的提示；下一轮根据新策略重新计算，其余组保持已生效的保护。
		if v := scheduleSnapshot.Load(); v != nil && v.ops != nil {
			next := *v
			view := &operationView{policy: p, routes: map[opKey]operationReading{}}
			for k, r := range v.ops.routes {
				if !p.Enabled || !p.includes(k.group) || !v.ops.policy.includes(k.group) || !v.ops.policy.Enabled ||
					r.Reason == "congestion" && !p.CongestionEnabled ||
					(r.Reason == "failure" || r.Reason == "loss" || r.Reason == "latency") && !p.QualityEnabled {
					r.Stage, r.Reason, r.Pct, r.ProgressPct = "inactive", "missing", 0, 0
					if !p.Enabled {
						r.Reason = "disabled"
					} else if !p.includes(k.group) {
						r.Reason = "excluded"
					}
				}
				if state, ok := adjusted[k]; ok && r.Stage != "inactive" {
					r.Pct = state.Pct
					r.ProgressPct = state.progress(p)
				}
				view.routes[k] = r
			}
			next.ops = view
			scheduleSnapshot.Store(&next)
		}
	}
	return p, err
}

func handleOperationPolicy(c *gin.Context) {
	if !monitorAdmin(c) {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10))
	if err != nil {
		fail(c, 400, "无法读取运维策略或内容超过 64 KB")
		return
	}
	p, err := decodeOperationPolicy(body)
	if err != nil {
		fail(c, 400, err.Error())
		return
	}
	if len(p.GroupIDs) > 0 {
		_, groups, err := visibleHistoryNodes(db, me(c))
		if dbFail(c, err) {
			return
		}
		for _, id := range p.GroupIDs {
			if groups[id].Type != GroupOut {
				fail(c, 400, "选择的出口组不存在或不可见")
				return
			}
		}
	}
	p, err = saveOperationPolicy(db, p, time.Now())
	if errors.Is(err, errOperationConflict) {
		fail(c, 409, err.Error())
		return
	}
	if dbFail(c, err) {
		return
	}
	nudgeAll()
	c.JSON(200, gin.H{"policy": p})
}

type operationNames struct {
	SourceName string `json:"source_name"`
	GroupName  string `json:"group_name"`
	NodeName   string `json:"node_name"`
}
type operationRow struct {
	operationReading
	operationNames
	SourceID  uint   `json:"source_id"`
	GroupID   uint   `json:"group_id"`
	NodeID    uint   `json:"node_id"`
	Transport string `json:"transport"`
}
type operationEventRow struct {
	OperationEvent
	operationNames
}
type operationGroup struct {
	ID   uint   `json:"id"`
	Name string `json:"name"`
}

func handleAdminOperations(c *gin.Context) {
	if !monitorAdmin(c) {
		return
	}
	nodes, groups, err := visibleHistoryNodes(db, me(c))
	if dbFail(c, err) {
		return
	}
	names := func(k opKey) (operationNames, bool) {
		source, ok := nodes[k.source]
		group := groups[k.group]
		if !ok || group.Type != GroupOut {
			return operationNames{}, false
		}
		target := "固定地址"
		if k.node != 0 {
			n, found := nodes[k.node]
			if !found || n.GroupID != k.group {
				return operationNames{}, false
			}
			target = n.Name
		}
		return operationNames{source.Name, group.Name, target}, true
	}
	choices := []operationGroup{}
	for _, g := range groups {
		if g.Type == GroupOut {
			choices = append(choices, operationGroup{g.ID, g.Name})
		}
	}
	sort.Slice(choices, func(i, j int) bool { return choices[i].ID < choices[j].ID })
	p, err := readOperationPolicy(db)
	if dbFail(c, err) {
		return
	}
	rows := []operationRow{}
	events := []operationEventRow{}
	now := time.Now()
	var updated int64
	if v := scheduleSnapshot.Load(); v != nil && v.ops != nil && p.Revision == v.ops.policy.Revision {
		updated = v.at.Unix()
		hidden := map[exitKey]bool{}
		for key, e := range v.exits {
			for id := range e.paths {
				if _, ok := nodes[id]; !ok {
					hidden[key] = true
					break
				}
			}
		}
		for k, r := range v.ops.routes {
			n, ok := names(k)
			if !ok || hidden[exitKey{k.group, k.node}] || now.Unix()-r.UpdatedAt >= int64(scheduleTTL/time.Second) {
				continue
			}
			rows = append(rows, operationRow{r, n, k.source, k.group, k.node, k.transport})
		}
		sort.Slice(rows, func(i, j int) bool {
			a, b := rows[i], rows[j]
			if a.SourceID != b.SourceID {
				return a.SourceID < b.SourceID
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
	var log []OperationEvent
	if dbFail(c, db.Order("at DESC, id DESC").Limit(100).Find(&log).Error) {
		return
	}
	for _, e := range log {
		if n, ok := names(opKey{e.SourceID, e.GroupID, e.NodeID, e.Transport}); ok {
			events = append(events, operationEventRow{e, n})
		}
	}
	c.JSON(200, gin.H{"now": now.Unix(), "updated_at": updated, "policy": p, "groups": choices, "routes": rows, "events": events})
}
