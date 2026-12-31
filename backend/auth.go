package main

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const sessionTTL = 7 * 24 * time.Hour

var usernameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{3,32}$`)

func fail(c *gin.Context, code int, msg string) {
	c.AbortWithStatusJSON(code, gin.H{"error": msg})
}

// 驱动错误可能含连接串、约束值或用户提交的私密内容。
func dbFail(c *gin.Context, err error) bool {
	if err == nil {
		return false
	}
	if panelCluster != nil {
		fail(c, 503, "数据暂时不可用，请稍后核对保存结果")
	} else {
		fail(c, 500, "数据库操作失败，请稍后重试")
	}
	return true
}

func authLookupFailed(c *gin.Context, err error) bool {
	if err == nil || errors.Is(err, gorm.ErrRecordNotFound) {
		return false
	}
	c.Header("Retry-After", "2")
	fail(c, 503, "暂时无法验证登录状态，请稍后重试")
	return true
}

func bearer(c *gin.Context) string {
	return strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
}

// 统一会话查询。部分数据库默认排序规则忽略大小写，额外要求原始凭据逐字节匹配。
func sessionUser(tx *gorm.DB, token string) (Session, User, error) {
	if token == "" || len(token) > 64 {
		return Session{}, User{}, gorm.ErrRecordNotFound
	}
	// 同一快照读取账号与会话，避免旧登录刚被注销时又读到新的管理员权限。
	var row struct {
		User
		SessionToken   string
		SessionExpires time.Time
	}
	err := tx.Table("sessions").
		Select("users.*, sessions.token AS session_token, sessions.expire_at AS session_expires").
		Joins("JOIN users ON users.id=sessions.user_id").
		Where("sessions.token=? AND sessions.expire_at>? AND users.enabled=?", token, time.Now(), true).Take(&row).Error
	if err != nil {
		return Session{}, User{}, err
	}
	if row.SessionToken != token || row.ID == 0 {
		return Session{}, User{}, gorm.ErrRecordNotFound
	}
	return Session{Token: token, UserID: row.ID, ExpireAt: row.SessionExpires}, row.User, nil
}

func authRequired(c *gin.Context) {
	_, u, err := sessionUser(db.WithContext(c.Request.Context()), bearer(c))
	if authLookupFailed(c, err) {
		return
	}
	if err != nil {
		fail(c, 401, "未登录或登录已过期")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Set("user", &u)
	if c.Request.Method != http.MethodGet && c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<20)
	}
	c.Next()
}

// 由 authRequired 鉴权的写入即使等待读取请求体或行锁，也不得在注销、禁用、
// 修改密码或角色后使用先前的登录状态。数据库锁仅持有至配置提交。
func sessionTransaction(c *gin.Context, write func(*gorm.DB) error) error {
	return db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if token := bearer(c); token != "" {
			_, current, err := sessionUser(lockRow(tx), token)
			if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && (current.ID != me(c).ID || current.Admin != me(c).Admin) {
				return writeError{401, "登录凭据已失效"}
			}
			if err != nil {
				return err
			}
		}
		return write(tx)
	})
}

func adminRequired(c *gin.Context) {
	if !me(c).Admin {
		fail(c, 403, "需要管理员权限")
		return
	}
	c.Next()
}

func me(c *gin.Context) *User { return c.MustGet("user").(*User) }

type credReq struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// 登录、注册、账户资料与商城响应共用白名单，新增数据库字段不会自动对外公开。
func publicUser(u *User) gin.H {
	var count int64
	hasEgress := u.HasEgress
	if u.ID != 0 && db.Model(&DeviceGroup{}).Where("owner_id = ? AND type = ?", u.ID, GroupOut).Count(&count).Error == nil {
		hasEgress = count > 0
	}
	return gin.H{
		"id": u.ID, "username": u.Username, "admin": u.Admin, "enabled": u.Enabled,
		"allow_device": u.AllowDevice, "has_egress": hasEgress, "group_id": u.GroupID,
		"max_rules": u.MaxRules, "traffic_used": u.TrafficUsed, "traffic_limit": u.TrafficLimit,
		"speed_limit": u.SpeedLimit, "conn_limit": u.ConnLimit, "ip_limit": u.IPLimit,
		"balance": u.Balance, "plan_id": u.PlanID, "auto_renew": u.AutoRenew,
		"tg_bound": u.TGChatID != 0, "push_off": u.PushOff,
		"expire_at": u.ExpireAt, "created_at": u.CreatedAt,
	}
}

func newSession(c *gin.Context, u *User) {
	s := Session{Token: randHex(24), UserID: u.ID, ExpireAt: time.Now().Add(sessionTTL)}
	// 比较密码耗时较长，提交时必须在用户行锁下重新核对，避免在重置或禁用后创建旧会话。
	var fresh User
	err := db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if e := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&fresh, u.ID).Error; e != nil {
			return e
		}
		if !fresh.Enabled || fresh.PasswordHash != u.PasswordHash || fresh.Admin != u.Admin || fresh.Username != u.Username {
			return gorm.ErrRecordNotFound
		}
		return tx.Create(&s).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(c, 401, "账号已变更，请重新登录")
		return
	}
	if dbFail(c, err) {
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, gin.H{"token": s.Token, "user": publicUser(&fresh)})
}

func handleLogin(c *gin.Context) {
	var req credReq
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8<<10)
	if c.ShouldBindJSON(&req) != nil {
		fail(c, 400, "请求格式错误")
		return
	}
	var u User
	err := db.WithContext(c.Request.Context()).First(&u, "username = ?", req.Username).Error
	if authLookupFailed(c, err) {
		return
	}
	if err != nil || bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(req.Password)) != nil {
		fail(c, 401, "用户名或密码错误")
		return
	}
	if !u.Enabled {
		fail(c, 403, "账号已被禁用")
		return
	}
	newSession(c, &u)
}

func validateCred(username, password string) string {
	if !usernameRe.MatchString(username) {
		return "用户名需为 3-32 位字母、数字或 _ . -"
	}
	if len(password) < 6 || len(password) > 72 {
		return "密码长度需为 6-72 位"
	}
	return ""
}

func handleRegister(c *gin.Context) {
	conn := db.WithContext(c.Request.Context())
	site, err := registrationSite(conn)
	if writeFailed(c, err, "无法验证注册设置") {
		return
	}
	var req struct {
		credReq
		CaptchaID string `json:"captcha_id"`
		Captcha   string `json:"captcha"`
		Invite    string `json:"invite"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8<<10)
	if c.ShouldBindJSON(&req) != nil {
		fail(c, 400, "请求格式错误")
		return
	}
	if msg := validateCred(req.Username, req.Password); msg != "" {
		fail(c, 400, msg)
		return
	}
	captcha := site.CaptchaPolicy == 1
	if captcha && !verifyCaptcha(req.CaptchaID, req.Captcha) {
		fail(c, 400, "验证码错误或已失效，请重新输入")
		return
	}
	code := strings.TrimSpace(req.Invite)
	if _, err := resolveInviter(conn, site.RegisterPolicy, code); writeFailed(c, err, "无法验证邀请设置") {
		return
	}
	u := User{Username: req.Username, PasswordHash: hashPassword(req.Password), Enabled: true}
	err = conn.Transaction(func(tx *gorm.DB) error {
		current, err := registrationSite(lockRow(tx))
		if err != nil {
			return err
		}
		if current.CaptchaPolicy == 1 && !captcha {
			return writeError{400, "注册策略已变更，请刷新后输入验证码"}
		}
		u.InviterID, err = resolveInviter(lockRow(tx), current.RegisterPolicy, code)
		if err != nil {
			return err
		}
		if err := tx.Create(&u).Error; err != nil {
			return writeError{409, "用户创建失败，请检查用户名是否已存在"}
		}
		return nil
	})
	if writeFailed(c, err, "无法验证注册设置") {
		return
	}
	newSession(c, &u)
}

func handleLogout(c *gin.Context) {
	tok := bearer(c)
	u := me(c)
	err := db.Where("user_id = ? AND token = ?", u.ID, tok).Delete(&Session{}).Error
	revokeTerminals(u.ID, tok)
	if !dbFail(c, err) {
		c.JSON(200, gin.H{"ok": true})
	}
}

func handleMe(c *gin.Context) { c.JSON(200, publicUser(me(c))) }

func replacePassword(tx *gorm.DB, id uint, hash string) error {
	if err := tx.Model(&User{}).Where("id = ?", id).Updates(map[string]any{
		"password_hash": hash, "api_key": "", "tg_bind_code": "",
	}).Error; err != nil {
		return err
	}
	return tx.Where("user_id = ?", id).Delete(&Session{}).Error
}

func handleChangePassword(c *gin.Context) {
	var req struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8<<10)
	if c.ShouldBindJSON(&req) != nil {
		fail(c, 400, "请求格式错误")
		return
	}
	u := me(c)
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(req.Old)) != nil {
		fail(c, 400, "原密码错误")
		return
	}
	if len(req.New) < 6 || len(req.New) > 72 {
		fail(c, 400, "密码长度需为 6-72 位")
		return
	}
	hash := hashPassword(req.New)
	s := Session{Token: randHex(24), UserID: u.ID, ExpireAt: time.Now().Add(sessionTTL)}
	err := db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var fresh User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&fresh, u.ID).Error; err != nil {
			return err
		}
		if !fresh.Enabled || fresh.PasswordHash != u.PasswordHash {
			return gorm.ErrRecordNotFound
		}
		if _, _, err := sessionUser(tx, bearer(c)); err != nil {
			return err
		}
		if err := replacePassword(tx, u.ID, hash); err != nil {
			return err
		}
		return tx.Create(&s).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(c, 401, "登录信息已变更，请重新登录")
		return
	}
	if dbFail(c, err) {
		return
	}
	revokeTerminals(u.ID, "")
	c.JSON(200, gin.H{"ok": true, "token": s.Token})
}
