package main

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
)

// 控制操作与派发在同一把准入锁内更改计划。只把本次实际改变的行写回。
// 已提交的 sent 项无论断线还是面板重启都不重新投递。
func editRollout(tx *gorm.DB, id uint64, now int64, fn func(*gorm.DB, *RolloutPlan) error) (RolloutPlan, error) {
	serviceMu.Lock()
	defer serviceMu.Unlock()
	var p RolloutPlan
	err := tx.Transaction(func(t *gorm.DB) error {
		if err := t.First(&p, id).Error; err != nil {
			return err
		}
		if err := t.Where("plan_id = ?", id).Order("id").Find(&p.Items).Error; err != nil {
			return err
		}
		before := slices.Clone(p.Items)
		oldState, oldMessage, oldNext := p.State, p.Message, p.NextAt
		if err := fn(t, &p); err != nil {
			return err
		}
		changed := p.State != oldState || p.Message != oldMessage || p.NextAt != oldNext
		for i, item := range p.Items {
			if item != before[i] {
				if err := t.Save(&p.Items[i]).Error; err != nil {
					return err
				}
				changed = true
			}
		}
		if changed {
			p.UpdatedAt = now
			return t.Save(&p).Error
		}
		return nil
	})
	return p, err
}

func controlRollout(tx *gorm.DB, u *User, id uint64, action string, now int64) (RolloutPlan, error) {
	plan, err := editRollout(tx, id, now, func(t *gorm.DB, p *RolloutPlan) error {
		nodes, _, err := visibleHistoryNodes(t, u)
		if err != nil {
			return err
		}
		for _, i := range p.Items {
			if n, ok := nodes[i.NodeID]; !ok || n.GroupID != i.GroupID {
				return gorm.ErrRecordNotFound
			}
		}
		switch {
		case action == "pause" && p.State == "running":
			p.State, p.PausedAt, p.Message = "paused", now, "已暂停后续批次，已发任务继续收集回执"
		case action == "resume" && p.State == "paused":
			delta := max(int64(0), now-p.PausedAt)
			for i := range p.Items {
				item := &p.Items[i]
				if item.pending() && item.WaitSince != 0 {
					item.WaitSince += delta
				}
			}
			p.State, p.PausedAt, p.Message = "running", 0, "已继续，等待重新检查"
		case action == "cancel" && (p.State == "running" || p.State == "paused"):
			p.State = "cancelling"
			p.settle(now)
		default:
			return fmt.Errorf("%w，计划状态已变更", errRolloutUnavailable)
		}
		return nil
	})
	rolloutWake.afterCommit(err)
	return plan, err
}

// settle 的返回值指明当前能否准备下一批。任一失败都阻止后继，即便操作员同时取消或暂停。
func (p *RolloutPlan) settle(now int64) bool {
	busy, failed, remaining := false, false, false
	var completed int64
	for _, item := range p.Items {
		busy = busy || item.executing()
		failed = failed || item.bad()
		remaining = remaining || item.pending()
		if item.State == "succeeded" {
			completed = max(completed, item.FinishedAt)
		}
	}
	p.NextAt = 0
	switch {
	case p.State == "cancelling" || failed:
		why := "管理员取消未执行的任务"
		if strings.HasPrefix(p.Message, rolloutScopeLost) {
			why = rolloutScopeLost
		} else if failed {
			why = "前序任务未通过，已停止后续批次"
		}
		for i := range p.Items {
			if p.Items[i].pending() {
				p.Items[i].finish("cancelled", why, now)
			}
		}
		if busy {
			p.State, p.Message = "cancelling", why+"，等待已发任务完成"
		} else if failed {
			p.State, p.Message = "failed", "计划未通过，请核对各节点结果和回滚状态"
		} else {
			p.State, p.Message = "cancelled", why
		}
	case !remaining && !busy:
		p.State, p.Message = "succeeded", "全部节点已确认完成"
	case p.State == "paused":
		return false
	case busy:
		p.Message = "正在等待本批节点确认结果"
	case completed > 0 && completed+int64(p.IntervalSec) > now:
		p.NextAt = completed + int64(p.IntervalSec)
		p.Message = "本批已通过，等待批次间隔"
	default:
		return true
	}
	return false
}

func (p *RolloutPlan) nextBatch() []*RolloutItem {
	var out []*RolloutItem
	for j := range p.Items {
		item := &p.Items[j]
		if !item.pending() {
			continue
		}
		if len(out) > 0 && item.Batch < out[0].Batch {
			out = nil
		}
		if len(out) == 0 || item.Batch == out[0].Batch {
			out = append(out, item)
		}
	}
	return out
}

// 一整批同时通过复检才可以下发。在线状态暂时失效可以等待，进程更换则必须由管理员重新确认。
func (p *RolloutPlan) ready(batch []*RolloutItem, rows map[uint]serviceNode, now int64) bool {
	ready := true
	for _, item := range batch {
		if item.WaitSince == 0 {
			item.WaitSince = now
		}
		n, ok := rows[item.NodeID]
		var wait, stop string
		switch {
		case !ok || item.GroupID != n.GroupID:
			stop = "节点已移除或不可见"
		case p.Action == "upgrade" && p.TargetVersion != nodeVersion:
			stop = "面板目标版本已变更"
		case !n.Connected || !n.Online || n.Boot == "" || n.State == "stale":
			wait = "等待控制连接和有效上报"
		case n.Boot != item.Boot || n.Version != item.FromVersion:
			stop = "节点进程或版本已变更，请重新确认"
		case !n.CanRefresh:
			wait = "等待节点结束其他操作"
		case p.Action == "restart" && !n.RestartEnabled:
			stop = "节点已撤销重启授权"
		case p.Action == "restart" && !n.CanRestart:
			wait = "等待重启间隔或同组任务结束"
		case p.Action == "upgrade" && n.groupBusy:
			wait = "等待同组维护结束"
		case p.Action == "upgrade" && n.Arch != item.Arch:
			stop = "节点架构已变化"
		case p.Action == "upgrade" && upgradeProblem(n) != "":
			stop = upgradeProblem(n)
		case p.Action == "upgrade" && n.Draining > 0:
			wait = fmt.Sprintf("上一版本仍在转发 %d 个连接", n.Draining)
		case p.Action != "refresh" && n.Active > 0 && !(p.Action == "upgrade" && n.HotUpgrade):
			wait = fmt.Sprintf("等待 %d 个活动会话自然结束", n.Active)
		}
		switch {
		case stop != "":
			item.finish("failed", stop, now)
			ready = false
		case now-item.WaitSince >= int64(p.WaitSec):
			if wait != "" {
				item.finish("timeout", wait+"，已超时", now)
				ready = false
			} else {
				item.State, item.Message = "waiting", "已就绪，等待同批节点"
			}
		case wait != "":
			item.State, item.Message = "waiting", wait
			ready = false
		default:
			item.State, item.Message = "waiting", "已就绪，等待同批节点"
		}
	}
	if !ready {
		p.Message = fmt.Sprintf("第 %d 批等待就绪", batch[0].Batch)
		p.settle(now)
	}
	return ready
}

var upgradeReasons = map[string]string{
	"handoff":       "接管条件变化或候选进程验证失败，原进程继续服务",
	"changed":       "验证期间配置发生变化，已取消接管",
	"active":        "检测到活动会话或尚未上报的流量",
	"busy":          "节点正在执行其他维护操作",
	"disabled":      "本机未授权或安装条件不满足",
	"stale":         "控制连接或进程已变化",
	"invalid":       "升级参数无效",
	"download":      "下载升级包失败",
	"size":          "程序大小不匹配",
	"sha256":        "升级包摘要不匹配",
	"architecture":  "程序架构或类型不符",
	"storage":       "程序或安装目录已变化，或无法写入",
	"launch":        "候选进程未能启动",
	"wrong_version": "候选进程版本不匹配",
	"wrong_uid":     "节点身份不匹配",
	"listener":      "候选节点监听异常",
	"timeout":       "候选进程未及时上线",
	"disconnected":  "同步或控制连接中断",
	"exit":          "候选进程异常退出",
	"commit":        "无法提交新程序，请核对安装文件",
	"failed":        "节点拒绝或未完成升级",
}

func upgradeReason(reason string) string {
	if msg := upgradeReasons[reason]; msg != "" {
		return msg
	}
	return "节点未通过验证"
}

// 原进程的回执只能确认接单或拒绝。成功和回滚须从新连接取得独立证据。
func receiveRolloutAck(tx *gorm.DB, nc *nodeConn, m ctlMsg, now int64) error {
	if m.T != "rollout_ack" || !serviceToken.MatchString(m.SID) || !serviceToken.MatchString(m.Boot) {
		return nil
	}
	serviceMu.Lock()
	defer serviceMu.Unlock()
	if getNodeConnection(nc.nodeID) != nc || nc.service.snapshot().Boot != m.Boot {
		return nil
	}
	q := tx.Model(&RolloutItem{}).Where("node_id=? AND group_id=? AND request=? AND boot=? AND deadline>? AND state IN ?", nc.nodeID, nc.groupID, m.SID, m.Boot, now, []string{"sent", "verifying"})
	switch m.D {
	case "accepted", "staging":
		return q.Updates(map[string]any{"state": "verifying", "message": "节点已接受，正在准备新程序"}).Error
	case "active", "busy", "disabled", "stale", "invalid", "failed":
		reason := m.D
		if m.D == "failed" && m.Service != nil && m.Service.Boot == m.Boot && m.Service.UpgradeID == m.SID && m.Service.UpgradeState == "failed" {
			reason = m.Service.UpgradeReason
		}
		return q.Updates(map[string]any{"state": "failed", "message": upgradeReason(reason), "finished_at": now}).Error
	}
	return nil
}

func (item *RolloutItem) reconcile(t *gorm.DB, p *RolloutPlan, now int64) error {
	if p.Action != "upgrade" {
		var j ServiceJob
		err := t.Where("id=? AND node_id=? AND group_id=? AND action=?", item.JobID, item.NodeID, item.GroupID, p.Action).First(&j).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			item.finish("failed", "已关联的运维任务不存在，请核实实际状态", now)
			return nil
		}
		if err != nil {
			return err
		}
		switch j.State {
		case "succeeded", "failed", "timeout":
			item.finish(j.State, j.Message, now)
			return nil
		case "accepted":
			item.State, item.Message = "verifying", j.Message
		}
	}
	if now >= item.Deadline {
		item.finish("timeout", "未在时限内确认最终结果，请核实节点实际状态", now)
		return nil
	}
	if p.Action != "upgrade" {
		return nil
	}
	nc := getNodeConnection(item.NodeID)
	if nc == nil || nc.groupID != item.GroupID {
		return nil
	}
	o := nc.service.snapshot()
	if o.UpgradeID != item.Request || o.Arch != item.Arch || !o.fresh(now) || o.at < item.StartedAt {
		return nil
	}
	switch o.UpgradeState {
	case "failed":
		if o.Boot == item.Boot {
			item.finish("failed", upgradeReason(o.UpgradeReason), now)
		}
	case "staging", "verifying":
		item.State, item.Message = "verifying", "正在校验升级包并等待新进程"
		if o.UpgradeState == "verifying" && o.Boot != item.Boot {
			item.Message = "候选进程已上线，正在持续验证健康状态"
		}
	case "succeeded", "rolled_back":
		if o.Boot == item.Boot {
			return nil
		}
		var n Node
		err := t.Select("version").Where("id=? AND group_id=?", item.NodeID, item.GroupID).First(&n).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			item.finish("failed", "节点已移除，请核实实际状态", now)
			return nil
		}
		if err != nil {
			return err
		}
		if o.UpgradeState == "rolled_back" && n.Version == item.FromVersion {
			msg := "已恢复原版本，" + upgradeReason(o.UpgradeReason)
			if o.Faults != 0 {
				msg += "，仍有监听异常"
			}
			item.finish("rolled_back", msg, now)
		} else if o.UpgradeState == "succeeded" && n.Version == p.TargetVersion && now-item.StartedAt >= int64(p.VerifySec) {
			if o.Faults != 0 {
				item.finish("failed", "已提交新版，但复检发现监听异常，请核实节点状态", now)
			} else {
				msg := "新程序已提交，版本、同步和监听已确认"
				if o.Draining > 0 {
					msg = fmt.Sprintf("新版已接管，切换时旧进程仍在转发 %d 个连接", o.Draining)
				}
				item.finish("succeeded", msg, now)
			}
		}
	}
	return nil
}

func deliverUpgrade(tx *gorm.DB, nc *nodeConn, item RolloutItem, spec upgradeSpec) {
	m := ctlMsg{T: "rollout", SID: item.Request, Boot: item.Boot, Upgrade: &spec}
	attempted, writeErr := nc.sendWhen(m, func() bool {
		tx, cancel := dispatchDB(tx)
		defer cancel()
		if !rolloutCanSend(tx, item.PlanID, item.NodeID, item.Request, 0) {
			return false
		}
		now := time.Now().Unix()
		o := nc.service.snapshot()
		return getNodeConnection(item.NodeID) == nc && nc.groupID == item.GroupID && o.fresh(now) && now-item.StartedAt <= 10 &&
			o.Boot == item.Boot && o.UpgradeEnabled && o.Faults == 0 && o.Draining == 0 && o.Arch == item.Arch &&
			(spec.Hot && o.HotUpgrade || !spec.Hot && o.Active == 0)
	})
	if !attempted {
		now := time.Now().Unix()
		serviceMu.Lock()
		err := tx.Model(&RolloutItem{}).Where("id=? AND request=? AND state=?", item.ID, item.Request, "sent").Updates(map[string]any{"state": "failed", "message": "派发前授权、管理范围或节点状态变化，已停止升级", "finished_at": now}).Error
		serviceMu.Unlock()
		if err != nil {
			log.Printf("记录节点 #%d 取消派发失败: %v", item.NodeID, err)
		}
		return
	}
	if writeErr != nil {
		log.Printf("节点 #%d 升级指令发送结果不确定，等待回执", item.NodeID)
	}
}

func stepRollout(tx *gorm.DB, id uint64, now int64) ([]func(), error) {
	var sends []func()
	plan, err := editRollout(tx, id, now, func(t *gorm.DB, p *RolloutPlan) error {
		if !slices.Contains(openPlans, p.State) {
			return nil
		}
		for i := range p.Items {
			if p.Items[i].executing() {
				if err := p.Items[i].reconcile(t, p, now); err != nil {
					return err
				}
			}
		}
		if p.State == "running" || p.State == "paused" {
			// 已完成、正在执行、尚未执行的节点共同组成原审批范围。
			valid, err := rolloutScope(t, p, now)
			if err != nil {
				return err
			}
			if !valid {
				p.State, p.Message = "cancelling", rolloutScopeLost
			}
		}
		if !p.settle(now) {
			return nil
		}
		rows, err := fleetForRollout(t, &User{Admin: true}, now, false, p.ID)
		if err != nil {
			return err
		}
		byID := byServiceID(rows)
		batch := p.nextBatch()
		if len(batch) == 0 || !p.ready(batch, byID, now) {
			return nil
		}
		for _, item := range batch {
			n := byID[item.NodeID]
			item.State, item.Message, item.StartedAt = "sent", "已派发，等待节点回执", now
			if p.Action == "upgrade" {
				item.Request, item.Deadline = randHex(16), now+210+int64(p.VerifySec)
				spec := upgradeSpec{Hot: n.HotUpgrade, Version: p.TargetVersion, Arch: item.Arch, SHA256: item.Digest, Size: item.Size, VerifySec: p.VerifySec}
				sends = append(sends, func() { deliverUpgrade(tx, n.nc, *item, spec) })
			} else {
				d, err := reserveService(t, n, serviceCommand{Action: p.Action, Boot: item.Boot}, p.Operator, false, now)
				if err != nil {
					return err
				}
				d.planID = p.ID
				item.JobID, item.Deadline = d.job.ID, d.job.Deadline
				sends = append(sends, func() { d.deliver(tx) })
			}
		}
		p.Message = fmt.Sprintf("正在执行第 %d 批", batch[0].Batch)
		return nil
	})
	if len(sends) > 0 && plan.Action != "upgrade" {
		serviceWake.afterCommit(err)
	}
	if err != nil {
		return nil, err
	}
	return sends, nil
}

func pruneRollouts(tx *gorm.DB, now time.Time) error {
	return tx.Transaction(func(t *gorm.DB) error {
		old := func() *gorm.DB {
			return t.Where("state NOT IN ? AND updated_at < ?", openPlans, now.AddDate(0, 0, -31).Unix())
		}
		if err := t.Where("plan_id IN (?)", old().Model(&RolloutPlan{}).Select("id")).Delete(&RolloutItem{}).Error; err != nil {
			return err
		}
		return old().Delete(&RolloutPlan{}).Error
	})
}

func rolloutLoop(tx *gorm.DB) {
	var prune time.Time
	for {
		now := time.Now()
		if !now.Before(prune) {
			if err := pruneRollouts(tx, now); err != nil {
				log.Printf("清理批量管理记录失败: %v", err)
			}
			prune = now.Add(time.Hour)
		}
		var ids []uint64
		interval := time.Second
		if err := tx.Model(&RolloutPlan{}).Where("state IN ?", openPlans).Order("id").Pluck("id", &ids).Error; err != nil {
			log.Printf("查询节点计划失败: %v", err)
		} else if len(ids) == 0 && lightMode() {
			interval = maintenanceIdleInterval
		} else {
			for _, id := range ids {
				sends, err := stepRollout(tx, id, time.Now().Unix())
				if err != nil {
					log.Printf("执行节点计划 #%d 失败: %v", id, err)
					continue
				}
				for _, send := range sends {
					go send()
				}
			}
		}
		rolloutWake.wait(interval)
	}
}
