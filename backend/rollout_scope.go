package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"gorm.io/gorm"
)

const rolloutScopeLost = "发起人授权或节点管理范围已变化，已停止派发"

func rolloutKeyHash(key string) string {
	digest := sha256.Sum256([]byte(key))
	return hex.EncodeToString(digest[:])
}

// 计划独立于浏览器会话。按不可变的用户 ID 校验当前权限，不能仅按历史
// 操作人名称放行。探针 API 发起的计划还绑定对应密钥的摘要。
func validServiceOperator(tx *gorm.DB, id uint, keyHash string) (bool, error) {
	if id == 0 {
		return false, nil
	}
	var u User
	fields := []string{"id"}
	if keyHash != "" {
		fields = append(fields, "api_key")
	}
	q := tx.Select(fields).Where("id=? AND admin=? AND enabled=?", id, true, true).Limit(1).Find(&u)
	return q.RowsAffected == 1 && (keyHash == "" || u.APIKey != "" && rolloutKeyHash(u.APIKey) == keyHash), q.Error
}

// 派发前复查整份计划，包含已成功的先行节点。临时离线由各批次的等待
// 机制处理，只有新鲜的撤权报告才算本机明确拒绝。
func rolloutScope(tx *gorm.DB, p *RolloutPlan, now int64) (bool, error) {
	if ok, err := validServiceOperator(tx, p.OperatorID, p.OperatorKeyHash); err != nil || !ok {
		return false, err
	}
	var count int64
	err := tx.Table("rollout_items AS ri").Joins("JOIN nodes AS n ON n.id=ri.node_id AND n.group_id=ri.group_id").
		Joins("JOIN device_groups AS g ON g.id=ri.group_id").
		Where("ri.plan_id=? AND COALESCE(g.hide_in_status,0)<>? AND g.type<>?", p.ID, 2, GroupChain).Count(&count).Error
	if err != nil || count == 0 || count != int64(len(p.Items)) {
		return false, err
	}
	for _, item := range p.Items {
		nc := getNodeConnection(item.NodeID)
		if nc == nil || nc.groupID != item.GroupID {
			continue
		}
		o := nc.service.snapshot()
		if o.fresh(now) && (p.Action == "restart" && !o.RestartEnabled || p.Action == "upgrade" && !o.UpgradeEnabled) {
			return false, nil
		}
	}
	return true, nil
}

// 排队的 WebSocket 写入也必须再校验一次。此时尚未写网络，有任何不确定
// 都可以安全放弃。已经进入写入的指令继续按原请求等待回执，绝不重试。
func rolloutCanSend(tx *gorm.DB, planID uint64, nodeID uint, request string, jobID uint64) bool {
	var p RolloutPlan
	if tx.Where("id=? AND state=?", planID, "running").Limit(1).Find(&p).Error != nil || p.ID == 0 {
		return false
	}
	if tx.Where("plan_id=?", planID).Find(&p.Items).Error != nil {
		return false
	}
	matches := false
	for _, i := range p.Items {
		if i.bad() {
			return false
		}
		if i.NodeID == nodeID && i.State == "sent" && i.Request == request && i.JobID == jobID {
			matches = true
		}
	}
	if !matches {
		return false
	}
	ok, err := rolloutScope(tx, &p, time.Now().Unix())
	return ok && err == nil
}

func (d serviceDispatch) authorized(tx *gorm.DB) bool {
	j := d.job
	if d.planID != 0 {
		if !rolloutCanSend(tx, d.planID, j.NodeID, "", j.ID) {
			return false
		}
	} else if j.Source != "auto" {
		if ok, err := validServiceOperator(tx, d.operatorID, ""); err != nil || !ok {
			return false
		}
	}
	var count int64
	err := tx.Table("service_jobs AS j").Joins("JOIN nodes AS n ON n.id=j.node_id AND n.group_id=j.group_id").
		Joins("JOIN device_groups AS g ON g.id=j.group_id").
		Where("j.id=? AND j.request=? AND j.state=? AND COALESCE(g.hide_in_status,0)<>? AND g.type<>?", j.ID, j.Request, "pending", 2, GroupChain).Count(&count).Error
	return err == nil && count == 1
}

// WebSocket 等待写入期间禁止长期占用连接锁。数据库超时按未获授权处理。
func dispatchDB(tx *gorm.DB) (*gorm.DB, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(tx.Statement.Context, 2*time.Second)
	return tx.WithContext(ctx), cancel
}
