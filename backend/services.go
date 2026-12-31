package main

import (
	"fmt"
	"regexp"
	"sync"
	"time"

	"gorm.io/gorm"
)

// 管理能力来自已认证的控制连接，不根据节点版本或终端权限猜测。
// Boot 是单次进程启动标识。Receipt 是重启后新进程继承的任务回执，不发给浏览器。
type serviceReport struct {
	UninstallEnabled bool   `json:"uninstall_enabled,omitempty"`
	HotBlock         string `json:"hot_block,omitempty"`
	HotUpgrade       bool   `json:"hot_upgrade,omitempty"`
	Draining         int64  `json:"draining,omitempty"`
	Arch             string `json:"arch,omitempty"`
	UpgradeEnabled   bool   `json:"upgrade_enabled,omitempty"`
	UpgradeID        string `json:"upgrade_id,omitempty"`
	UpgradeState     string `json:"upgrade_state,omitempty"`
	UpgradeReason    string `json:"upgrade_reason,omitempty"`
	Boot             string `json:"boot"`
	Receipt          string `json:"receipt,omitempty"`
	UptimeSec        int64  `json:"uptime_sec"`
	SyncAgeSec       int64  `json:"sync_age_sec"`
	Generation       int64  `json:"generation"`
	Faults           int    `json:"faults"`
	Active           int    `json:"active"`
	RestartEnabled   bool   `json:"restart_enabled"`
}

var serviceToken = regexp.MustCompile("^[0-9a-f]{32}$")

const (
	serviceTTL        = 15 // 正常每 5 秒一报
	serviceMaxSyncAge = 60
	manualRestartGap  = 30
)

func (r serviceReport) valid() bool {
	return len(r.HotBlock) <= 240 && len(r.Arch) <= 32 && len(r.UpgradeState) <= 32 && len(r.UpgradeReason) <= 80 &&
		(r.UpgradeID == "" || serviceToken.MatchString(r.UpgradeID)) && serviceToken.MatchString(r.Boot) && (r.Receipt == "" || serviceToken.MatchString(r.Receipt)) &&
		r.UptimeSec >= 0 && r.UptimeSec <= 1<<40 && r.SyncAgeSec >= 0 && r.SyncAgeSec <= 1<<40 &&
		r.Generation >= 0 && r.Generation <= 1<<52 && r.Faults >= 0 && r.Faults <= 1<<24 &&
		r.Draining >= 0 && r.Draining <= int64(r.Active) && r.Active >= 0 && r.Active <= 1<<31-1
}

type serviceObservation struct {
	serviceReport
	at, since int64
	episode   string
}

func (o serviceObservation) fresh(now int64) bool {
	return o.Generation > 0 && now >= o.at && now-o.at < serviceTTL && o.SyncAgeSec+now-o.at < serviceMaxSyncAge
}

type serviceSession struct {
	mu          sync.Mutex
	current     serviceObservation
	receiptDone bool
}

func (s *serviceSession) snapshot() serviceObservation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

// 重连、采样缺口、新进程、同步长时间失败都会切断故障观察期。
func (s *serviceSession) observe(r serviceReport, now int64) (serviceObservation, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.current
	if !r.valid() || old.Boot != "" && (old.Boot != r.Boot || old.Generation > r.Generation || old.UptimeSec > r.UptimeSec) {
		return serviceObservation{}, false
	}
	o := serviceObservation{serviceReport: r, at: now}
	if r.Faults > 0 && o.fresh(now) {
		o.since, o.episode = old.since, old.episode
		if o.episode == "" || !old.fresh(now) {
			o.since, o.episode = now, randHex(16)
		}
	}
	s.current = o
	return o, true
}

type ServicePolicy struct {
	NodeID      uint   `gorm:"primaryKey;autoIncrement:false" json:"-"`
	GroupID     uint   `json:"-"`
	ChangedAt   int64  `json:"-"`
	Revision    uint64 `json:"revision"`
	Enabled     bool   `json:"enabled"`
	AutoRestart bool   `json:"auto_restart"`
	HoldSec     int64  `json:"hold_sec"`
	VerifySec   int64  `json:"verify_sec"`
	CooldownSec int64  `json:"cooldown_sec"`
	MaxPerHour  int    `json:"max_per_hour"`
}

func defaultServicePolicy(n Node) ServicePolicy {
	return ServicePolicy{NodeID: n.ID, GroupID: n.GroupID, HoldSec: 60, VerifySec: 30, CooldownSec: 600, MaxPerHour: 2}
}

func (p ServicePolicy) valid() bool {
	return p.HoldSec >= 10 && p.HoldSec <= 1800 && p.VerifySec >= 5 && p.VerifySec <= 600 &&
		p.CooldownSec >= 60 && p.CooldownSec <= 86400 && p.MaxPerHour >= 1 && p.MaxPerHour <= 6
}

type ServiceJob struct {
	ID         uint64 `gorm:"primaryKey" json:"id"`
	NodeID     uint   `gorm:"index:idx_service_log" json:"node_id"`
	NodeName   string `json:"node_name"`
	GroupID    uint   `json:"group_id"`
	Action     string `gorm:"size:16;index:idx_service_recent" json:"action"`
	Source     string `gorm:"size:16" json:"source"`
	Operator   string `gorm:"size:64" json:"operator"`
	Force      bool   `json:"force"`
	State      string `gorm:"size:16;index:idx_service_deadline" json:"state"`
	Reason     string `gorm:"size:255" json:"reason"`
	Message    string `gorm:"size:255" json:"message"`
	CreatedAt  int64  `gorm:"autoCreateTime:false;index:idx_service_log;index:idx_service_recent" json:"created_at"`
	UpdatedAt  int64  `gorm:"autoUpdateTime:false" json:"updated_at"`
	Deadline   int64  `gorm:"index:idx_service_deadline" json:"deadline"`
	Request    string `gorm:"uniqueIndex;size:32" json:"-"`
	Boot       string `gorm:"size:32" json:"-"`
	Generation int64  `json:"-"`
	Revision   uint64 `json:"-"`
	Episode    string `gorm:"size:32" json:"-"`
}

func newServiceJob(n Node, action, actor string, now int64) ServiceJob {
	return ServiceJob{NodeID: n.ID, NodeName: n.Name, GroupID: n.GroupID, Action: action, Source: "manual",
		Operator: actor, CreatedAt: now, UpdatedAt: now, Request: randHex(16)}
}

var serviceErrors = map[string]string{
	"busy": "节点正在升级、卸载或执行其他任务", "disabled": "节点未授权重启", "active": "检测到活动会话，已取消重启",
	"stale": "进程已变化或指令过期", "failed": "节点未能完成操作", "invalid": "节点拒绝了无效指令",
}

// 只更新属于当前节点和设备组的未过期任务。旧连接、重放以及超时后的回执不能改写结果。
func receiveService(tx *gorm.DB, nc *nodeConn, m ctlMsg, now int64) error {
	s := &nc.service
	var obs serviceObservation
	if m.Service != nil {
		var ok bool
		obs, ok = s.observe(*m.Service, now)
		if !ok {
			return nil
		}
	} else {
		obs = s.snapshot()
	}
	// WebSocket 每条连接只有一个读循环。重启前收到 accepted 只代表即将执行。
	if !s.receiptDone && obs.Receipt != "" && obs.fresh(now) {
		state, message := "succeeded", "新进程已上线并完成配置同步，监听正常"
		if obs.Faults > 0 {
			state, message = "failed", fmt.Sprintf("新进程已上线，仍有 %d 项监听失败", obs.Faults)
		}
		q := pendingServiceJob(tx, nc, obs.Receipt, now).Where("action = ? AND boot <> ?", "restart", obs.Boot)
		if err := finishServiceJob(q, state, message, now); err != nil {
			return err
		}
		s.receiptDone = true
	}
	if m.T != "service_ack" || !serviceToken.MatchString(m.SID) || m.Boot != obs.Boot || obs.Boot == "" {
		return nil
	}
	q := pendingServiceJob(tx, nc, m.SID, now).Where("boot = ?", obs.Boot)
	switch m.D {
	case "accepted":
		return finishServiceJob(q.Where("action = ? AND state = ?", "restart", "pending"), "accepted", "节点已接受，等待新进程上线并完成同步", now)
	case "recovered":
		if m.Service == nil || !obs.fresh(now) || obs.Faults != 0 {
			return nil
		}
		return finishServiceJob(q.Where("action = ? AND source = ? AND generation < ?", "restart", "auto", obs.Generation), "succeeded", "执行前监听已恢复，未重启进程", now)
	case "refreshed":
		if m.Service == nil || !obs.fresh(now) {
			return nil
		}
		message := "已重新同步并应用配置，监听正常"
		if obs.Faults > 0 {
			message = fmt.Sprintf("配置已同步，仍有 %d 项监听失败", obs.Faults)
		}
		return finishServiceJob(q.Where("action = ? AND generation < ?", "refresh", obs.Generation), "succeeded", message, now)
	default:
		if text := serviceErrors[m.D]; text != "" {
			return finishServiceJob(q, "failed", text, now)
		}
	}
	return nil
}

func pendingServiceJob(tx *gorm.DB, nc *nodeConn, request string, now int64) *gorm.DB {
	return tx.Model(&ServiceJob{}).Where("node_id = ? AND group_id = ? AND request = ? AND deadline > ? AND state IN ?",
		nc.nodeID, nc.groupID, request, now, []string{"pending", "accepted"})
}

func finishServiceJob(q *gorm.DB, state, message string, now int64) error {
	return q.Updates(map[string]any{"state": state, "message": message, "updated_at": now}).Error
}

func expireServiceJobs(tx *gorm.DB, now int64) error {
	q := tx.Model(&ServiceJob{}).Where("state IN ? AND deadline <= ?", []string{"pending", "accepted"}, now)
	return finishServiceJob(q, "timeout", "未在时限内收到有效回执，请核对节点状态", now)
}

func pruneServiceJobs(tx *gorm.DB, now time.Time) error {
	if err := tx.Where("created_at < ?", now.AddDate(0, 0, -31).Unix()).Delete(&ServiceJob{}).Error; err != nil {
		return err
	}
	return tx.Where("NOT EXISTS (SELECT 1 FROM nodes WHERE nodes.id = service_policies.node_id AND nodes.group_id = service_policies.group_id)").Delete(&ServicePolicy{}).Error
}
