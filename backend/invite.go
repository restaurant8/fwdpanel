package main

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 邀请注册与返利。
//
// 站点设置里的「邀请注册策略」：0 无限制（有没有邀请码都能注册），1 不允许邀请注册（忽略邀请码），
// 2 仅开放邀请注册（必须有有效的邀请码）。
// 「邀请设置」：启用后，被邀请的用户充值到账时，邀请人按返佣比例获得余额。
// 循环返佣关闭时只对被邀请人的第一笔充值返利，开启时每一笔都返。
// 强制绑定 Telegram 开启时，邀请人必须绑定了 Telegram 才能拿到返利。

type inviteConfig struct {
	Enabled bool    `json:"enabled"`
	Loop    bool    `json:"loop"`
	ForceTG bool    `json:"force_tg"`
	Rate    float64 `json:"rate"`
}

func loadInvite() inviteConfig {
	var c inviteConfig
	getKV("invite", &c)
	return c
}

// 调用方在事务内已锁定最新的用户行，保证并发查看只生成一次且提交后再返回。
func inviteCodeOf(tx *gorm.DB, u *User) error {
	if u.InviteCode != "" {
		return nil
	}
	u.InviteCode = randHex(8)
	return tx.Model(u).Update("invite_code", u.InviteCode).Error
}

// 只有缺少配置才沿用默认值，读库失败或记录损坏时不允许绕过邀请与验证码策略。
func registrationSite(tx *gorm.DB) (siteSettings, error) {
	var s siteSettings
	if err := readKV(tx, "site", &s); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return s, err
	}
	if !allowRegister || s.AllowRegister != nil && !*s.AllowRegister {
		return s, writeError{403, "本站未开放注册"}
	}
	return s, nil
}

// 注册前检查一次，保存时在事务内锁住邀请人重新核对，避免已撤销的邀请继续建立返利关系。
func resolveInviter(tx *gorm.DB, policy int, code string) (uint, error) {
	if policy == 1 || policy == 0 && code == "" {
		return 0, nil
	}
	var cfg inviteConfig
	if err := readKV(tx.Session(&gorm.Session{}), "invite", &cfg); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, err
	}
	if cfg.Enabled && code != "" && len(code) <= 16 {
		var inviters []User
		if err := tx.Select("id", "invite_code").Where("invite_code = ? AND enabled = ?", code, true).Limit(2).Find(&inviters).Error; err != nil {
			return 0, err
		}
		if len(inviters) == 1 && inviters[0].InviteCode == code {
			return inviters[0].ID, nil
		}
	}
	if policy == 2 {
		return 0, writeError{403, "本站仅开放邀请注册，请使用有效的邀请链接"}
	}
	return 0, nil
}

// 与订单状态和用户余额在同一事务内。提交后才发送通知。
func inviteRebate(tx *gorm.DB, u *User, o *Order) (func(), error) {
	if u.InviterID == 0 || u.InviterID == u.ID {
		return nil, nil
	}
	var cfg inviteConfig
	if err := readKV(tx, "invite", &cfg); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if !cfg.Enabled || cfg.Rate <= 0 {
		return nil, nil
	}
	if cfg.Rate > 100 {
		return nil, shopError("返利比例无效")
	}
	var inviter User
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&inviter, u.InviterID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if !inviter.Enabled || cfg.ForceTG && inviter.TGChatID == 0 {
		return nil, nil
	}
	if !cfg.Loop {
		var n int64
		if err := tx.Model(&Order{}).Where("user_id = ? AND type = ? AND status = ?", u.ID, "充值", "已完成").Count(&n).Error; err != nil {
			return nil, err
		}
		if n != 1 {
			return nil, nil
		}
	}
	amount := math.Round(o.Amount*cfg.Rate) / 100
	if amount <= 0 {
		return nil, nil
	}
	if err := walletChange(tx, &inviter, amount); err != nil {
		return nil, err
	}
	if err := addOrder(tx, inviter.ID, "邀请返利", fmt.Sprintf("充值订单 %s", o.No), amount); err != nil {
		return nil, err
	}
	return func() { notifyUser(&inviter, fmt.Sprintf("邀请返利 %.2f 元已到账。", amount)) }, nil
}

// handleMyInvite 返回当前用户的邀请码和已邀请人数。
func handleMyInvite(c *gin.Context) {
	u := me(c)
	var n int64
	if dbFail(c, db.Model(&User{}).Where("inviter_id = ?", u.ID).Count(&n).Error) {
		return
	}
	code := u.InviteCode
	if code == "" {
		err := db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
			var fresh User
			if err := lockRow(tx).First(&fresh, "id=? AND enabled=?", u.ID, true).Error; err != nil {
				return err
			}
			if err := inviteCodeOf(tx, &fresh); err != nil {
				return err
			}
			code = fresh.InviteCode
			return nil
		})
		if writeFailed(c, err, "用户不存在或已停用") {
			return
		}
	}
	cfg := loadInvite()
	c.JSON(200, gin.H{"enabled": cfg.Enabled && loadSite().RegisterPolicy != 1, "code": code, "invited": n, "rate": cfg.Rate})
}

// handleAdminUserInvite 管理员查看某个用户的邀请信息。
func handleAdminUserInvite(c *gin.Context) {
	type invitedAccount struct {
		ID        uint      `json:"id"`
		Username  string    `json:"username"`
		CreatedAt time.Time `json:"created_at"`
	}
	var u User
	var inviter string
	invited := []invitedAccount{}
	err := adminWrite(c, func(tx *gorm.DB) error {
		var err error
		u, err = lockedUser(tx, c.Param("id"))
		if err != nil {
			return err
		}
		if err := tx.Model(&User{}).Select("id", "username", "created_at").Where("inviter_id=?", u.ID).Order("id desc").Find(&invited).Error; err != nil {
			return err
		}
		if u.InviterID != 0 {
			if err := tx.Model(&User{}).Select("username").Where("id=?", u.InviterID).Scan(&inviter).Error; err != nil {
				return err
			}
		}
		return inviteCodeOf(tx, &u)
	})
	if writeFailed(c, err, "用户不存在") {
		return
	}
	c.JSON(200, gin.H{"code": u.InviteCode, "invited": invited, "inviter": inviter, "inviter_id": u.InviterID})
}
