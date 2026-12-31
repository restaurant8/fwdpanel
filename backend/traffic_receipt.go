package main

import (
	"encoding/binary"
	"encoding/hex"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// TrafficReceipt 每个节点进程只保留一行。节点收到前一批确认后才会发新批，
// 因而任何小于等于已提交序号的请求（包括延迟到达的旧请求）都可以跳过。
// 使用对接身份而非 nodes.id，避免离线节点记录被清理后重发同一批流量。
type TrafficReceipt struct {
	GroupID uint   `gorm:"primaryKey;autoIncrement:false"`
	UID     string `gorm:"primaryKey;size:64"`
	Boot    string `gorm:"primaryKey;size:32"`
	Seq     int64
	SeenAt  int64 `gorm:"index"`
}

func parseTrafficID(group uint, uid, id string) (*TrafficReceipt, bool) {
	if id == "" {
		return nil, true // 兼容旧节点
	}
	if len(id) != 48 || id != strings.ToLower(id) {
		return nil, false
	}
	raw, err := hex.DecodeString(id)
	if err != nil {
		return nil, false
	}
	seq := int64(binary.BigEndian.Uint64(raw[16:]))
	if seq <= 0 {
		return nil, false
	}
	return &TrafficReceipt{GroupID: group, UID: uid, Boot: id[:32], Seq: seq}, true
}

// 与所有扣费在同一事务中做条件更新。只认成功推进序号的 UPDATE，不依赖
// 不同数据库对 INSERT 冲突（尤其 MySQL 的 clientFoundRows）的计数方式。
func (r *TrafficReceipt) claim(tx *gorm.DB) (bool, error) {
	key := TrafficReceipt{GroupID: r.GroupID, UID: r.UID, Boot: r.Boot}
	advance := func() (bool, error) {
		q := tx.Model(&TrafficReceipt{}).Where(&key).Where("seq < ?", r.Seq).
			Updates(map[string]any{"seq": r.Seq, "seen_at": time.Now().Unix()})
		return q.RowsAffected == 1, q.Error
	}
	if r.Seq > 1 {
		if ok, err := advance(); ok || err != nil {
			return ok, err
		}
	}
	// 进程启动、面板首次升级或超出保留期后，首个批次号不一定是 1。
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&key).Error; err != nil {
		return false, err
	}
	return advance()
}

func pruneTrafficReceipts(tx *gorm.DB, now time.Time) error {
	cutoff := now.Add(-30 * 24 * time.Hour).Unix()
	if err := tx.Where("seen_at < ?", cutoff).Delete(&TrafficReceipt{}).Error; err != nil {
		return err
	}
	return tx.Where("archived_at < ?", cutoff).Delete(&TrafficArchive{}).Error
}
