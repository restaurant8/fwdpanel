package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// 不把计数、对接密钥、排序和分类纳入表单版本；这些字段由各自的接口独立更新。
func groupVersion(g DeviceGroup) string {
	g.Token, g.TrafficUsed, g.CatID = "", 0, 0
	data, _ := json.Marshal(g)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func archiveGroupChanges(tx *gorm.DB, old, next *DeviceGroup) error {
	if old.Ratio == next.Ratio && old.Hops == next.Hops && old.FailoverGroupID == next.FailoverGroupID {
		return nil
	}
	var rules []Rule
	backupOf := tx.Model(&DeviceGroup{}).Select("id").Where("failover_group_id=?", old.ID)
	if err := tx.Where("in_group_id=? OR out_group_id=? OR out_group_id IN (?)", old.ID, old.ID, backupOf).
		Select("id", "user_id", "in_group_id", "out_group_id").Find(&rules).Error; err != nil {
		return err
	}
	return archiveTraffic(tx, rules)
}

func handleAdminCreateGroup(c *gin.Context) { saveAdminGroup(c, true) }
func handleAdminUpdateGroup(c *gin.Context) { saveAdminGroup(c, false) }

func saveAdminGroup(c *gin.Context, create bool) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 128<<10)
	var req groupReq
	if c.ShouldBindJSON(&req) != nil {
		fail(c, 400, "请求格式错误或过大")
		return
	}
	var g DeviceGroup
	err := adminWrite(c, func(tx *gorm.DB) error {
		if create {
			g = DeviceGroup{Type: req.Type, Token: randHex(20), TunnelKey: randHex(24)}
		} else {
			if err := lockRow(tx).First(&g, "id=?", c.Param("id")).Error; err != nil {
				return err
			}
			if v := c.Query("v"); v != "" && v != groupVersion(g) {
				return writeError{409, "设备组已变更，请刷新后重试"}
			}
			req.Type = g.Type
		}
		if msg := req.validate(tx, &g); msg != "" {
			return writeError{400, msg}
		}
		old := g
		req.apply(&g)
		if g.Type == GroupOut && g.TunnelPort == 0 {
			port, err := freeTunnelPort(tx)
			if err != nil {
				return err
			}
			g.TunnelPort = port
		}
		if create {
			return tx.Create(&g).Error
		}
		if err := archiveGroupChanges(tx, &old, &g); err != nil {
			return err
		}
		return tx.Model(&g).Select("Name", "Ratio", "Note", "HideInStatus", "AllowGroups", "OutLimit", "SplitOutPolicy",
			"DirectPolicy", "UDPSmartBind", "ConnectAddr", "PortRange", "InLimit", "Hops", "TunnelPort", "TunnelProto", "OfflineDrain", "FailoverGroupID").Updates(&g).Error
	})
	if writeFailed(c, err, "设备组不存在") {
		return
	}
	if !create {
		if g.HideInStatus == 2 {
			closeGroupTerminals(g.ID)
		}
		nudgeAll()
	}
	c.JSON(200, g)
}

// 除规则直接引用外，还要检查中间跳、备用组及其上的规则。引用清单在事务内生成，
// 不能把读失败当成“无引用”。个人出口可解除本人未使用的备用关系。
func groupReferences(tx *gorm.DB, g *DeviceGroup, personal bool) (string, error) {
	ids := []uint{g.ID}
	var lines []string
	if g.Type == GroupOut {
		var groups []DeviceGroup
		if err := tx.Select("id", "type", "name", "hops", "failover_group_id", "owner_id").
			Where("type=? OR failover_group_id=?", GroupChain, g.ID).Order("id").Find(&groups).Error; err != nil {
			return "", err
		}
		for _, other := range groups {
			if other.Type == GroupChain && containsID(other.HopIDs, g.ID) {
				ids = append(ids, other.ID)
				lines = append(lines, fmt.Sprintf("链式出口 #%d「%s」", other.ID, other.Name))
			} else if other.FailoverGroupID == g.ID {
				ids = append(ids, other.ID)
				if !personal || g.OwnerID != other.OwnerID {
					lines = append(lines, fmt.Sprintf("出口 #%d「%s」使用此备用组", other.ID, other.Name))
				}
			}
		}
	}
	var rules []Rule
	if err := tx.Select("id", "name", "user_id").Where("in_group_id=? OR out_group_id IN ?", g.ID, ids).Order("id").Find(&rules).Error; err != nil {
		return "", err
	}
	for _, r := range rules {
		lines = append(lines, fmt.Sprintf("规则 #%d「%s」（用户 #%d）", r.ID, r.Name, r.UserID))
	}
	if len(lines) == 0 {
		return "", nil
	}
	if personal {
		return "此出口仍被规则、链路或备用配置使用，请先解除引用", nil
	}
	return "设备组仍被以下链路或规则使用，请先修改相关配置\n" + strings.Join(lines, "\n"), nil
}

func handleAdminDeleteGroup(c *gin.Context) {
	var g DeviceGroup
	err := adminWrite(c, func(tx *gorm.DB) error {
		if err := lockRow(tx).First(&g, "id=?", c.Param("id")).Error; err != nil {
			return err
		}
		deps, err := groupReferences(tx, &g, false)
		if err != nil {
			return err
		}
		if deps != "" {
			return writeError{409, deps}
		}
		if err := removeGroupNodes(tx, []uint{g.ID}); err != nil {
			return err
		}
		return tx.Delete(&g).Error
	})
	if writeFailed(c, err, "设备组不存在") {
		return
	}
	kickGroup(g.ID)
	nudgeAll()
	c.JSON(200, gin.H{"ok": true})
}

func closeGroupTerminals(groupID uint) {
	hubMu.Lock()
	var conns []*nodeConn
	for _, nc := range hub {
		if nc.groupID == groupID {
			conns = append(conns, nc)
		}
	}
	hubMu.Unlock()
	for _, nc := range conns {
		nc.closeTerminals(0, "")
	}
}

// 探针和 OpenAPI 的写入范围遵守同一可见性限制。
func updateProbeNode(c *gin.Context, column string, value any) (Node, bool) {
	var n Node
	err := adminWrite(c, func(tx *gorm.DB) error {
		if err := lockRow(tx).First(&n, "id=?", c.Param("id")).Error; err != nil {
			return err
		}
		var g DeviceGroup
		if err := lockRow(tx).First(&g, n.GroupID).Error; err != nil {
			return err
		}
		if !statusVisible(&g, me(c)) || column == "panel_weight" && g.Type != GroupOut {
			return gorm.ErrRecordNotFound
		}
		return tx.Model(&n).Update(column, value).Error
	})
	return n, !writeFailed(c, err, "节点不存在或操作不可用")
}
