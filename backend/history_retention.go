package main

import (
	"log"
	"time"

	"gorm.io/gorm"
)

// 逐条线路、逐小时汇总，限制每次事务的行数。先读后删同一段再写回。
// 失败自动回滚，重启从最旧的未汇总段继续。
func rollHistory(tx *gorm.DB, span, next int, before int64) error {
	cutoff := historyFloor(before, next)
	for {
		var oldest HistoryPoint
		q := tx.Select("stream_id", "at").Where("span=? AND at < ?", span, cutoff).Order("at").Limit(1).Find(&oldest)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected == 0 {
			return nil
		}
		end := min(cutoff, historyFloor(oldest.At, 3600)+3600)
		err := tx.Transaction(func(t *gorm.DB) error {
			where := "stream_id=? AND span=? AND at>=? AND at<?"
			args := []any{oldest.StreamID, span, oldest.At, end}
			var rows []HistoryPoint
			if err := t.Where(where, args...).Order("at").Find(&rows).Error; err != nil {
				return err
			}
			var coarse []HistoryPoint
			var existing []HistoryPoint
			if err := t.Where("stream_id=? AND span>=? AND at>=? AND at<?", oldest.StreamID, next, historyFloor(oldest.At, next), end).Find(&existing).Error; err != nil {
				return err
			}
			buckets := map[int64]HistoryPoint{}
			for _, e := range existing {
				buckets[e.At] = e
			}
			for i := 0; i < len(rows); {
				at := historyFloor(rows[i].At, next)
				var value monitorValue
				valid := false
				prior, found := buckets[at]
				if found {
					valid = value.merge(prior) == nil
				}
				for i < len(rows) && historyFloor(rows[i].At, next) == at {
					if value.merge(rows[i]) == nil {
						valid = true
					} else {
						log.Printf("历史点 #%d 内容损坏，跳过该样本", rows[i].ID)
					}
					i++
				}
				if !valid {
					continue
				}
				p, err := value.point(oldest.StreamID, at, next)
				if err != nil {
					return err
				}
				if found {
					if err := t.Model(&prior).Updates(map[string]any{"state": p.State, "data": p.Data}).Error; err != nil {
						return err
					}
				} else {
					coarse = append(coarse, p)
				}
			}
			if len(rows) == 0 {
				return nil
			}
			if err := t.Where(where, args...).Delete(&HistoryPoint{}).Error; err != nil {
				return err
			}
			if len(coarse) == 0 {
				return nil
			}
			return t.CreateInBatches(&coarse, 100).Error
		})
		if err != nil {
			return err
		}
	}
}

func compactHistory(tx *gorm.DB, now time.Time) error {
	cutoff := now.Add(-historyRetention).Unix()
	for {
		var ids []uint64
		if err := tx.Model(&HistoryPoint{}).Where("at < ?", cutoff).Limit(500).Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			break
		}
		if err := tx.Delete(&HistoryPoint{}, ids).Error; err != nil {
			return err
		}
	}
	if err := rollHistory(tx, 5, 60, now.Add(-detailRetention).Unix()); err != nil {
		return err
	}
	return rollHistory(tx, 60, 300, now.Add(-minuteRetention).Unix())
}

func retentionLoop(tx *gorm.DB) {
	for {
		now := time.Now()
		if err := pruneTrafficReceipts(tx, now); err != nil {
			log.Printf("清理过期流量回执失败: %v", err)
		}
		if err := tx.Where("at < ?", now.Add(-decisionRetention).Unix()).Delete(&ScheduleDecision{}).Error; err != nil {
			log.Printf("清理调度记录失败: %v", err)
		}
		if err := pruneIncidents(tx, now.Add(-incidentRetention)); err != nil {
			log.Printf("清理已结束的故障记录失败: %v", err)
		}
		if err := maintainQualityReports(tx, now); err != nil {
			log.Printf("生成质量日报失败: %v", err)
		}
		if err := tx.Where("at < ?", now.AddDate(0, 0, -31).Unix()).Delete(&OperationEvent{}).Error; err != nil {
			log.Printf("清理运维动作失败: %v", err)
		}
		if err := compactHistory(tx, now); err != nil {
			log.Printf("汇总历史指标失败: %v", err)
		}
		time.Sleep(time.Hour)
	}
}
