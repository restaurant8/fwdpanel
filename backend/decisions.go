package main

import (
	"encoding/json"
	"regexp"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 成功建立业务连接时的数值快照。没有自由文本、目的地址或控制凭据。
type routeDecision struct {
	OpsPct                int     `json:"ops_pct,omitempty"`
	AlternateOpsPct       int     `json:"alternate_ops_pct,omitempty"`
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
	Weight                int     `json:"weight"`
	AlternateBPS          int64   `json:"alternate_bps"`
	AlternateActive       int     `json:"alternate_active"`
	AlternateReserveBPS   int64   `json:"alternate_reserve_bps"`
	AlternateCapacityMbps float64 `json:"alternate_capacity_mbps"`
	AlternateLatencyMS    float64 `json:"alternate_latency_ms"`
	AlternateRiskPct      float64 `json:"alternate_risk_pct"`
	AlternateWeight       int     `json:"alternate_weight"`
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
}

type ScheduleDecision struct {
	ID       uint64 `gorm:"primaryKey"`
	SourceID uint   `gorm:"uniqueIndex:idx_decision_source"`
	EventKey string `gorm:"size:48;uniqueIndex:idx_decision_source"`
	At       int64  `gorm:"index"`
	Data     string `gorm:"type:text"`
}

const (
	decisionLimit     = 2048
	decisionRetention = 24 * time.Hour
)

var decisionKeyRE = regexp.MustCompile("^[a-zA-Z0-9-]{1,48}$")

func (d *routeDecision) valid(l *routeLive, now time.Time) bool {
	if l == nil || !l.globalCapable || d.RuleID == 0 || d.GroupID == 0 || !decisionKeyRE.MatchString(d.ID) ||
		d.At < now.Add(-decisionRetention).Unix() || d.At > now.Unix()+30 || d.Transport != "tcp" && d.Transport != "udp" {
		return false
	}
	if d.OpsPct < 0 || d.OpsPct > 100 || d.AlternateOpsPct < 0 || d.AlternateOpsPct > 100 ||
		(d.OpsPct != 0 || d.AlternateOpsPct != 0) && (!l.opsCapable || d.Mode != "global") ||
		d.AlternateID == 0 && d.AlternateOpsPct != 0 {
		return false
	}
	groups := l.globalRules[d.RuleID]
	group := groups[0]
	if d.Backup {
		group = groups[1]
	}
	key := routeID{d.GroupID, d.NodeID, d.Transport == "udp", d.Backup}
	if group != d.GroupID || l.allowed[key].schedule != "global" {
		return false
	}
	if d.AlternateID != 0 {
		key.node = d.AlternateID
		if d.NodeID == d.AlternateID || l.allowed[key].schedule != "global" {
			return false
		}
	}
	if d.Candidates < 1 || d.Candidates > len(l.allowed) || (d.Candidates > 1) != (d.AlternateID != 0) {
		return false
	}
	switch d.Mode {
	case "local":
		if (d.Reason != "missing" && d.Reason != "expired") || d.Sources != 0 || d.OtherBPS != 0 || d.OtherActive != 0 || d.ReserveBPS != 0 || d.RiskPct != 0 || d.AlternateReserveBPS != 0 || d.AlternateRiskPct != 0 {
			return false
		}
	case "global":
		if d.Sources <= 0 || d.Sources > 1_000_000 {
			return false
		}
		switch d.Reason {
		case "cost", "tie":
			if d.Candidates < 2 || d.Cost > d.AlternateCost || (d.Reason == "tie") != (d.Cost == d.AlternateCost) {
				return false
			}
		case "only":
			if d.Candidates != 1 {
				return false
			}
		case "trial":
		default:
			return false
		}
	default:
		return false
	}
	return d.Cost >= 0 && d.Cost <= 1e24 && d.AlternateCost >= 0 && d.AlternateCost <= 1e24 &&
		d.LatencyMS >= 0 && d.LatencyMS <= 600000 && d.CapacityMbps >= 0 && d.CapacityMbps <= 1_000_000 &&
		d.LocalBPS >= 0 && d.LocalBPS <= 2*maxReportedRate && d.LocalActive >= 0 && d.LocalActive <= 2*maxReportedActive &&
		d.OtherBPS >= 0 && d.OtherBPS <= 1e16 && d.OtherActive >= 0 && d.OtherActive <= 2_000_000_000 &&
		d.Weight >= 0 && d.Weight <= 65535 && d.AlternateWeight >= 0 && d.AlternateWeight <= 65535 &&
		d.AlternateBPS >= 0 && d.AlternateBPS <= 1e16 && d.AlternateActive >= 0 && d.AlternateActive <= 2_000_000_000 &&
		d.AlternateReserveBPS >= 0 && d.AlternateReserveBPS <= 1e16 && d.AlternateCapacityMbps >= 0 && d.AlternateCapacityMbps <= 1_000_000 &&
		d.AlternateLatencyMS >= 0 && d.AlternateLatencyMS <= 600000 && d.AlternateRiskPct >= 0 && d.AlternateRiskPct <= 100 &&
		d.ReserveBPS >= 0 && d.ReserveBPS <= 1e16 && d.RiskPct >= 0 && d.RiskPct <= 100
}

type decisionKey struct {
	source uint
	id     string
}
type decisionJournal struct {
	mu      sync.Mutex
	pending []ScheduleDecision
	seen    map[decisionKey]bool
	recent  [decisionLimit]decisionKey
	next    int
}

var decisions decisionJournal

// 同一批会从 HTTP 和控制通道反复到达。在内存中去重、限量，数据库唯一索引
// 处理重启后的重放。队列满时允许舍弃样本，不在控制通道中等待数据库写入。
func (j *decisionJournal) accept(source uint, l *routeLive, rows []routeDecision, now time.Time) {
	for _, d := range rows[:min(16, len(rows))] {
		if !d.valid(l, now) {
			continue
		}
		k := decisionKey{source, d.ID}
		j.mu.Lock()
		if j.seen == nil {
			j.seen = map[decisionKey]bool{}
		}
		if !j.seen[k] && len(j.pending) < decisionLimit {
			d.At = min(d.At, now.Unix())
			data, _ := json.Marshal(d)
			j.pending = append(j.pending, ScheduleDecision{SourceID: source, EventKey: d.ID, At: d.At, Data: string(data)})
			delete(j.seen, j.recent[j.next])
			j.recent[j.next] = k
			j.next = (j.next + 1) % len(j.recent)
			j.seen[k] = true
		}
		j.mu.Unlock()
	}
}

func (j *decisionJournal) flush(tx *gorm.DB) error {
	j.mu.Lock()
	batch := j.pending
	j.pending = nil
	j.mu.Unlock()
	if len(batch) == 0 {
		return nil
	}
	err := tx.Transaction(func(t *gorm.DB) error {
		if err := t.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&batch, 100).Error; err != nil {
			return err
		}
		var bound []ScheduleDecision
		if err := t.Select("id", "at").Order("at DESC, id DESC").Offset(decisionLimit - 1).Limit(1).Find(&bound).Error; err != nil {
			return err
		}
		if len(bound) != 0 {
			if err := t.Where("at < ? OR (at = ? AND id < ?)", bound[0].At, bound[0].At, bound[0].ID).Delete(&ScheduleDecision{}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		j.mu.Lock()
		for _, r := range batch {
			delete(j.seen, decisionKey{r.SourceID, r.EventKey})
		}
		j.mu.Unlock()
	}
	return err
}
