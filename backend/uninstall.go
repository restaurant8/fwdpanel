package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"regexp"

	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const uninstallWindow = 10 * time.Minute

// NodeUninstall 保存远程卸载任务。节点关停长连接后，清理任务仍可用一次性的密钥回报。
type NodeUninstall struct {
	NodeID    uint      `gorm:"primaryKey;autoIncrement:false"`
	TokenHash string    `gorm:"size:64;uniqueIndex"`
	State     string    `gorm:"size:16"`
	Message   string    `gorm:"size:500"`
	ExpiresAt time.Time `gorm:"index"`
}

var (
	uninstallMu   sync.Mutex
	serviceNameRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,242}$`)
)

func uninstallTokenHash(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

func withoutPendingUninstall(q *gorm.DB) *gorm.DB {
	pending := db.Model(&NodeUninstall{}).Select("node_id").Where("state = ? AND expires_at > ?", "pending", time.Now())
	return q.Where("nodes.id NOT IN (?)", pending)
}

func reserveUninstall(job *NodeUninstall) (bool, error) {
	serviceMu.Lock()
	defer serviceMu.Unlock()
	var running int64
	if err := db.Model(&RolloutItem{}).Where("node_id = ? AND state IN ?", job.NodeID, openSteps).Count(&running).Error; err != nil || running != 0 {
		return false, err
	}
	if err := db.Model(&ServiceJob{}).Where("node_id = ? AND state IN ?", job.NodeID, []string{"pending", "accepted"}).Count(&running).Error; err != nil || running != 0 {
		return false, err
	}
	uninstallMu.Lock()
	defer uninstallMu.Unlock()
	var existing NodeUninstall
	err := db.First(&existing, job.NodeID).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		return true, db.Create(job).Error
	case err != nil:
		return false, err
	case existing.State == "pending" && time.Now().Before(existing.ExpiresAt):
		return false, nil
	default:
		return true, db.Save(job).Error
	}
}

func handleAdminUninstallNode(c *gin.Context) {
	var req struct {
		ServiceName string `json:"service_name"`
		IP          string `json:"ip"`
	}
	if c.ShouldBindJSON(&req) != nil || !serviceNameRE.MatchString(req.ServiceName) || req.IP == "" {
		fail(c, 400, "请确认要卸载的节点和服务名")
		return
	}
	var n Node
	err := db.First(&n, "id = ?", c.Param("id")).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(c, 404, "节点不存在")
		return
	}
	if dbFail(c, err) {
		return
	}
	nc := getNodeConnection(n.ID)
	if !n.online() || nc == nil {
		fail(c, 409, "节点不在线，无法下发卸载")
		return
	}
	if report := nc.service.snapshot(); nc.serviceName == "" || !report.UninstallEnabled || !report.fresh(time.Now().Unix()) || nc.groupID != n.GroupID {
		fail(c, 409, "节点未授权远程卸载，或授权状态过期。请由服务器所有人在 Linux 菜单中开启")
		return
	}
	if nc.serviceName != req.ServiceName || n.IP != req.IP {
		fail(c, 409, "节点地址或服务名已变更，请刷新探针页后重新确认")
		return
	}
	token := randHex(32)
	job := NodeUninstall{
		NodeID: n.ID, TokenHash: uninstallTokenHash(token),
		State: "pending", ExpiresAt: time.Now().Add(uninstallWindow),
	}
	ok, err := reserveUninstall(&job)
	if dbFail(c, err) {
		return
	}
	if !ok {
		fail(c, 409, "这个节点正在执行维护或批量任务")
		return
	}
	attempted, err := nc.sendWhen(ctlMsg{T: "uninstall", Token: token, ServiceName: nc.serviceName}, func() bool {
		report := nc.service.snapshot()
		if !report.UninstallEnabled || !report.fresh(time.Now().Unix()) || getNodeConnection(n.ID) != nc {
			return false
		}
		q, cancel := dispatchDB(db.WithContext(c.Request.Context()))
		defer cancel()
		return q.Transaction(func(tx *gorm.DB) error {
			if err := recheckAdmin(tx, c); err != nil {
				return err
			}
			var g DeviceGroup
			if err := tx.Joins("JOIN nodes ON nodes.group_id=device_groups.id").Where("nodes.id=? AND nodes.ip=? AND device_groups.id=?", n.ID, n.IP, n.GroupID).Take(&g).Error; err != nil {
				return err
			}
			if !statusVisible(&g, me(c)) || nc.credentialHash != uninstallTokenHash(g.Token) {
				return gorm.ErrRecordNotFound
			}
			return nil
		}) == nil
	})
	if !attempted {
		if dbFail(c, db.Where("node_id=? AND state=? AND token_hash=?", n.ID, "pending", job.TokenHash).Delete(&NodeUninstall{}).Error) {
			return
		}
		fail(c, 409, "授权或节点状态已变化，已取消卸载")
		return
	}
	if err != nil {
		// 写连接失败时无法确定节点是否收到了命令，保留任务等结果，避免重复下发。
		log.Printf("向节点 #%d 下发卸载时连接异常", n.ID)
	} else {
		log.Printf("管理员 #%d 请求卸载节点 #%d", me(c).ID, n.ID)
	}
	c.JSON(http.StatusAccepted, gin.H{"ok": true})
}

func handleNodeUninstallResult(c *gin.Context) {
	token := bearer(c)
	if len(token) != 64 {
		fail(c, 401, "卸载任务密钥无效")
		return
	}
	var req struct {
		OK    *bool  `json:"ok"`
		Error string `json:"error"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	if c.ShouldBindJSON(&req) != nil || req.OK == nil || len(req.Error) > 2000 {
		fail(c, 400, "回报格式错误")
		return
	}
	uninstallMu.Lock()
	defer uninstallMu.Unlock()
	var job NodeUninstall
	err := db.First(&job, "token_hash = ?", uninstallTokenHash(token)).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(c, 401, "卸载任务密钥无效")
		return
	}
	if dbFail(c, err) {
		return
	}
	if job.State != "pending" {
		c.JSON(200, gin.H{"ok": true}) // 回报重试不重复执行删除
		return
	}
	if time.Now().After(job.ExpiresAt) {
		fail(c, 409, "卸载任务已过期")
		return
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		job.State = "failed"
		job.Message = "节点报告卸载失败"
		if *req.OK {
			job.State, job.Message = "done", ""
			var n Node
			if err := tx.First(&n, job.NodeID).Error; err != nil {
				return err
			}
			if err := removeRegistration(tx, &n); err != nil {
				return err
			}
		}
		q := tx.Model(&NodeUninstall{}).Where("node_id=? AND token_hash=? AND state=? AND expires_at>?", job.NodeID, job.TokenHash, "pending", time.Now()).
			Updates(map[string]any{"state": job.State, "message": job.Message})
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return writeError{409, "卸载任务已失效"}
		}
		return nil
	})
	if writeFailed(c, err, "节点登记已失效") {
		return
	}
	if *req.OK {
		disconnectNode(job.NodeID)
		nudgeAll()
	}
	log.Printf("节点 #%d 卸载结果: %s", job.NodeID, job.State)
	c.JSON(200, gin.H{"ok": true})
}
