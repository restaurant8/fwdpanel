package main

import (
	"fmt"
	"log"
	"sync"
	"time"

	"gorm.io/gorm"
)

// 任务先入库再发给指定连接。自动巡检和管理员操作共用准入锁，网络写不持锁。
// 面板重启后只等待有效回执或超时。即使上次写入结果不明确也不重发。
var serviceMu sync.Mutex

type serviceCommand struct {
	Action string `json:"action"`
	Boot   string `json:"boot"`
	Force  bool   `json:"force"`
}

func (cmd serviceCommand) problem(r serviceNode) string {
	switch {
	case !r.Online || !r.Connected:
		return "节点或控制连接已离线"
	case cmd.Boot != r.Boot:
		return "进程已变化，请刷新后重新确认"
	case !r.CanRefresh:
		return "节点尚未就绪、上报已过期或已有任务"
	case cmd.Action == "restart" && !r.RestartEnabled:
		return "节点未授权远程重启"
	case cmd.Action == "restart" && r.Draining > 0:
		return "旧进程仍在排空连接，请等待排空后再重启"
	case cmd.Action == "restart" && !r.CanRestart:
		return "同组正在重启或距本节点上次重启不足 30 秒"
	case cmd.Action == "restart" && r.Active > 0 && !cmd.Force:
		return "节点有活动会话，请等待结束或确认强制重启"
	}
	return ""
}

type serviceDispatch struct {
	operatorID uint
	planID     uint64
	job        ServiceJob
	nc         *nodeConn
}

func reserveService(tx *gorm.DB, r serviceNode, cmd serviceCommand, actor string, auto bool, now int64) (serviceDispatch, error) {
	j := newServiceJob(Node{ID: r.ID, Name: r.Name, GroupID: r.GroupID}, cmd.Action, actor, now)
	j.Boot, j.Generation, j.Revision, j.Episode = r.Boot, r.Generation, r.Policy.Revision, r.episode
	j.State, j.Message, j.Deadline = "pending", "等待节点回执", now+60
	j.Force = cmd.Force
	j.Reason = "管理员请求同步配置"
	if cmd.Action == "restart" {
		j.Deadline = now + 90
		j.Reason = "管理员请求重启节点进程"
		if j.Force {
			j.Reason = "管理员确认中断活动会话并重启"
		}
	}
	if auto {
		j.Source = "auto"
		j.Reason = fmt.Sprintf("监听异常持续至少 %d 秒，尝试重新同步", r.Policy.HoldSec)
		if cmd.Action == "restart" {
			j.Reason = fmt.Sprintf("重新同步后复查 %d 秒，仍有 %d 项监听失败", r.Policy.VerifySec, r.Faults)
		}
	}
	if err := tx.Create(&j).Error; err != nil {
		return serviceDispatch{}, err
	}
	return serviceDispatch{job: j, nc: r.nc}, nil
}

func (d serviceDispatch) deliver(tx *gorm.DB) {
	j, nc := d.job, d.nc
	auto := j.Source == "auto"
	m := ctlMsg{T: "service_cmd", SID: j.Request, D: j.Action, Boot: j.Boot, Force: j.Force, Auto: auto}
	var stop string
	attempted, writeErr := nc.sendWhen(m, func() bool {
		tx, cancel := dispatchDB(tx)
		defer cancel()
		if !d.authorized(tx) {
			stop = "派发前授权或管理范围已变化，已停止操作"
			return false
		}
		now := time.Now().Unix()
		o := nc.service.snapshot()
		switch {
		case getNodeConnection(j.NodeID) != nc || nc.groupID != j.GroupID || o.Boot != j.Boot || !o.fresh(now) || now-j.CreatedAt > 10:
			stop = "发送前进程或控制连接已变化，任务已取消"
		case j.Action == "restart" && (!o.RestartEnabled || o.Draining > 0 || o.Active > 0 && !j.Force):
			stop = "发送前重启条件已变化，任务已取消"
		case auto && (j.Force || j.Episode == "" || o.episode != j.Episode):
			stop = "原监听故障已结束，取消本次处置"
		case auto:
			var count int64
			err := tx.Model(&ServicePolicy{}).Where("node_id = ? AND group_id = ? AND revision = ? AND enabled = ?", j.NodeID, j.GroupID, j.Revision, true).Count(&count).Error
			if err != nil || count != 1 {
				stop = "自愈策略已变化或无法确认，任务已取消"
			}
		}
		return stop == ""
	})
	now := time.Now().Unix()
	if !attempted {
		if err := finishServiceJob(pendingServiceJob(tx, nc, j.Request, now).Where("state=?", "pending"), "failed", stop, now); err != nil {
			log.Printf("取消任务 #%d 失败: %v", j.ID, err)
		}
		return
	}
	if writeErr != nil {
		// 可能已写入对端。等待原任务回执，禁止二次投递。
		q := pendingServiceJob(tx, nc, j.Request, now).Where("state = ?", "pending")
		if err := finishServiceJob(q, "pending", "控制连接写入异常，等待节点确认", now); err != nil {
			log.Printf("记录任务 #%d 写入异常失败: %v", j.ID, err)
		}
	}
}

func planServices(tx *gorm.DB, now int64) ([]serviceDispatch, error) {
	serviceMu.Lock()
	defer serviceMu.Unlock()
	if err := expireServiceJobs(tx, now); err != nil {
		return nil, err
	}
	rows, err := serviceFleet(tx, &User{Admin: true}, now, true)
	if err != nil {
		return nil, err
	}
	var commands []serviceDispatch
	restarting := map[uint]bool{}
	for _, r := range rows {
		if r.next == "" || restarting[r.GroupID] && r.next == "restart" {
			continue
		}
		cmd := serviceCommand{Action: r.next, Boot: r.Boot}
		if cmd.problem(r) != "" {
			continue
		}
		d, err := reserveService(tx, r, cmd, "自动自愈", true, now)
		if err != nil {
			return commands, err
		}
		commands = append(commands, d)
		if r.next == "restart" {
			restarting[r.GroupID] = true
		}
		if len(commands) >= 32 {
			break
		}
	}
	return commands, nil
}

// 只在确认没有策略和待结算的任务时跳过巡检。过期但还没落为 timeout
// 的任务也会进入正常巡检；探测失败时保持原有的超时处理和重试间隔。
func servicesIdle(tx *gorm.DB) bool {
	var active bool
	err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM service_policies WHERE enabled = ?)
		OR EXISTS (SELECT 1 FROM service_jobs WHERE state IN ?)`, true, []string{"pending", "accepted"}).Scan(&active).Error
	return err == nil && !active
}

func serviceLoop(tx *gorm.DB) {
	var prune time.Time
	for {
		now := time.Now()
		if !now.Before(prune) {
			if err := pruneServiceJobs(tx, now); err != nil {
				log.Printf("清理节点运维记录失败: %v", err)
			}
			prune = now.Add(time.Hour)
		}
		if lightMode() && servicesIdle(tx) {
			serviceWake.wait(maintenanceIdleInterval)
			continue
		}
		commands, err := planServices(tx, time.Now().Unix())
		if err != nil {
			log.Printf("节点自愈巡检失败: %v", err)
		}
		for _, d := range commands {
			go d.deliver(tx)
		}
		serviceWake.wait(2 * time.Second)
	}
}
