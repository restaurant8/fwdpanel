package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func handleServices(c *gin.Context) {
	if !monitorAdmin(c) {
		return
	}
	tx := db.WithContext(c.Request.Context())
	now := time.Now().Unix()
	rows, err := serviceFleet(tx, me(c), now, false)
	if dbFail(c, err) {
		return
	}
	jobs := []ServiceJob{}
	// 仅展示当前仍存在且可见的节点，限制作用于过滤后的结果。
	if len(rows) > 0 {
		visible := tx.Model(&Node{}).Select("nodes.id").Joins("JOIN device_groups ON device_groups.id = nodes.group_id").
			Where("COALESCE(device_groups.hide_in_status,0) <> ? AND device_groups.type <> ? AND nodes.group_id = service_jobs.group_id", 2, GroupChain)
		if dbFail(c, tx.Where("node_id IN (?)", visible).Order("id DESC").Limit(100).Find(&jobs).Error) {
			return
		}
	}
	c.JSON(200, gin.H{"now": now, "nodes": rows, "jobs": jobs})
}

// 不能将丢失的字段解释成关闭保护。控制接口只接受固定字段。
func serviceRequest(c *gin.Context, dst any, keys ...string) bool {
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
	if err != nil {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var obj map[string]json.RawMessage
	if dec.Decode(dst) != nil || json.Unmarshal(body, &obj) != nil || len(obj) != len(keys) {
		return false
	}
	for _, k := range keys {
		if b := obj[k]; len(b) == 0 || string(b) == "null" {
			return false
		}
	}
	return true
}

func serviceID(c *gin.Context) (uint, bool) {
	if !monitorAdmin(c) {
		return 0, false
	}
	n, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil || n == 0 {
		fail(c, 400, "节点编号无效")
		return 0, false
	}
	return uint(n), true
}

var errServiceConflict = errors.New("策略已被修改，请刷新后重新确认")

func saveServicePolicy(tx *gorm.DB, n Node, p ServicePolicy, actor string, now int64) (ServicePolicy, error) {
	var current ServicePolicy
	if err := tx.Where("node_id = ? AND group_id = ?", n.ID, n.GroupID).Limit(1).Find(&current).Error; err != nil {
		return p, err
	}
	if p.Revision != current.Revision {
		return p, errServiceConflict
	}
	p.NodeID, p.GroupID, p.ChangedAt = n.ID, n.GroupID, now
	p.Revision++
	var write *gorm.DB
	if current.NodeID == 0 {
		write = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&p)
	} else {
		write = tx.Model(&ServicePolicy{}).Where("node_id=? AND group_id=? AND revision=?", n.ID, n.GroupID, current.Revision).
			Select("enabled", "auto_restart", "revision", "changed_at", "hold_sec", "verify_sec", "cooldown_sec", "max_per_hour").Updates(&p)
	}
	if write.Error != nil {
		return p, write.Error
	}
	if write.RowsAffected != 1 {
		return p, errServiceConflict
	}
	job := newServiceJob(n, "policy", actor, now)
	job.Revision, job.State, job.Reason = p.Revision, "succeeded", "管理员更新自愈策略"
	mode := "已暂停自愈"
	if p.Enabled {
		mode = "自动重新同步"
		if p.AutoRestart {
			mode = "自动重新同步与重启"
		}
	}
	job.Message = fmt.Sprintf("%s · 观察 %d 秒 · 复查 %d 秒 · 冷却 %d 秒 · 每小时最多重启 %d 次", mode, p.HoldSec, p.VerifySec, p.CooldownSec, p.MaxPerHour)
	return p, tx.Create(&job).Error
}

func handleServicePolicy(c *gin.Context) {
	id, ok := serviceID(c)
	if !ok {
		return
	}
	var p ServicePolicy
	if !serviceRequest(c, &p, "enabled", "auto_restart", "revision", "hold_sec", "verify_sec", "cooldown_sec", "max_per_hour") || !p.valid() {
		fail(c, 400, "请提交完整策略，检查自愈参数和整数范围")
		return
	}
	u := me(c)
	serviceMu.Lock()
	err := db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var n Node
		var g DeviceGroup
		if err := tx.First(&n, id).Error; err != nil {
			return err
		}
		if err := tx.First(&g, n.GroupID).Error; err != nil {
			return err
		}
		if !statusVisible(&g, u) {
			return gorm.ErrRecordNotFound
		}
		var err error
		p, err = saveServicePolicy(tx, n, p, u.Username, time.Now().Unix())
		return err
	})
	serviceMu.Unlock()
	serviceWake.afterCommit(err)
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		fail(c, 404, "节点不存在或不可见")
	case errors.Is(err, errServiceConflict):
		fail(c, 409, err.Error())
	case !dbFail(c, err):
		c.JSON(200, gin.H{"policy": p})
	}
}

func manualService(tx *gorm.DB, u *User, id uint, cmd serviceCommand, now int64) (serviceDispatch, string, error) {
	serviceMu.Lock()
	defer serviceMu.Unlock()
	rows, err := serviceFleet(tx, u, now, false)
	if err != nil {
		return serviceDispatch{}, "", err
	}
	for _, r := range rows {
		if r.ID != id {
			continue
		}
		if msg := cmd.problem(r); msg != "" {
			return serviceDispatch{}, msg, nil
		}
		d, err := reserveService(tx, r, cmd, u.Username, false, now)
		d.operatorID = u.ID
		serviceWake.afterCommit(err)
		return d, "", err
	}
	return serviceDispatch{}, "", gorm.ErrRecordNotFound
}

func handleServiceAction(c *gin.Context) {
	id, ok := serviceID(c)
	if !ok {
		return
	}
	var cmd serviceCommand
	if !serviceRequest(c, &cmd, "action", "boot", "force") || !serviceToken.MatchString(cmd.Boot) ||
		(cmd.Action != "restart" && (cmd.Action != "refresh" || cmd.Force)) {
		fail(c, 400, "请选择同步配置或重启节点进程，并确认进程标识")
		return
	}
	d, problem, err := manualService(db.WithContext(c.Request.Context()), me(c), id, cmd, time.Now().Unix())
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(c, 404, "节点不存在或不可见")
		return
	}
	if dbFail(c, err) {
		return
	}
	if problem != "" {
		fail(c, 409, problem)
		return
	}
	go d.deliver(db)
	c.JSON(202, gin.H{"job": d.job})
}
