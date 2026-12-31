package main

import (
	"errors"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"maps"
	"math"
	"slices"
	"time"
)

// 仅用于结算，不能据此恢复已撤销的路由或节点权限。
type TrafficArchive struct {
	GroupID    uint `gorm:"primaryKey;autoIncrement:false"`
	RuleID     uint `gorm:"primaryKey;autoIncrement:false"`
	UserID     uint
	Ratio      float64
	ArchivedAt int64 `gorm:"index"`
}

func validDeltas(deltas map[uint]int64) bool {
	if len(deltas) > 100000 {
		return false
	}
	var total int64
	for id, n := range deltas {
		if id == 0 || n < 0 || n > 1<<50 || total > 1<<52-n {
			return false
		}
		total += n
	}
	return true
}

type settlementGroups struct {
	tx   *gorm.DB
	byID map[uint]*DeviceGroup
	err  error
}

func (s *settlementGroups) get(id uint) *DeviceGroup {
	if id == 0 || s.err != nil {
		return nil
	}
	if g, ok := s.byID[id]; ok {
		return g
	}
	var g DeviceGroup
	err := s.tx.First(&g, id).Error
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			s.err = err
		}
		s.byID[id] = nil
		return nil
	}
	s.byID[id] = &g
	return &g
}
func (s *settlementGroups) each(r Rule, record func(*DeviceGroup, float64)) {
	if in := s.get(r.InGroupID); in != nil && in.Type == GroupIn {
		record(in, in.Ratio)
	}
	out := s.get(r.OutGroupID)
	if out == nil || out.OwnerID != 0 && out.OwnerID != r.UserID {
		return
	}
	path := outPath(out, s.get)
	for i, g := range path {
		if g.OwnerID != 0 && g.OwnerID != r.UserID {
			continue
		}
		if out.Type == GroupChain {
			ratio := 0.0
			if i == 0 {
				ratio = out.Ratio
			}
			record(g, ratio)
		} else {
			record(g, g.Ratio)
			if fb := s.get(out.FailoverGroupID); validFallback(out, fb) {
				record(fb, fb.Ratio)
			}
		}
	}
}
func archiveTraffic(tx *gorm.DB, rules []Rule) error {
	s := settlementGroups{tx: tx, byID: map[uint]*DeviceGroup{}}
	var records []TrafficArchive
	now := time.Now().Unix()
	for _, r := range rules {
		s.each(r, func(g *DeviceGroup, ratio float64) {
			records = append(records, TrafficArchive{GroupID: g.ID, RuleID: r.ID, UserID: r.UserID, Ratio: ratio, ArchivedAt: now})
		})
	}
	if s.err != nil || len(records) == 0 {
		return s.err
	}
	return tx.Clauses(clause.OnConflict{UpdateAll: true}).CreateInBatches(records, 100).Error
}

var errTrafficRange = errors.New("流量超出记账范围")

func addCounter(tx *gorm.DB, model any, id uint, n int64) error {
	if n == 0 {
		return nil
	}
	q := tx.Model(model).Where("id = ? AND traffic_used <= ?", id, math.MaxInt64-n).UpdateColumn("traffic_used", gorm.Expr("traffic_used + ?", n))
	if q.Error != nil || q.RowsAffected == 1 {
		return q.Error
	}
	// 账号/规则已删除时仍保留日统计，不创建新账号、规则。
	var count int64
	if err := tx.Model(model).Where("id = ?", id).Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return errTrafficRange
	}
	return nil
}
func addDaily(tx *gorm.DB, model any, key string, id uint, date string, n int64) error {
	if n == 0 {
		return nil
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(model).Error; err != nil {
		return err
	}
	q := tx.Model(model).Where("date = ? AND "+key+" = ? AND bytes <= ?", date, id, math.MaxInt64-n).UpdateColumn("bytes", gorm.Expr("bytes + ?", n))
	if q.Error != nil {
		return q.Error
	}
	if q.RowsAffected != 1 {
		return errTrafficRange
	}
	return nil
}

// 所有变更和同批回执共用事务。规则按主键分批读，用户、设备组各自合并。
func writeTraffic(tx *gorm.DB, g *DeviceGroup, traffic map[uint]int64) error {
	if !validDeltas(traffic) {
		return errTrafficRange
	}
	s := settlementGroups{tx: tx, byID: map[uint]*DeviceGroup{g.ID: g}}
	ids := slices.Sorted(maps.Keys(traffic))
	var total int64
	billed, daily, live := map[uint]int64{}, map[uint]int64{}, map[uint]int64{}
	for batch := range slices.Chunk(ids, 400) {
		var rules []Rule
		if err := tx.Select("id", "user_id", "in_group_id", "out_group_id").Where("id IN ?", batch).Order("id").Find(&rules).Error; err != nil {
			return err
		}
		routes := map[uint]TrafficArchive{}
		for _, r := range rules {
			if g.Type == GroupIn {
				if g.ID == r.InGroupID {
					routes[r.ID] = TrafficArchive{UserID: r.UserID, Ratio: g.Ratio}
					live[r.ID] = traffic[r.ID]
				}
			} else if g.Type == GroupOut {
				s.each(r, func(hop *DeviceGroup, ratio float64) {
					if hop.ID == g.ID {
						routes[r.ID] = TrafficArchive{UserID: r.UserID, Ratio: ratio}
					}
				})
			}
		}
		if s.err != nil {
			return s.err
		}
		if len(routes) < len(batch) {
			var rows []TrafficArchive
			if err := tx.Where("group_id = ? AND rule_id IN ?", g.ID, batch).Find(&rows).Error; err != nil {
				return err
			}
			for _, a := range rows {
				if _, ok := routes[a.RuleID]; !ok {
					routes[a.RuleID] = a
				}
			}
		}
		for _, id := range batch {
			a, ok := routes[id]
			d := traffic[id]
			if !ok || d == 0 {
				continue
			}
			if a.Ratio < 0 || a.Ratio > 1000 || math.IsNaN(a.Ratio) {
				return errTrafficRange
			}
			// 单批上界确保每一项及其和均不会溢出。
			billed[a.UserID] += int64(float64(d) * a.Ratio)
			total += d
			if g.Type == GroupIn {
				daily[a.UserID] += d
			}
		}
	}
	today := time.Now().Format("2006-01-02")
	for _, uid := range slices.Sorted(maps.Keys(billed)) {
		if err := addCounter(tx, &User{}, uid, billed[uid]); err != nil {
			return err
		}
		if err := addDaily(tx, &TrafficDaily{Date: today, UserID: uid}, "user_id", uid, today, daily[uid]); err != nil {
			return err
		}
	}
	for _, id := range slices.Sorted(maps.Keys(live)) {
		if err := addCounter(tx, &Rule{}, id, live[id]); err != nil {
			return err
		}
	}
	if g.Type == GroupIn {
		if err := addDaily(tx, &GroupTrafficDaily{Date: today, GroupID: g.ID}, "group_id", g.ID, today, total); err != nil {
			return err
		}
	}
	return addCounter(tx, &DeviceGroup{}, g.ID, total)
}
