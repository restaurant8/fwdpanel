package main

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type incidentQuery struct {
	NodeID    *int64 `form:"node_id" binding:"omitempty,gt=0"`
	GroupID   *int64 `form:"group_id" binding:"omitempty,gt=0"`
	TargetID  *int64 `form:"target_id" binding:"omitempty,gte=0"`
	Transport string `form:"transport" binding:"omitempty,oneof=tcp udp"`
	Backup    *bool  `form:"backup"`
	Kind      string `form:"kind" binding:"omitempty,oneof=node route all"`
	Status    string `form:"status" binding:"omitempty,oneof=open closed all"`
	From      int64  `form:"from" binding:"gte=0"`
	To        *int64 `form:"to" binding:"omitempty,gte=0"`
	Page      int    `form:"page,default=1" binding:"min=1,max=21474836"`
	PageSize  int    `form:"page_size,default=10" binding:"min=1,max=100"`
}

type incidentRow struct {
	Incident
	NodeName        string `json:"node_name"`
	SourceGroupName string `json:"source_group_name"`
	GroupName       string `json:"group_name"`
	TargetName      string `json:"target_name"`
	Status          string `json:"status"`
	DurationSec     int64  `json:"duration_sec"`
}

func (f incidentQuery) filter(q *gorm.DB) *gorm.DB {
	if f.NodeID != nil {
		q = q.Where("incidents.node_id = ?", *f.NodeID)
	}
	if f.Kind == "node" || f.Kind == "route" {
		q = q.Where("incidents.kind = ?", f.Kind)
	}
	if f.GroupID != nil {
		q = q.Where("incidents.group_id = ?", *f.GroupID)
	}
	if f.TargetID != nil {
		// 0 精确匹配固定地址，节点离线事件也使用 0 占位，需要排除。
		q = q.Where("incidents.kind = ? AND incidents.target_id = ?", "route", *f.TargetID)
	}
	if f.Transport != "" {
		q = q.Where("incidents.transport = ?", f.Transport)
	}
	if f.Backup != nil {
		q = q.Where("incidents.kind = ? AND incidents.backup = ?", "route", *f.Backup)
	}
	switch f.Status {
	case "open":
		q = q.Where("incidents.ended_at = 0")
	case "closed":
		q = q.Where("incidents.ended_at > 0")
	}
	// 按与查询时段相交的事件筛选，也能看到在时段开始前就已发生的故障。
	if f.From > 0 {
		q = q.Where("incidents.ended_at = 0 OR incidents.ended_at >= ?", f.From)
	}
	if f.To != nil {
		q = q.Where("incidents.started_at <= ?", *f.To)
	}
	return q
}

func handleAdminIncidents(c *gin.Context) {
	if !monitorAdmin(c) {
		return
	}
	var f incidentQuery
	if c.ShouldBindQuery(&f) != nil || f.To != nil && f.From > *f.To {
		fail(c, http.StatusBadRequest, "无效的事件筛选条件或分页参数")
		return
	}
	tx := db.WithContext(c.Request.Context())
	nodes, groups, err := visibleHistoryNodes(tx, me(c))
	if dbFail(c, err) {
		return
	}
	var sourceGroups, exitGroups []uint
	for id, g := range groups {
		sourceGroups = append(sourceGroups, id)
		if g.Type == GroupOut {
			exitGroups = append(exitGroups, id)
		}
	}
	// 在计数、分页之前排除已删除、已换组及隐藏的上游和出口，避免通过统计量泄露拓扑。
	q := tx.Model(&Incident{}).
		Joins("JOIN nodes AS src ON src.id = incidents.node_id AND src.group_id = incidents.source_group_id").
		Joins("LEFT JOIN nodes AS dst ON dst.id = incidents.target_id AND dst.group_id = incidents.group_id").
		Where("incidents.source_group_id IN ?", sourceGroups).
		Where("incidents.kind = ? OR (incidents.group_id IN ? AND (incidents.target_id = 0 OR dst.id IS NOT NULL))", "node", exitGroups)
	q = f.filter(q)
	var total int64
	var events []Incident
	if dbFail(c, q.Count(&total).Error) || dbFail(c, q.Order("incidents.started_at DESC, incidents.id DESC").
		Offset((f.Page-1)*f.PageSize).Limit(f.PageSize).Find(&events).Error) {
		return
	}
	now := time.Now().Unix()
	rows := make([]incidentRow, 0, len(events))
	for _, e := range events {
		r := incidentRow{Incident: e, NodeName: nodes[e.NodeID].Name, SourceGroupName: groups[e.SourceGroupID].Name, Status: "closed"}
		if e.Kind == "route" {
			r.GroupName, r.TargetName = groups[e.GroupID].Name, nodes[e.TargetID].Name
			if e.TargetID == 0 {
				r.TargetName = "固定地址"
			}
		}
		until := e.EndedAt
		if until == 0 {
			r.Status, until = "open", now
			r.Stale = e.Stale || now-e.LastSeenAt > 20
			if r.Stale {
				until = e.LastSeenAt
			}
		}
		r.DurationSec = max(0, until-e.StartedAt)
		rows = append(rows, r)
	}
	c.JSON(http.StatusOK, gin.H{"now": now, "total": total, "page": f.Page, "page_size": f.PageSize, "incidents": rows})
}
