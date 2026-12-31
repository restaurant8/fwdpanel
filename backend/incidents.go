package main

import (
	"fmt"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Incident 只保存故障本身和定位所需的编号。展示时再按当前权限解析节点名。
// OpenKey 在恢复时置 NULL，让同一线路能有多次历史事件，同时最多只有一次未恢复。
type Incident struct {
	ID             uint     `gorm:"primaryKey" json:"id"`
	OpenKey        *string  `gorm:"size:128;uniqueIndex" json:"-"`
	Kind           string   `gorm:"size:8" json:"kind"`
	NodeID         uint     `gorm:"index:idx_incident_source,priority:1" json:"node_id"`
	SourceGroupID  uint     `json:"source_group_id"`
	GroupID        uint     `json:"group_id"`
	TargetID       uint     `json:"target_id"`
	Transport      string   `gorm:"size:8" json:"transport"`
	Backup         bool     `json:"backup"`
	State          string   `gorm:"size:16" json:"state"`
	Severity       string   `gorm:"size:16" json:"severity"`
	Reason         string   `gorm:"size:128" json:"reason"`
	StartedAt      int64    `gorm:"index;index:idx_incident_source,priority:2" json:"started_at"`
	LastSeenAt     int64    `json:"last_seen_at"`
	EndedAt        int64    `gorm:"index" json:"ended_at"`
	Stale          bool     `json:"stale"`
	PeakFailures   *int     `json:"peak_failures"`
	PeakLatencyMS  *float64 `json:"peak_latency_ms"`
	PeakFailurePct *float64 `json:"peak_failure_pct"`
	PeakLossPct    *float64 `json:"peak_loss_pct"`
}

type incidentKey struct {
	source, sourceGroup uint
	routeID
}

func (e Incident) key() incidentKey {
	return incidentKey{e.NodeID, e.SourceGroupID, routeID{e.GroupID, e.TargetID, e.Transport == "udp", e.Backup}}
}

func (e *Incident) start(at int64) {
	key := fmt.Sprintf("%d/%d/%d/%d/%s/%t", e.NodeID, e.SourceGroupID, e.GroupID, e.TargetID, e.Transport, e.Backup)
	e.OpenKey, e.StartedAt = &key, at
}

func (e *Incident) close(at int64, state string) {
	e.OpenKey, e.EndedAt, e.State, e.Stale = nil, at, state, false
}

func incidentPeak[T int | float64](previous *T, value T) *T {
	if previous == nil || value > *previous {
		return &value
	}
	return previous
}

func (e *Incident) observeRoute(m routeMetric, at time.Time, active bool) {
	e.State, e.LastSeenAt, e.Stale = m.State, at.Unix(), false
	// 保留最严重的一次状态。半开探测成功后仍要等节点明确上报 healthy。
	switch m.State {
	case "down":
		e.Severity, e.Reason = "down", "线路熔断"
	case "degraded":
		if e.Severity != "down" {
			e.Severity, e.Reason = "degraded", "线路质量下降"
		}
	case "recovering":
		if e.Severity == "" {
			e.Severity, e.Reason = "recovering", "线路进入恢复确认阶段"
		}
	}
	e.PeakFailures = incidentPeak(e.PeakFailures, m.ConsecutiveFailures)
	// 被动熔断也能触发事件。缺少近期主动探测时不填入虚假的 0%。
	p := routeObservation(at, m, active)
	if p.Count[0] > 0 {
		e.PeakLatencyMS = incidentPeak(e.PeakLatencyMS, p.Sum[0])
	}
	if p.Count[2] > 0 {
		e.PeakLossPct = incidentPeak(e.PeakLossPct, p.Sum[2])
	}
	if p.Count[3] > 0 {
		e.PeakFailurePct = incidentPeak(e.PeakFailurePct, p.Sum[3])
	}
}

// 只保留上轮在线的节点，避免将启动前已停止上报的旧节点当作新故障。
// 已经开启的事件每轮从数据库读取，服务重启或写入失败后也能接续。
var incidentWatch struct {
	sync.Mutex
	pool   gorm.ConnPool
	online map[uint]uint
}

func trackIncidents(tx *gorm.DB, now time.Time, nodes []Node, routes map[uint]*routeLive) error {
	incidentWatch.Lock()
	defer incidentWatch.Unlock()
	if incidentWatch.pool != tx.Config.ConnPool {
		incidentWatch.pool, incidentWatch.online = tx.Config.ConnPool, nil
	}
	var pending []Incident
	if err := tx.Where("ended_at = 0").Find(&pending).Error; err != nil {
		return err
	}
	open := make(map[incidentKey]Incident, len(pending))
	for _, e := range pending {
		open[e.key()] = e
	}
	online := make(map[uint]uint, len(nodes))
	membership := make(map[uint]uint, len(nodes))
	for _, n := range nodes {
		membership[n.ID] = n.GroupID
	}
	var created, changed []Incident
	for _, n := range nodes {
		if n.ID == 0 || n.GroupID == 0 || n.LastSeen.IsZero() || n.LastSeen.After(now) {
			continue
		}
		key := incidentKey{source: n.ID, sourceGroup: n.GroupID}
		e, exists := open[key]
		delete(open, key)
		if now.Sub(n.LastSeen) >= nodeOnlineWindow {
			if exists {
				// 离线节点没有新心跳，限制重复写盘的频率。
				if e.Stale || now.Unix()-e.LastSeenAt >= 10 {
					e.LastSeenAt, e.Stale = max(now.Unix(), e.LastSeenAt), false
					changed = append(changed, e)
				}
			} else if incidentWatch.online[n.ID] == n.GroupID {
				e = Incident{Kind: "node", NodeID: n.ID, SourceGroupID: n.GroupID, State: "offline", Severity: "offline",
					Reason: fmt.Sprintf("超过 %d 秒未收到节点心跳", int(nodeOnlineWindow.Seconds())), LastSeenAt: now.Unix()}
				e.start(now.Unix())
				created = append(created, e)
			}
			continue
		}
		online[n.ID] = n.GroupID
		if exists && n.LastSeen.Unix() >= e.LastSeenAt {
			e.close(n.LastSeen.Unix(), "online")
			changed = append(changed, e)
		}
		l := routes[n.ID]
		if !historyRouteFresh(now, l) {
			continue
		}
		at := l.updated.Unix()
		for _, m := range l.metrics {
			if m.GroupID == 0 || (m.NodeID != 0 && membership[m.NodeID] != m.GroupID) ||
				(m.Transport != "tcp" && m.Transport != "udp") {
				continue
			}
			key.routeID = routeID{m.GroupID, m.NodeID, m.Transport == "udp", m.Backup}
			if _, allowed := l.allowed[key.routeID]; !allowed {
				continue
			}
			event, exists := open[key]
			if at < event.LastSeenAt {
				continue
			}
			previous := event
			switch m.State {
			case "healthy":
				if !exists {
					continue
				}
				event.close(at, "healthy")
			case "down", "degraded", "recovering":
				if !exists {
					event = Incident{Kind: "route", NodeID: n.ID, SourceGroupID: n.GroupID, GroupID: m.GroupID,
						TargetID: m.NodeID, Transport: m.Transport, Backup: m.Backup}
					event.start(at)
				}
				event.observeRoute(m, l.updated, l.active)
			default:
				continue
			}
			delete(open, key)
			if !exists {
				created = append(created, event)
			} else if event != previous {
				changed = append(changed, event)
			}
		}
	}
	// 没有新证据的事件保持未结束。截断快照、撤销线路或删除节点都不代表恢复。
	for _, e := range open {
		if !e.Stale {
			e.Stale = true
			changed = append(changed, e)
		}
	}
	if len(changed)+len(created) > 0 {
		err := tx.Transaction(func(t *gorm.DB) error {
			// 每批参数数目也适用于限制为 999 个绑定参数的 SQLite。
			if len(changed) > 0 {
				if err := t.Clauses(clause.OnConflict{UpdateAll: true}).CreateInBatches(&changed, 40).Error; err != nil {
					return err
				}
			}
			if len(created) > 0 {
				return t.CreateInBatches(&created, 40).Error
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	incidentWatch.online = online
	return nil
}

func pruneIncidents(tx *gorm.DB, cutoff time.Time) error {
	cond := "(ended_at > 0 AND ended_at < ?) OR (ended_at = 0 AND stale = ? AND last_seen_at < ?)"
	args := []any{cutoff.Unix(), true, cutoff.Unix()}
	for {
		var ids []uint64
		if err := tx.Model(&Incident{}).Where(cond, args...).Limit(400).Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		if err := tx.Where(cond, args...).Delete(&Incident{}, ids).Error; err != nil {
			return err
		}
	}
}
