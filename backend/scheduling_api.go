package main

import (
	"encoding/json"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
)

type scheduleSource struct {
	pathLoad
	SourceID   uint   `json:"source_id"`
	SourceName string `json:"source_name"`
}
type scheduleExit struct {
	exitLoad
	GroupID   uint             `json:"group_id"`
	GroupName string           `json:"group_name"`
	NodeID    uint             `json:"node_id"`
	NodeName  string           `json:"node_name"`
	Sources   []scheduleSource `json:"sources"`
}
type decisionRow struct {
	routeDecision
	GroupName     string `json:"group_name"`
	NodeName      string `json:"node_name"`
	SourceID      uint   `json:"source_id"`
	SourceName    string `json:"source_name"`
	AlternateName string `json:"alternate_name"`
}

func handleAdminScheduling(c *gin.Context) {
	if !monitorAdmin(c) {
		return
	}
	nodes, groups, err := visibleHistoryNodes(db, me(c))
	if dbFail(c, err) {
		return
	}
	now := time.Now()
	name := func(k exitKey) (string, bool) {
		if groups[k.group].Type != GroupOut {
			return "", false
		}
		if k.node == 0 {
			return "固定地址", true
		}
		n, ok := nodes[k.node]
		return n.Name, ok && n.GroupID == k.group
	}
	var updated int64
	exits := []scheduleExit{}
	if v := scheduleSnapshot.Load(); v != nil {
		updated = v.at.Unix()
		for k, e := range v.exits {
			target, ok := name(k)
			if !ok || !now.Before(e.expires) {
				continue
			}
			row := scheduleExit{exitLoad: *e, GroupID: k.group, NodeID: k.node, GroupName: groups[k.group].Name, NodeName: target}
			// 隐藏源的负载不得通过汇总值、估算或趋势曲线间接泄露。
			for id, p := range e.paths {
				if n, ok := nodes[id]; ok {
					row.Sources = append(row.Sources, scheduleSource{*p, id, n.Name})
				}
			}
			if len(row.Sources) != len(e.paths) {
				continue
			}
			sort.Slice(row.Sources, func(i, j int) bool { return row.Sources[i].SourceID < row.Sources[j].SourceID })
			exits = append(exits, row)
		}
	}
	sort.Slice(exits, func(i, j int) bool {
		if exits[i].GroupID != exits[j].GroupID {
			return exits[i].GroupID < exits[j].GroupID
		}
		return exits[i].NodeID < exits[j].NodeID
	})
	var saved []ScheduleDecision
	if dbFail(c, db.Where("at >= ?", now.Add(-decisionRetention).Unix()).Order("at DESC, id DESC").Limit(100).Find(&saved).Error) {
		return
	}
	recent := []decisionRow{}
	for _, r := range saved {
		var d routeDecision
		src, ok := nodes[r.SourceID]
		if !ok || json.Unmarshal([]byte(r.Data), &d) != nil {
			continue
		}
		target, ok := name(exitKey{d.GroupID, d.NodeID})
		if !ok {
			continue
		}
		alt := ""
		if d.AlternateID != 0 {
			alt, ok = name(exitKey{d.GroupID, d.AlternateID})
			if !ok {
				continue
			}
		}
		recent = append(recent, decisionRow{d, groups[d.GroupID].Name, target, r.SourceID, src.Name, alt})
	}
	c.JSON(200, gin.H{"now": now.Unix(), "updated_at": updated, "ttl": int(scheduleTTL / time.Second), "exits": exits, "decisions": recent})
}
