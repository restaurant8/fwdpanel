package main

import (
	"encoding/json"
	"maps"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// SPKI 的 SHA-256 指纹只接收固定长度的小写十六进制。空串表示旧节点。
func validTLSPin(pin string) bool {
	if len(pin) != 64 {
		return false
	}
	nonzero := false
	for _, ch := range pin {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
		nonzero = nonzero || ch != '0'
	}
	return nonzero
}

// 同时撤销原有凭据和用它登记的节点公钥。保留节点 ID 及其权重等配置。
func resetGroupCredentials(g *DeviceGroup) error {
	return db.Transaction(func(tx *gorm.DB) error { return rotateGroupCredentials(tx, g) })
}

func resetSessionCredentials(c *gin.Context, g *DeviceGroup) error {
	return sessionTransaction(c, func(tx *gorm.DB) error { return rotateGroupCredentials(tx, g) })
}

func rotateGroupCredentials(tx *gorm.DB, g *DeviceGroup) error {
	nextToken, nextKey := randHex(20), randHex(24)
	result := tx.Model(&DeviceGroup{}).Where("id=? AND COALESCE(owner_id,0)=? AND token=?", g.ID, g.OwnerID, g.Token).
		Updates(map[string]any{"token": nextToken, "tunnel_key": nextKey})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	// 旧卸载回执不能删除已用新凭据重新登记的节点。
	nodes := tx.Model(&Node{}).Select("id").Where("group_id=?", g.ID)
	if err := tx.Model(&NodeUninstall{}).Where("node_id IN (?) AND state=?", nodes, "pending").
		Updates(map[string]any{"state": "cancelled", "message": "设备组已重置密钥，旧任务回报已失效"}).Error; err != nil {
		return err
	}
	if err := tx.Where("group_id=?", g.ID).Delete(&NodeRegistration{}).Error; err != nil {
		return err
	}
	if err := tx.Model(&Node{}).Where("group_id = ?", g.ID).UpdateColumn("tls_spki", "").Error; err != nil {
		return err
	}
	g.Token, g.TunnelKey = nextToken, nextKey
	return nil
}

// 仅从通过权限、配额和规则检查的实际路径收集相邻节点组。动态选路仍按原有
// 在线时限过滤；指纹保留到删除、轮换或重置密钥，避免短暂失联时撤销静态线路。
func (r *syncResp) addTLSPeers(tx *gorm.DB) error {
	groups := make(map[uint]bool)
	for _, rule := range r.Rules {
		if rule.TLSFromGroup != 0 {
			groups[rule.TLSFromGroup] = true
		}
		for _, first := range []*syncOut{rule.Out, rule.Next} {
			for o := first; o != nil; o = o.Fallback {
				if o.Reverse || o.Proto == "tls" {
					groups[o.GroupID] = true
				}
			}
		}
	}
	if len(groups) == 0 {
		return nil
	}
	var peers []Node
	if err := tx.Select("id", "group_id", "tls_spki").Where("group_id IN ? AND tls_spki <> ''", slices.Collect(maps.Keys(groups))).Find(&peers).Error; err != nil {
		return err
	}
	r.TLSPeers = make(map[uint]map[uint]string, len(groups))
	for _, peer := range peers {
		if !validTLSPin(peer.TLSSPKI) {
			continue
		}
		if r.TLSPeers[peer.GroupID] == nil {
			r.TLSPeers[peer.GroupID] = make(map[uint]string)
		}
		r.TLSPeers[peer.GroupID][peer.ID] = peer.TLSSPKI
	}
	return nil
}

// 新版出口只允许拨回实际使用自己的入口组，且每个地址必须唯一对应一个有效指纹。
// 旧节点（sources == nil）继续使用原来的反向地址列表，不下发身份字段。
func (r *syncResp) addReverseTargets(tx *gorm.DB, sources map[uint]bool) error {
	var ins []DeviceGroup
	q := tx.Select("id", "config").Where("type = ?", GroupIn)
	if sources != nil {
		q = q.Where("id IN ?", slices.Collect(maps.Keys(sources)))
	}
	if err := q.Find(&ins).Error; err != nil {
		return err
	}
	base := make(map[uint][]uint, len(ins))
	for i := range ins {
		base[ins[i].ID] = ins[i].cfg().ReverseGroup
	}
	var nodes []Node
	if len(base) != 0 {
		if err := tx.Where("group_id IN ? AND rev_port > 0", slices.Collect(maps.Keys(base))).Order("group_id, id").Find(&nodes).Error; err != nil {
			return err
		}
	}
	byAddr := make(map[string]*Node)
	for i := range nodes {
		n := &nodes[i]
		groups := base[n.GroupID]
		if n.ReverseOverride != "" {
			groups = nil
			if json.Unmarshal([]byte(n.ReverseOverride), &groups) != nil {
				continue
			}
		}
		if !routeAvailable(n.LastSeen, nodeOnlineWindow, time.Now()) || !wantsReverse(groups, r.GroupID) {
			continue
		}
		addr := net.JoinHostPort(n.host(), strconv.Itoa(n.RevPort))
		if sources == nil {
			r.Reverse = append(r.Reverse, addr)
			continue
		}
		if _, seen := byAddr[addr]; seen {
			byAddr[addr] = nil // 多个节点上报同一地址，不能根据遍历顺序选择身份。
		} else {
			byAddr[addr] = n
		}
	}
	if sources == nil {
		return nil
	}
	reverseGroups := make(map[uint]bool)
	r.ReversePins = make(map[string]string)
	for addr, n := range byAddr {
		if n == nil || !validTLSPin(n.TLSSPKI) {
			continue
		}
		r.Reverse = append(r.Reverse, addr)
		r.ReversePins[addr] = n.TLSSPKI
		reverseGroups[n.GroupID] = true
	}
	slices.Sort(r.Reverse)
	// 反向连接总是 TLS。正向协议为 WS、HTTP 或 Direct 时，其他来源无需指纹。
	if r.TunnelProto != "tls" {
		for i := range r.Rules {
			if !reverseGroups[r.Rules[i].TLSFromGroup] {
				r.Rules[i].TLSFromGroup = 0
			}
		}
	}
	return nil
}
