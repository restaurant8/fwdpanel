package main

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// 探针开放接口：给监控脚本、机器人等外部程序用，不需要登录。
// 每个用户有自己的 API 密钥（在探针页生成，可以随时重置或停用），密钥代表这个用户：
// 能看到的内容和他登录后在探针页看到的一样；设置权重、升级节点只有管理员的密钥可以。
// 密钥只能访问 /api/v1/open/ 下的接口，不能当登录凭证用。
//
//	GET  /api/v1/open/status              自己能看到的设备组和节点的探针数据
//	GET  /api/v1/open/nodes/:id           单个节点
//	PUT  /api/v1/open/nodes/:id/weight    （管理员）设置出口权重 {"weight": 5}，0 恢复默认
//	PUT  /api/v1/open/nodes/:id/note      （管理员）设置节点备注 {"note": "..."}
//	POST /api/v1/open/nodes/:id/upgrade   （管理员）为获授权的单个节点创建升级计划（202）
//
// 鉴权：请求头 X-API-Key: <密钥>，或 Authorization: Bearer <密钥>。
func openAuth(c *gin.Context) {
	key := c.GetHeader("X-API-Key")
	if key == "" {
		key = bearer(c)
	}
	if c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8<<10)
	}
	// 只累计鉴权失败，超过预算后先拒绝再查库。独立命名空间避免拖累网页登录。
	source := "probe:" + c.ClientIP()
	if loginLimiter.blocked(source) {
		fail(c, 429, "操作太频繁，请稍后再试")
		return
	}
	var u User
	err := gorm.ErrRecordNotFound
	if key != "" && len(key) <= 64 {
		err = db.WithContext(c.Request.Context()).First(&u, "api_key = ?", key).Error
	}
	if authLookupFailed(c, err) {
		return
	}
	if err != nil || u.APIKey != key || !u.Enabled || (!u.Admin && !u.usable()) {
		if !loginLimiter.allow(source) {
			fail(c, 429, "操作太频繁，请稍后再试")
			return
		}
		fail(c, 401, "API 密钥无效或账号不可用")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Set("user", &u)
	c.Set("probe_request", true)
	c.Next()
}

func registerOpenRoutes(api *gin.RouterGroup) {
	o := api.Group("/open", openAuth, limitByUser)
	o.GET("/status", handleStatus)
	o.GET("/nodes/:id", handleOpenNode)
	o.PUT("/nodes/:id/weight", adminRequired, handleAdminNodeWeight)
	o.PUT("/nodes/:id/note", adminRequired, handleAdminNodeNote)
	o.POST("/nodes/:id/upgrade", adminRequired, handleAdminUpgradeNode)
}

// statusVisible 判断用户能不能在探针里看到这个设备组，规则和探针页一致。
func statusVisible(g *DeviceGroup, u *User) bool {
	if g.HideInStatus == 2 || (g.HideInStatus == 1 && !u.Admin) || g.Type == GroupChain {
		return false
	}
	// 调度器与质量报表使用无用户 ID 的内部管理员视图，真实管理员仍需启用。
	if u.Admin {
		return u.ID == 0 || u.Enabled
	}
	return u.usable() && groupAllowsUser(g, u)
}

func handleOpenNode(c *gin.Context) {
	u := me(c)
	var n Node
	if db.First(&n, "id = ?", c.Param("id")).Error != nil {
		fail(c, 404, "节点不存在")
		return
	}
	g := loadGroup(n.GroupID)
	if g == nil || !statusVisible(g, u) {
		fail(c, 404, "节点不存在") // 看不到的节点和不存在的节点不作区分
		return
	}
	c.JSON(200, gin.H{"node": statusRow(&n, u.Admin), "group_id": g.ID, "group_name": g.Name, "group_type": g.Type})
}

// ---------- 自己的密钥 ----------

func handleGetProbeAPI(c *gin.Context) {
	c.JSON(200, gin.H{"key": me(c).APIKey})
}

func setProbeAPIKey(c *gin.Context, key string) {
	u := me(c)
	err := db.Transaction(func(tx *gorm.DB) error {
		var current User
		if e := lockRow(tx).First(&current, u.ID).Error; e != nil {
			return e
		}
		if !current.Enabled || current.PasswordHash != u.PasswordHash || current.Admin != u.Admin || current.APIKey != u.APIKey {
			return writeError{409, "凭据已发生变化，请刷新后重试"}
		}
		if token := bearer(c); token != "" {
			s, _, e := sessionUser(tx, token)
			if errors.Is(e, gorm.ErrRecordNotFound) || e == nil && s.UserID != u.ID {
				return writeError{401, "登录已过期"}
			}
			if e != nil {
				return e
			}
		}
		return tx.Model(&current).Update("api_key", key).Error
	})
	if writeFailed(c, err, "账号不存在") {
		return
	}
	c.JSON(200, gin.H{"key": key})
}

// handleResetProbeAPI 生成一个新密钥，旧密钥立即失效。
func handleResetProbeAPI(c *gin.Context) { setProbeAPIKey(c, randHex(20)) }

func handleDisableProbeAPI(c *gin.Context) { setProbeAPIKey(c, "") }
