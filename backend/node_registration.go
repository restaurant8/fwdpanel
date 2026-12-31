package main

import (
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 离线清理只移除探针记录。登记不包含可用的密钥，且必须匹配当前组凭据。
type NodeRegistration struct {
	GroupID   uint   `gorm:"primaryKey;autoIncrement:false"`
	UID       string `gorm:"primaryKey;size:64"`
	TokenHash string `gorm:"size:64"`
	Revoked   bool
}

var errNodeRevoked = errors.New("节点登记已撤销")

func checkRegistration(tx *gorm.DB, g *DeviceGroup, uid string) error {
	var r NodeRegistration
	err := tx.Where("group_id = ? AND uid = ? AND token_hash = ? AND revoked = ?", g.ID, uid, uninstallTokenHash(g.Token), false).Take(&r).Error
	if err == nil && r.UID != uid {
		return gorm.ErrRecordNotFound
	}
	return err
}

// 只在首次登记或升级旧记录时写一条，重复心跳不重写授权。
func registerNode(tx *gorm.DB, g *DeviceGroup, uid string, node *Node) error {
	var current DeviceGroup
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("id", "token").First(&current, g.ID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errNodeRevoked
		}
		return err
	}
	if current.Token != g.Token {
		return errNodeRevoked
	}
	key := NodeRegistration{GroupID: g.ID, UID: uid}
	var r NodeRegistration
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(&key).Take(&r).Error
	hash := uninstallTokenHash(current.Token)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if r.TokenHash == hash && r.Revoked {
		return errNodeRevoked
	}
	if r.TokenHash != hash {
		key.TokenHash = hash
		if err := tx.Save(&key).Error; err != nil {
			return err
		}
	}
	if err := tx.Where(Node{GroupID: g.ID, UID: uid}).FirstOrCreate(node).Error; err != nil {
		return err
	}
	if node.UID != uid {
		return errNodeRevoked
	}
	return nil
}

func removeRegistration(tx *gorm.DB, n *Node) error {
	var group DeviceGroup
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("id", "token").First(&group, n.GroupID).Error; err != nil {
		return err
	}
	r := NodeRegistration{GroupID: n.GroupID, UID: n.UID, TokenHash: uninstallTokenHash(group.Token), Revoked: true}
	if err := tx.Save(&r).Error; err != nil {
		return err
	}
	return tx.Delete(n).Error
}
func disconnectNode(id uint) {
	hubMu.Lock()
	nc := hub[id]
	delete(hub, id)
	hubMu.Unlock()
	if nc != nil && nc.ws != nil {
		nc.ws.Close()
	}
	liveMu.Lock()
	delete(live, id)
	liveMu.Unlock()
}

// 兼容升级前已经离线的节点。清理前只补登记仍有有效指纹的记录。
// 重置密钥会清空原指纹，撤销记录也绝不可被此处的补登记覆盖。
func pruneNodeRows(tx *gorm.DB, before time.Time, groupID, nodeID uint) (int64, error) {
	filter := func() *gorm.DB {
		q := withoutPendingUninstall(tx.Model(&Node{}).Where("nodes.last_seen <= ?", before))
		if groupID != 0 {
			q = q.Where("nodes.group_id=?", groupID)
		}
		if nodeID != 0 {
			q = q.Where("nodes.id=?", nodeID)
		}
		return q
	}
	var rows []struct {
		GroupID             uint
		UID, Token, TLSSPKI string
	}
	err := lockRow(filter()).Select("nodes.group_id, nodes.uid, device_groups.token, nodes.tls_spki").
		Joins("JOIN device_groups ON device_groups.id=nodes.group_id").
		Where("nodes.tls_spki<>'' AND NOT EXISTS (SELECT 1 FROM node_registrations r WHERE r.group_id=nodes.group_id AND r.uid=nodes.uid)").Scan(&rows).Error
	if err != nil {
		return 0, err
	}
	var registrations []NodeRegistration
	for _, row := range rows {
		if validTLSPin(row.TLSSPKI) && row.Token != "" && row.UID != "" {
			registrations = append(registrations, NodeRegistration{GroupID: row.GroupID, UID: row.UID, TokenHash: uninstallTokenHash(row.Token)})
		}
	}
	if len(registrations) > 0 {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&registrations, 100).Error; err != nil {
			return 0, err
		}
	}
	deleted := filter().Delete(&Node{})
	return deleted.RowsAffected, deleted.Error
}
