package main

import (
	"sort"
	"time"

	"gorm.io/gorm"
)

type serviceNode struct {
	HotBlock         string `json:"hot_block,omitempty"`
	UninstallEnabled bool   `json:"uninstall_enabled"`
	TerminalEnabled  bool   `json:"terminal_enabled"`
	HotUpgrade       bool   `json:"hot_upgrade,omitempty"`
	Draining         int64  `json:"draining,omitempty"`
	PlanID           uint64 `json:"plan_id"`
	Arch             string `json:"arch"`
	UpgradeEnabled   bool   `json:"upgrade_enabled"`
	groupBusy        bool
	ID               uint          `json:"id"`
	Name             string        `json:"name"`
	GroupID          uint          `json:"group_id"`
	GroupName        string        `json:"group_name"`
	Type             string        `json:"type"`
	Version          string        `json:"version"`
	Online           bool          `json:"online"`
	Connected        bool          `json:"connected"`
	LastSeen         int64         `json:"last_seen"`
	ReportedAt       int64         `json:"reported_at"`
	Boot             string        `json:"boot"`
	UptimeSec        int64         `json:"uptime_sec"`
	SyncAgeSec       int64         `json:"sync_age_sec"`
	Generation       int64         `json:"generation"`
	Faults           int           `json:"faults"`
	Active           int           `json:"active"`
	RestartEnabled   bool          `json:"restart_enabled"`
	CanRefresh       bool          `json:"can_refresh"`
	CanRestart       bool          `json:"can_restart"`
	State            string        `json:"state"`
	FaultSince       int64         `json:"fault_since"`
	CooldownUntil    int64         `json:"cooldown_until"`
	RestartsHour     int           `json:"restarts_hour"`
	Policy           ServicePolicy `json:"policy"`

	nc      *nodeConn
	episode string
	next    string
}

type serviceHistory struct {
	pending      bool
	groupPending bool
	groupLast    int64
	lastRestart  int64
	restarts     int
	refresh      ServiceJob
}

// 只有持续的新鲜监听异常能从观察进入重同步、复查和重启。
// 面板故障、上游丢包和无流量都不能作为重启进程的证据。
func evaluateService(n Node, group DeviceGroup, p ServicePolicy, nc *nodeConn, h serviceHistory, now int64) serviceNode {
	r := serviceNode{ID: n.ID, Name: n.Name, GroupID: n.GroupID, GroupName: group.Name, Type: group.Type,
		Version: n.Version, Policy: p, RestartsHour: h.restarts, State: "offline"}
	if !n.LastSeen.IsZero() {
		r.LastSeen = n.LastSeen.Unix()
		r.Online = now-r.LastSeen < int64(nodeOnlineWindow/time.Second)
	}
	if h.lastRestart+p.CooldownSec > now && h.lastRestart > 0 {
		r.CooldownUntil = h.lastRestart + p.CooldownSec
	}
	r.Connected = nc != nil && nc.groupID == n.GroupID
	if !r.Online || !r.Connected {
		if r.Online {
			r.State = "disconnected"
		}
		return r
	}
	o := nc.service.snapshot()
	r.nc, r.Boot, r.ReportedAt, r.Generation = nc, o.Boot, o.at, o.Generation
	r.HotUpgrade, r.Draining = o.HotUpgrade, o.Draining
	r.TerminalEnabled = getLive(n.ID).Terminal
	r.HotBlock, r.UninstallEnabled = o.HotBlock, o.UninstallEnabled && nc.serviceName != ""
	r.Arch, r.UpgradeEnabled, r.groupBusy = o.Arch, o.UpgradeEnabled, h.groupPending
	if o.Boot == "" {
		r.State = "unsupported"
		return r
	}
	r.RestartEnabled, r.Active, r.Faults = o.RestartEnabled, o.Active, o.Faults
	r.UptimeSec, r.SyncAgeSec = o.UptimeSec, o.SyncAgeSec+max(0, now-o.at)
	if !o.fresh(now) {
		r.State = "stale"
		return r
	}
	r.FaultSince, r.episode = o.since, o.episode
	if r.FaultSince > 0 && p.Enabled {
		r.FaultSince = max(r.FaultSince, p.ChangedAt)
	}
	if h.pending {
		r.State = "busy"
		return r
	}
	r.CanRefresh = true
	r.CanRestart = r.RestartEnabled && r.Draining == 0 && !h.groupPending && (h.lastRestart == 0 || now-h.lastRestart >= manualRestartGap)
	switch {
	case r.Faults == 0:
		r.State = "healthy"
	case !p.Enabled || !p.valid():
		r.State = "fault"
	case p.AutoRestart && h.restarts >= p.MaxPerHour:
		r.State = "limited"
	case r.CooldownUntil > now:
		r.State = "cooldown"
	case r.FaultSince == 0 || o.at-r.FaultSince < p.HoldSec:
		r.State = "observing"
	default:
		r.planRepair(h, now)
	}
	return r
}

func (r *serviceNode) planRepair(h serviceHistory, now int64) {
	p, check := r.Policy, h.refresh
	// 只接受本次故障、同一策略修订号、同一进程的主动复查。
	verified := check.State == "succeeded" && check.Episode == r.episode && check.Boot == r.Boot &&
		check.Revision == p.Revision && check.Generation < r.Generation && check.CreatedAt > h.lastRestart
	if verified && r.ReportedAt < check.UpdatedAt+p.VerifySec {
		r.State = "verifying"
		return
	}
	if verified && p.AutoRestart && now-check.UpdatedAt <= p.VerifySec+60 {
		if !r.RestartEnabled || r.Active > 0 {
			r.State = "blocked"
			return
		}
		if h.groupPending || h.groupLast > 0 && now-h.groupLast < manualRestartGap {
			r.State = "busy"
			return
		}
		if r.CanRestart {
			r.State, r.next = "verifying", "restart"
			return
		}
	}
	// 复查失败、仅同步或结果过期时限制重复同步频率，不能凭旧结果重启。
	if check.ID != 0 && check.UpdatedAt+p.CooldownSec > now {
		r.State, r.CooldownUntil = "cooldown", check.UpdatedAt+p.CooldownSec
		return
	}
	r.State, r.next = "observing", "refresh"
}

func serviceFleet(tx *gorm.DB, u *User, now int64, automatic bool) ([]serviceNode, error) {
	return fleetForRollout(tx, u, now, automatic, 0)
}

func fleetForRollout(tx *gorm.DB, u *User, now int64, automatic bool, own uint64) ([]serviceNode, error) {
	var settings []ServicePolicy
	q := tx
	if automatic {
		q = q.Where("enabled = ?", true)
	}
	if err := q.Find(&settings).Error; err != nil {
		return nil, err
	}
	if automatic && len(settings) == 0 {
		return nil, nil
	}
	policies := make(map[uint]ServicePolicy, len(settings))
	for _, p := range settings {
		policies[p.NodeID] = p
	}
	nodes, groups, err := visibleHistoryNodes(tx, u)
	if err != nil {
		return nil, err
	}
	var recent []ServiceJob
	// 最长冷却为一天。人工刷新结束后不再参与自愈节流。
	if err := tx.Select("id,node_id,group_id,action,state,created_at,updated_at,source,episode,boot,generation,revision").
		Where("created_at >= ? AND (action = ? OR source = ? OR state IN ?)", now-86400-90, "restart", "auto", []string{"pending", "accepted"}).
		Order("id ASC").Find(&recent).Error; err != nil {
		return nil, err
	}
	history := map[uint]serviceHistory{}
	groupBusy := map[uint]bool{}
	groupLast := map[uint]int64{}
	for _, job := range recent {
		if n, ok := nodes[job.NodeID]; !ok || n.GroupID != job.GroupID {
			continue
		}
		h := history[job.NodeID]
		running := job.State == "pending" || job.State == "accepted"
		h.pending = h.pending || running
		if job.Action == "restart" {
			groupBusy[job.GroupID] = groupBusy[job.GroupID] || running
			groupLast[job.GroupID] = max(groupLast[job.GroupID], job.CreatedAt)
			h.lastRestart = max(h.lastRestart, job.CreatedAt)
			if job.CreatedAt > now-3600 {
				h.restarts++
			}
		}
		if job.Action == "refresh" && job.Source == "auto" {
			h.refresh = job
		}
		history[job.NodeID] = h
	}
	var removing []uint
	if err := tx.Model(&NodeUninstall{}).Where("state = ? AND expires_at > ?", "pending", time.Unix(now, 0)).Pluck("node_id", &removing).Error; err != nil {
		return nil, err
	}
	for _, id := range removing {
		h := history[id]
		h.pending = true
		history[id] = h
	}
	reserved, err := rolloutReservations(tx, own, groupBusy)
	if err != nil {
		return nil, err
	}
	rows := make([]serviceNode, 0, len(nodes))
	for id, n := range nodes {
		p, ok := policies[id]
		if !ok || p.GroupID != n.GroupID {
			if automatic {
				continue
			}
			p = defaultServicePolicy(n)
		}
		h := history[id]
		h.groupPending, h.groupLast = groupBusy[n.GroupID], groupLast[n.GroupID]
		h.pending = h.pending || reserved[id] != 0
		row := evaluateService(n, groups[n.GroupID], p, getNodeConnection(id), h, now)
		row.PlanID = reserved[id]
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows, nil
}
