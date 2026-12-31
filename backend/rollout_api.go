package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type rolloutTarget struct {
	NodeID uint   `json:"node_id"`
	Boot   string `json:"boot"`
}

type rolloutRequest struct {
	probe         bool
	Action        string          `json:"action"`
	Targets       []rolloutTarget `json:"targets"`
	BatchSize     int             `json:"batch_size"`
	IntervalSec   int             `json:"interval_sec"`
	VerifySec     int             `json:"verify_sec"`
	WaitSec       int             `json:"wait_sec"`
	TargetVersion string          `json:"target_version"`
}

func (r rolloutRequest) valid() bool {
	if r.Action != "refresh" && r.Action != "restart" && r.Action != "upgrade" || len(r.Targets) == 0 || len(r.Targets) > 100 ||
		r.BatchSize < 1 || r.BatchSize > 10 || r.IntervalSec < 0 || r.IntervalSec > 600 || r.VerifySec < 5 || r.VerifySec > 120 ||
		r.WaitSec < 10 || r.WaitSec > 1800 || (r.Action == "upgrade") != (r.TargetVersion != "") {
		return false
	}
	seen := map[uint]bool{}
	for _, t := range r.Targets {
		if t.NodeID == 0 || seen[t.NodeID] || !serviceToken.MatchString(t.Boot) {
			return false
		}
		seen[t.NodeID] = true
	}
	return true
}

func decodeRollout(c *gin.Context, v any, keys ...string) bool {
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 32768))
	if err != nil {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var fields map[string]json.RawMessage
	if dec.Decode(v) != nil || json.Unmarshal(body, &fields) != nil || len(fields) != len(keys) {
		return false
	}
	for _, k := range keys {
		if b := fields[k]; len(b) == 0 || string(b) == "null" {
			return false
		}
	}
	return true
}

func rolloutFailure(c *gin.Context, err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		fail(c, 404, "计划或节点不存在或不可见")
	case errors.Is(err, errServiceConflict), errors.Is(err, errRolloutUnavailable):
		fail(c, 409, err.Error())
	default:
		fail(c, 500, "无法读写批量管理数据，请核对数据库和安装包")
	}
	return true
}

func byServiceID(rows []serviceNode) map[uint]serviceNode {
	byID := make(map[uint]serviceNode, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	return byID
}

func handleRollouts(c *gin.Context) {
	if !monitorAdmin(c) {
		return
	}
	tx := db.WithContext(c.Request.Context())
	now := time.Now().Unix()
	nodes := []rolloutNode{}
	plans := []RolloutPlan{}
	err := tx.Transaction(func(t *gorm.DB) error {
		rows, err := serviceFleet(t, me(c), now, false)
		if err != nil {
			return err
		}
		for _, r := range rows {
			problem := upgradeProblem(r)
			nodes = append(nodes, rolloutNode{r, problem == "", problem})
		}
		// 任一目标不可见时隐藏整份计划，避免在详情或计数中暴露隐藏节点。
		q := t.Model(&RolloutPlan{}).Where(`NOT EXISTS (
   SELECT 1 FROM rollout_items AS ri
   LEFT JOIN nodes n ON ri.node_id=n.id AND ri.group_id=n.group_id
   LEFT JOIN device_groups dg ON dg.id=ri.group_id
   WHERE ri.plan_id=rollout_plans.id AND (n.id IS NULL OR dg.id IS NULL OR dg.hide_in_status=2 OR dg.type='chain'))`)
		var active, finished []RolloutPlan
		if err := q.Session(&gorm.Session{}).Where("state IN ?", openPlans).Order("id DESC").Find(&active).Error; err != nil {
			return err
		}
		if err := q.Session(&gorm.Session{}).Where("state NOT IN ?", openPlans).Order("id DESC").Limit(20).Find(&finished).Error; err != nil {
			return err
		}
		plans = append(append(plans, active...), finished...)
		if len(plans) == 0 {
			return nil
		}
		slices.SortFunc(plans, func(a, b RolloutPlan) int {
			if a.ID > b.ID {
				return -1
			}
			if a.ID < b.ID {
				return 1
			}
			return 0
		})
		ids := make([]uint64, 0, len(plans))
		index := map[uint64]int{}
		for i, p := range plans {
			ids = append(ids, p.ID)
			index[p.ID] = i
		}
		for len(ids) > 0 {
			n := min(len(ids), 400)
			var items []RolloutItem
			if err := t.Where("plan_id IN ?", ids[:n]).Order("id").Find(&items).Error; err != nil {
				return err
			}
			for _, item := range items {
				i := index[item.PlanID]
				plans[i].Items = append(plans[i].Items, item)
			}
			ids = ids[n:]
		}
		return nil
	})
	if !rolloutFailure(c, err) {
		c.JSON(200, gin.H{"now": now, "nodes": nodes, "plans": plans, "target_version": nodeVersion})
	}
}

func createRollout(tx *gorm.DB, u *User, r rolloutRequest, now int64) (RolloutPlan, error) {
	p := RolloutPlan{Action: r.Action, Operator: u.Username, OperatorID: u.ID, State: "running", TargetVersion: r.TargetVersion,
		BatchSize: r.BatchSize, IntervalSec: r.IntervalSec, VerifySec: r.VerifySec, WaitSec: r.WaitSec,
		CreatedAt: now, UpdatedAt: now, NextAt: now, Message: "预检通过，等待首批执行"}
	if r.probe {
		if u.APIKey == "" {
			return p, errRolloutUnavailable
		}
		p.OperatorKeyHash = rolloutKeyHash(u.APIKey)
	}
	if !r.valid() {
		return p, errRolloutUnavailable
	}
	if r.Action == "upgrade" && r.TargetVersion != nodeVersion {
		return p, fmt.Errorf("%w，面板目标版本已变更，请重新确认", errRolloutUnavailable)
	}
	serviceMu.Lock()
	defer serviceMu.Unlock()
	err := tx.Transaction(func(t *gorm.DB) error {
		if ok, err := validServiceOperator(t, p.OperatorID, p.OperatorKeyHash); err != nil || !ok {
			if err != nil {
				return err
			}
			return errRolloutUnavailable
		}
		rows, err := serviceFleet(t, u, now, false)
		if err != nil {
			return err
		}
		byID := byServiceID(rows)
		packages := map[string]upgradeSpec{}
		for _, target := range r.Targets {
			n, ok := byID[target.NodeID]
			if !ok {
				return gorm.ErrRecordNotFound
			}
			problem := ""
			switch {
			case n.Boot != target.Boot:
				problem = "进程已变更，请刷新重选"
			case r.Action == "upgrade":
				problem = upgradeProblem(n)
			case !n.CanRefresh:
				problem = "节点未就绪、离线或已有任务"
			case r.Action == "restart" && !n.CanRestart:
				problem = "未授权进程重启、处于重启间隔或同组正在维护"
			}
			if problem != "" {
				return fmt.Errorf("%w，#%d %s", errRolloutUnavailable, n.ID, problem)
			}
			item := RolloutItem{NodeID: n.ID, GroupID: n.GroupID, NodeName: n.Name, GroupName: n.GroupName, Boot: n.Boot,
				FromVersion: n.Version, Arch: n.Arch, State: "queued", Message: "等待批次"}
			if r.Action == "upgrade" {
				spec, ok := packages[n.Arch]
				if !ok {
					spec, err = snapshotUpgrade(n.Arch)
					if err != nil {
						return fmt.Errorf("%w，#%d 无法固定程序摘要", errRolloutUnavailable, n.ID)
					}
					packages[n.Arch] = spec
				}
				item.Size, item.Digest = spec.Size, spec.SHA256
			}
			p.Items = append(p.Items, item)
		}
		assignRolloutBatches(&p)
		if err := t.Create(&p).Error; err != nil {
			return err
		}
		for i := range p.Items {
			p.Items[i].PlanID = p.ID
		}
		return t.CreateInBatches(&p.Items, 40).Error
	})
	rolloutWake.afterCommit(err)
	return p, err
}

func handleCreateRollout(c *gin.Context) {
	if !monitorAdmin(c) {
		return
	}
	var r rolloutRequest
	if !decodeRollout(c, &r, "action", "targets", "batch_size", "interval_sec", "verify_sec", "wait_sec", "target_version") || !r.valid() {
		fail(c, 400, "请检查操作、1 至 100 个不重复的节点、进程标识和批次参数")
		return
	}
	p, err := createRollout(db.WithContext(c.Request.Context()), me(c), r, time.Now().Unix())
	if !rolloutFailure(c, err) {
		c.JSON(202, gin.H{"plan": p})
	}
}

func handleRolloutControl(c *gin.Context) {
	if !monitorAdmin(c) {
		return
	}
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	var body struct {
		Action string `json:"action"`
	}
	if err != nil || id == 0 || !decodeRollout(c, &body, "action") || !slices.Contains([]string{"pause", "resume", "cancel"}, body.Action) {
		fail(c, 400, "请指定计划和有效操作")
		return
	}
	p, err := controlRollout(db.WithContext(c.Request.Context()), me(c), id, body.Action, time.Now().Unix())
	if !rolloutFailure(c, err) {
		c.JSON(200, gin.H{"plan": p})
	}
}

type healingTarget struct {
	NodeID   uint    `json:"node_id"`
	Revision *uint64 `json:"revision"`
}

func handleBatchHealing(c *gin.Context) {
	if !monitorAdmin(c) {
		return
	}
	var body struct {
		Enabled bool            `json:"enabled"`
		Targets []healingTarget `json:"targets"`
	}
	if !decodeRollout(c, &body, "enabled", "targets") || len(body.Targets) == 0 || len(body.Targets) > 100 {
		fail(c, 400, "请选择 1 至 100 个节点")
		return
	}
	seen := map[uint]bool{}
	for _, target := range body.Targets {
		if target.NodeID == 0 || target.Revision == nil || seen[target.NodeID] {
			fail(c, 400, "节点重复或缺少策略修订号")
			return
		}
		seen[target.NodeID] = true
	}
	user := me(c)
	now := time.Now().Unix()
	count := 0
	serviceMu.Lock()
	err := db.WithContext(c.Request.Context()).Transaction(func(t *gorm.DB) error {
		rows, err := serviceFleet(t, user, now, false)
		if err != nil {
			return err
		}
		byID := byServiceID(rows)
		for _, target := range body.Targets {
			n, ok := byID[target.NodeID]
			if !ok {
				return gorm.ErrRecordNotFound
			}
			p := n.Policy
			if p.Revision != *target.Revision {
				return errServiceConflict
			}
			if p.Enabled == body.Enabled {
				continue
			}
			p.Enabled = body.Enabled
			if _, err := saveServicePolicy(t, Node{ID: n.ID, GroupID: n.GroupID, Name: n.Name}, p, user.Username, now); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	serviceMu.Unlock()
	if count > 0 {
		serviceWake.afterCommit(err)
	}
	if !rolloutFailure(c, err) {
		c.JSON(200, gin.H{"updated": count})
	}
}

// 旧管理入口和监控 API 也只创建可追踪的安全计划，不再向整组广播 upgrade。
func handleAdminUpgradeNode(c *gin.Context) {
	id, ok := serviceID(c)
	if ok {
		legacyUpgradePlan(c, id)
	}
}
func handleAdminUpgradeAllNodes(c *gin.Context) {
	if monitorAdmin(c) {
		legacyUpgradePlan(c, 0)
	}
}

func legacyUpgradePlan(c *gin.Context, id uint) {
	tx := db.WithContext(c.Request.Context())
	now := time.Now().Unix()
	rows, err := serviceFleet(tx, me(c), now, false)
	if rolloutFailure(c, err) {
		return
	}
	r := rolloutRequest{probe: strings.Contains(c.FullPath(), "/open/"), Action: "upgrade", TargetVersion: nodeVersion, BatchSize: 1, IntervalSec: 10, VerifySec: 15, WaitSec: 120}
	skipped := 0
	for _, n := range rows {
		if id != 0 && n.ID != id {
			continue
		}
		if problem := upgradeProblem(n); problem != "" {
			if id != 0 {
				fail(c, 409, problem)
				return
			}
			if n.Version != nodeVersion {
				skipped++
			}
			continue
		}
		r.Targets = append(r.Targets, rolloutTarget{n.ID, n.Boot})
	}
	if len(r.Targets) == 0 {
		if id != 0 {
			fail(c, 404, "节点不存在或不可见")
		} else {
			fail(c, 409, "未找到已授权且版本较旧的可升级节点")
		}
		return
	}
	if len(r.Targets) > 100 {
		fail(c, 409, "可升级节点超过 100 台，请在批量管理中分组操作")
		return
	}
	p, err := createRollout(tx, me(c), r, now)
	if !rolloutFailure(c, err) {
		c.JSON(202, gin.H{"plan": p, "ok": true, "sent": len(p.Items), "offline": skipped})
	}
}
