package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 仅把业务校验错误返回给用户。
type writeError struct {
	code    int
	message string
}

func (e writeError) Error() string { return e.message }
func writeFailed(c *gin.Context, err error, missing string) bool {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(c, 404, missing)
		return true
	}
	var input writeError
	if errors.As(err, &input) {
		fail(c, input.code, input.message)
		return true
	}
	return dbFail(c, err)
}

func lockRow(tx *gorm.DB) *gorm.DB { return tx.Clauses(clause.Locking{Strength: "UPDATE"}) }

func lockedUser(tx *gorm.DB, id string) (User, error) {
	var u User
	n, e := strconv.ParseUint(id, 10, 32)
	if e != nil || n == 0 {
		return u, gorm.ErrRecordNotFound
	}
	err := lockRow(tx).First(&u, "id=?", n).Error
	return u, err
}

// 只把可编辑的资料和权限纳入版本，不因转发计量或充值误报资料冲突。
func profileVersion(u *User) string {
	data, _ := json.Marshal([]any{u.ID, u.Username, u.Enabled, u.Admin, u.AllowDevice, u.GroupID, u.TrafficLimit, u.ExpireAt, u.MaxRules, u.SpeedLimit, u.IPLimit, u.ConnLimit, u.Note})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

type userProfile struct {
	User
	Version string `json:"profile_version"`
}

func handleAdminResetPassword(c *gin.Context) {
	password := randHex(8)
	hash := hashPassword(password)
	var uid uint
	err := adminWrite(c, func(tx *gorm.DB) error {
		u, e := lockedUser(tx, c.Param("id"))
		if e != nil {
			return e
		}
		uid = u.ID
		return replacePassword(tx, uid, hash)
	})
	if writeFailed(c, err, "用户不存在") {
		return
	}
	revokeTerminals(uid, "")
	log.Printf("管理员 #%d 重置了用户 #%d 的密码并撤销凭据", me(c).ID, uid)
	c.JSON(200, gin.H{"password": password})
}

func handleAdminUpdateUser(c *gin.Context) {
	var req userReq
	var fields map[string]json.RawMessage
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10))
	if err != nil || json.Unmarshal(raw, &fields) != nil || json.Unmarshal(raw, &req) != nil || len(fields) == 0 {
		fail(c, 400, "请求格式错误")
		return
	}
	if req.Password != "" {
		fail(c, 400, "请单独重置密码")
		return
	}
	if msg := req.validate(); msg != "" {
		fail(c, 400, msg)
		return
	}
	// 旧页面携带的 balance / traffic_used 只是快照。它们不参与资料写入。
	columns := map[string]any{
		"admin": req.Admin, "enabled": req.Enabled, "allow_device": req.AllowDevice,
		"traffic_limit": req.TrafficLimit, "expire_at": req.ExpireAt, "max_rules": req.MaxRules,
		"group_id": req.GroupID, "speed_limit": req.SpeedLimit, "ip_limit": req.IPLimit,
		"conn_limit": req.ConnLimit, "note": req.Note,
	}
	for key := range columns {
		if data, ok := fields[key]; !ok {
			delete(columns, key)
		} else if string(data) == "null" && key != "expire_at" {
			fail(c, 400, "资料字段不能留空")
			return
		}
	}
	if len(columns) == 0 {
		fail(c, 400, "请选择要更新的资料，余额和已用流量请单独调整")
		return
	}
	var user User
	var revoke bool
	err = adminWrite(c, func(tx *gorm.DB) error {
		u, e := lockedUser(tx, c.Param("id"))
		if e != nil {
			return e
		}
		if req.ProfileVersion != "" && req.ProfileVersion != profileVersion(&u) {
			return writeError{409, "资料或权限已变更，请刷新后重新编辑"}
		}
		if u.ID == me(c).ID && (columns["admin"] == false || columns["enabled"] == false) {
			return writeError{400, "不能取消自己的管理员权限或禁用自己"}
		}
		// 提权同样撤销已有登录和探针密钥，旧凭据不会继承新增权限。
		revoke = fields["admin"] != nil && u.Admin != req.Admin ||
			fields["enabled"] != nil && u.Enabled != req.Enabled ||
			fields["group_id"] != nil && u.GroupID != req.GroupID ||
			req.AllowDevice != nil && u.AllowDevice != *req.AllowDevice
		if revoke {
			columns["api_key"] = ""
			columns["tg_bind_code"] = ""
		}
		if e := tx.Model(&User{}).Where("id=?", u.ID).Updates(columns).Error; e != nil {
			return e
		}
		if revoke {
			if e := tx.Where("user_id=?", u.ID).Delete(&Session{}).Error; e != nil {
				return e
			}
		}
		return tx.First(&user, u.ID).Error
	})
	if writeFailed(c, err, "用户不存在") {
		return
	}
	if revoke {
		revokeTerminals(user.ID, "")
		log.Printf("管理员 #%d 变更用户 #%d 权限并撤销凭据", me(c).ID, user.ID)
	}
	if len(columns) != 1 || fields["note"] == nil {
		nudgeAll()
	}
	c.JSON(200, userProfile{user, profileVersion(&user)})
}

func validCents(n float64) bool {
	return n >= 0 && validMoney(n)
}

// 绝对值调整必须带上当时看到的值，只比较被调整的字段；入账、流量变化后阻止旧页面覆盖。
func handleAdminAdjustUser(c *gin.Context) {
	var req struct {
		Balance     *float64 `json:"balance"`
		SeenBalance *float64 `json:"expected_balance"`
		Used        *int64   `json:"traffic_used"`
		SeenUsed    *int64   `json:"expected_traffic_used"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF ||
		(req.Balance == nil) == (req.Used == nil) ||
		(req.Balance == nil) != (req.SeenBalance == nil) || (req.Used == nil) != (req.SeenUsed == nil) ||
		req.Balance != nil && (!validCents(*req.Balance) || !validCents(*req.SeenBalance)) ||
		req.Used != nil && (*req.Used < 0 || *req.SeenUsed < 0) {
		fail(c, 400, "一次只能调整余额或已用流量，并需提供当前值")
		return
	}
	var uid uint
	kind := "流量"
	err := adminWrite(c, func(tx *gorm.DB) error {
		u, e := lockedUser(tx, c.Param("id"))
		if e != nil {
			return e
		}
		uid = u.ID
		if req.Used != nil {
			if u.TrafficUsed != *req.SeenUsed {
				return writeError{409, "流量已变更，请刷新后重新确认"}
			}
			return tx.Model(&u).Update("traffic_used", *req.Used).Error
		}
		kind = "余额"
		if cents(u.Balance) != cents(*req.SeenBalance) {
			return writeError{409, "余额已变更，请刷新后重新确认"}
		}
		delta := float64(cents(*req.Balance)-cents(u.Balance)) / 100
		if delta == 0 {
			return nil
		}
		if e := walletChange(tx, &u, delta); e != nil {
			return e
		}
		return addOrder(tx, u.ID, "手动记账", "管理员调整余额", delta)
	})
	if writeFailed(c, err, "用户不存在") {
		return
	}
	log.Printf("管理员 #%d 调整了用户 #%d 的%s", me(c).ID, uid, kind)
	if req.Used != nil {
		nudgeAll()
	}
	c.JSON(200, gin.H{"ok": true})
}

func handleAdminResetTraffic(c *gin.Context) {
	err := adminWrite(c, func(tx *gorm.DB) error {
		u, e := lockedUser(tx, c.Param("id"))
		if e != nil {
			return e
		}
		return tx.Model(&u).Update("traffic_used", 0).Error
	})
	if writeFailed(c, err, "用户不存在") {
		return
	}
	nudgeAll()
	c.JSON(200, gin.H{"ok": true})
}

// 删除的是面板登记、会话及转发授权，不派发卸载命令。保留订单、流量日报与历史结算归属。
func removeUser(c *gin.Context, id string, expiredOnly bool) (bool, error) {
	var uid uint
	var groups []uint
	var rules []Rule
	err := adminWrite(c, func(tx *gorm.DB) error {
		u, e := lockedUser(tx, id)
		if expiredOnly && errors.Is(e, gorm.ErrRecordNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		if u.ID == me(c).ID {
			return writeError{400, "不能删除自己"}
		}
		if expiredOnly && (u.Admin || u.ExpireAt == nil || !u.ExpireAt.Before(time.Now()) || u.Balance != 0) {
			return nil
		}
		var pending int64
		if err := tx.Model(&Order{}).Where("user_id=? AND type=? AND status=?", u.ID, "充值", "待支付").Count(&pending).Error; err != nil {
			return err
		}
		if pending > 0 || u.Balance != 0 {
			if expiredOnly {
				return nil
			}
			return writeError{409, "用户还有余额或未结清的充值订单，请先核对并结清账目"}
		}
		if err := lockRow(tx).Where("user_id=?", u.ID).Find(&rules).Error; err != nil {
			return err
		}
		if expiredOnly && len(rules) > 0 {
			return nil
		}
		if err := lockRow(tx).Model(&DeviceGroup{}).Where("owner_id=?", u.ID).Order("id").Pluck("id", &groups).Error; err != nil {
			return err
		}
		if len(rules) > 0 {
			if err := archiveTraffic(tx, rules); err != nil {
				return err
			}
			if err := tx.Where("user_id=?", u.ID).Delete(&Rule{}).Error; err != nil {
				return err
			}
		}
		if len(groups) > 0 {
			if err := tx.Model(&DeviceGroup{}).Where("failover_group_id IN ?", groups).Update("failover_group_id", 0).Error; err != nil {
				return err
			}
			if err := removeGroupNodes(tx, groups); err != nil {
				return err
			}
			if err := tx.Where("owner_id=?", u.ID).Delete(&DeviceGroup{}).Error; err != nil {
				return err
			}
		}
		for _, m := range []any{&RuleGroup{}, &Session{}} {
			if err := tx.Where("user_id=?", u.ID).Delete(m).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&User{}).Where("inviter_id=?", u.ID).Update("inviter_id", 0).Error; err != nil {
			return err
		}
		uid = u.ID
		return tx.Delete(&u).Error
	})
	if err != nil || uid == 0 {
		return false, err
	}
	revokeTerminals(uid, "")
	for _, id := range groups {
		kickGroup(id)
	}
	for _, r := range rules {
		clearRuleStatus(r.ID)
	}
	log.Printf("管理员 #%d 删除用户 #%d，撤销 %d 个个人出口和 %d 条规则", me(c).ID, uid, len(groups), len(rules))
	return true, nil
}

func handleAdminDeleteUser(c *gin.Context) {
	_, err := removeUser(c, c.Param("id"), false)
	if writeFailed(c, err, "用户不存在") {
		return
	}
	nudgeAll()
	c.JSON(200, gin.H{"ok": true})
}

func removeGroupNodes(tx *gorm.DB, ids []uint) error {
	if len(ids) == 0 {
		return nil
	}
	if err := tx.Where("group_id IN ?", ids).Delete(&ServicePolicy{}).Error; err != nil {
		return err
	}
	if err := finishServiceJob(tx.Model(&ServiceJob{}).Where("group_id IN ? AND state IN ?", ids, []string{"pending", "accepted"}), "failed", "设备组已移除", time.Now().Unix()); err != nil {
		return err
	}
	sub := tx.Model(&Node{}).Select("id").Where("group_id IN ?", ids)
	if err := tx.Where("node_id IN (?)", sub).Delete(&NodeUninstall{}).Error; err != nil {
		return err
	}
	if err := tx.Where("group_id IN ?", ids).Delete(&NodeRegistration{}).Error; err != nil {
		return err
	}
	return tx.Where("group_id IN ?", ids).Delete(&Node{}).Error
}

func handleAdminClean(c *gin.Context) {
	var req struct {
		Kind string `json:"kind"`
	}
	if c.ShouldBindJSON(&req) != nil {
		fail(c, 400, "请求格式错误")
		return
	}
	deleted := 0
	switch req.Kind {
	case "users":
		var ids []uint
		if dbFail(c, db.Model(&User{}).Where("admin=? AND expire_at < ? AND balance=0", false, time.Now()).Order("id").Pluck("id", &ids).Error) {
			return
		}
		for _, id := range ids {
			ok, err := removeUser(c, strconv.FormatUint(uint64(id), 10), true)
			if writeFailed(c, err, "用户不存在") {
				if deleted > 0 {
					nudgeAll()
				}
				return
			}
			if ok {
				deleted++
			}
		}
	case "rules":
		var ids []uint
		err := adminWrite(c, func(tx *gorm.DB) error {
			var err error
			ids, err = cleanRules(tx)
			return err
		})
		if writeFailed(c, err, "规则不存在") {
			return
		}
		deleted = len(ids)
		for _, id := range ids {
			clearRuleStatus(id)
		}
	default:
		fail(c, 400, "不支持的清理类型")
		return
	}
	if deleted > 0 {
		nudgeAll()
	}
	c.JSON(200, gin.H{"deleted": deleted})
}

// 身份中间件执行后，读取请求体或计算密码散列仍可能耗时。提交敏感写入前再次锁定并
// 核对操作人及其凭据，凭据已过期或已撤权时不再执行。整个事务不等待外部请求。
func recheckAdmin(tx *gorm.DB, c *gin.Context) error {
	actor := me(c)
	if !actor.Admin {
		return writeError{403, "需要管理员权限"}
	}
	var current User
	var err error
	if c.GetBool("probe_request") {
		err = lockRow(tx).First(&current, "id=? AND enabled=? AND api_key=?", actor.ID, true, actor.APIKey).Error
		if err == nil && (actor.APIKey == "" || current.APIKey != actor.APIKey) {
			return writeError{401, "探针密钥已失效"}
		}
	} else {
		_, current, err = sessionUser(lockRow(tx), bearer(c))
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return writeError{401, "登录凭据已失效"}
	}
	if err != nil {
		return err
	}
	if current.ID != actor.ID || !current.Admin {
		return writeError{403, "管理员权限已失效"}
	}
	return nil
}

func adminWrite(c *gin.Context, write func(*gorm.DB) error) error {
	return db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := recheckAdmin(tx, c); err != nil {
			return err
		}
		return write(tx)
	})
}
