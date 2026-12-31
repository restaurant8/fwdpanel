package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 商城：套餐、兑换码保存在 KV 里（由管理页面维护），这里实现购买、兑换、续费和订单。
// 套餐用钱包余额购买；余额通过在线充值（见 pay.go）或管理员「手动记账」增加。

const (
	planPack      = "不限时流量包"
	planPackStack = "不限时流量包（可叠加）"
	planMonthly   = "月付"
	planDaily     = "日付"
)

type plan struct {
	ID        uint    `json:"id"`
	Name      string  `json:"name"`
	Hidden    bool    `json:"hidden"`
	Price     float64 `json:"price"`
	Type      string  `json:"type"`
	Duration  int     `json:"duration"` // 月付/日付：一次购买的月数或天数
	GroupID   uint    `json:"group_id"`
	TrafficGB float64 `json:"traffic_gb"`
	MaxRules  int     `json:"max_rules"`
	Speed     float64 `json:"speed"` // Mbps
	IPLimit   int     `json:"ip_limit"`
	ConnLimit int     `json:"conn_limit"`
	Desc      string  `json:"desc"`
}

func (p *plan) periodic() bool { return p.Type == planMonthly || p.Type == planDaily }

// extend 返回从 from 起延长一个周期后的时间。
func (p *plan) extend(from time.Time) time.Time {
	n := max(p.Duration, 1)
	if p.Type == planDaily {
		return from.AddDate(0, 0, n)
	}
	return from.AddDate(0, n, 0)
}

type redeemCode struct {
	ID       uint    `json:"id"`
	Code     string  `json:"code"`
	PlanID   uint    `json:"plan_id"`
	Discount float64 `json:"discount"` // 折扣比例，100 表示免费
	Remain   int     `json:"remain"`
}

// Order 订单与账目记录。
type Order struct {
	Hidden    bool       `json:"-"`
	Currency  string     `gorm:"size:32" json:"-"`
	ID        uint       `gorm:"primaryKey" json:"id"`
	No        string     `gorm:"uniqueIndex;size:32" json:"no"`
	UserID    uint       `gorm:"index" json:"user_id"`
	Info      string     `json:"info"`
	Amount    float64    `json:"amount"`                // 元。购买为正数（扣余额），手动记账正数为加余额
	Type      string     `gorm:"size:16" json:"type"`   // 购买套餐 / 续费 / 兑换 / 手动记账
	Status    string     `gorm:"size:16" json:"status"` // 已完成
	CreatedAt time.Time  `json:"created_at"`
	PaidAt    *time.Time `json:"paid_at"`
	// 以下只有充值订单使用
	Channel   string  `json:"channel"`    // 支付通道名称
	PayAmount float64 `json:"pay_amount"` // 用户实际要付的金额（含手续费）
	TradeNo   string  `json:"trade_no"`   // 网关的交易号
}

var shopMu sync.Mutex // 购买、兑换、记账都会改余额或兑换码次数，串行执行

func loadPlans() []plan {
	var ps []plan
	getKV("plans", &ps)
	return ps
}

func handleAdminOrders(c *gin.Context) {
	orders := []Order{}
	if dbFail(c, db.Where("hidden = ? OR hidden IS NULL", false).Order("id desc").Limit(2000).Find(&orders).Error) {
		return
	}
	names := map[uint]string{}
	var users []User
	if dbFail(c, db.Select("id", "username").Find(&users).Error) {
		return
	}
	for _, u := range users {
		names[u.ID] = u.Username
	}
	type row struct {
		Order
		Username string `json:"username"`
	}
	out := make([]row, 0, len(orders))
	for _, o := range orders {
		out = append(out, row{o, names[o.UserID]})
	}
	c.JSON(200, out)
}

func handleAdminDeleteOrders(c *gin.Context) {
	var req struct {
		IDs []uint `json:"ids"`
	}
	if c.ShouldBindJSON(&req) != nil || len(req.IDs) == 0 || len(req.IDs) > 2000 {
		fail(c, 400, "请求格式错误")
		return
	}
	if writeFailed(c, adminWrite(c, func(tx *gorm.DB) error {
		return tx.Model(&Order{}).Where("id IN ? AND status <> ?", req.IDs, "待支付").Update("hidden", true).Error
	}), "订单不存在") {
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

// 验证界面与历史配置。金额列沿用旧格式，钱包加减统一使用整数分。
type shopError string

func (e shopError) Error() string { return string(e) }
func validMoney(v float64) bool {
	return math.Abs(v) <= 1e11 && v == float64(cents(v))/100
}
func cents(v float64) int64 { return int64(math.Round(v * 100)) }
func walletChange(tx *gorm.DB, u *User, delta float64) error {
	if !validMoney(delta) || math.IsNaN(u.Balance) || math.Abs(u.Balance) > 1e11 {
		return shopError("金额无效")
	}
	next := cents(u.Balance) + cents(delta)
	if next < 0 {
		return shopError("余额不足")
	}
	if next > 1e13 {
		return shopError("余额超出范围")
	}
	u.Balance = float64(next) / 100
	return tx.Model(u).Update("balance", u.Balance).Error
}
func addOrder(tx *gorm.DB, userID uint, typ, info string, amount float64) error {
	return bookOrder(tx, userID, typ, info, amount, "")
}
func bookOrder(tx *gorm.DB, userID uint, typ, info string, amount float64, no string) error {
	now := time.Now()
	if no == "" {
		no = now.Format("20060102150405") + randHex(8)
	}
	return tx.Create(&Order{No: no, UserID: userID, Info: info, Amount: amount, Type: typ, Status: "已完成", PaidAt: &now}).Error
}
func (p *plan) valid() bool {
	return p.ID != 0 && (p.periodic() || p.Type == planPack || p.Type == planPackStack) && p.Price >= 0 && validMoney(p.Price) && p.Price <= 1e7 && p.Duration >= 0 && p.Duration <= 1200 && p.TrafficGB >= 0 && p.TrafficGB < 1<<32 && p.Speed >= 0 && p.Speed < 1e10 && p.ConnLimit >= 0 && p.IPLimit >= 0 && p.MaxRules >= 0
}
func readKV(tx *gorm.DB, key string, dst any) error {
	var row KV
	if err := tx.Where(&KV{Key: key}).Take(&row).Error; err != nil {
		return err
	}
	return json.Unmarshal([]byte(row.Value), dst)
}
func userTransaction(id uint, action func(*gorm.DB, *User) error) (*User, error) {
	var u User
	if id == 0 {
		return nil, shopError("用户不存在")
	}
	shopMu.Lock()
	defer shopMu.Unlock()
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&u, id).Error; err != nil {
			return err
		}
		return action(tx, &u)
	})
	return &u, err
}

// 浏览器重发同一请求时沿用相同的幂等键。借助已有的订单号唯一约束，
// 余额、权益、兑换次数与重复订单一并回滚。保留没有此请求头的旧客户端。
func orderTransaction(c *gin.Context, id uint, admin bool, action func(*gorm.DB, *User, string) error) (*User, error) {
	key := c.GetHeader("Idempotency-Key")
	var no string
	if key != "" {
		if len(key) < 16 || len(key) > 128 {
			return nil, shopError("请求编号无效")
		}
		sum := sha256.Sum256([]byte(strconv.FormatUint(uint64(me(c).ID), 10) + "\n" + c.Request.URL.Path + "\n" + key))
		no = hex.EncodeToString(sum[:16])
	}
	if id == 0 {
		return nil, shopError("用户不存在")
	}
	var u User
	shopMu.Lock()
	defer shopMu.Unlock()
	err := db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if admin {
			if err := recheckAdmin(tx, c); err != nil {
				return err
			}
		} else if id != me(c).ID {
			return writeError{403, "无权操作此账户"}
		}
		if err := lockRow(tx).First(&u, id).Error; err != nil {
			return err
		}
		if !admin {
			if !u.Enabled {
				return writeError{403, "账号已停用"}
			}
			if token := bearer(c); token != "" {
				_, actor, err := sessionUser(lockRow(tx), token)
				if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && actor.ID != id {
					return writeError{401, "登录凭据已失效"}
				}
				if err != nil {
					return err
				}
			}
		}
		if no != "" {
			var count int64
			if err := tx.Model(&Order{}).Where("no=?", no).Count(&count).Error; err != nil {
				return err
			}
			if count != 0 {
				return writeError{409, "此请求已处理，请在订单中查看"}
			}
		}
		return action(tx, &u, no)
	})
	return &u, err
}
func shopFailed(c *gin.Context, err error) bool {
	if err == nil {
		return false
	}
	var msg shopError
	if errors.As(err, &msg) {
		fail(c, 400, string(msg))
	} else {
		return writeFailed(c, err, "用户或相关配置不存在")
	}
	return true
}
func applyPlan(u *User, p *plan, renew bool) error {
	if !p.valid() {
		return shopError("套餐配置有误")
	}
	traffic := int64(p.TrafficGB * (1 << 30))
	if p.Type == planPackStack && u.PlanID != 0 {
		if u.TrafficLimit == 0 {
			return shopError("当前套餐不限流量，无需叠加")
		}
		if traffic <= 0 || u.TrafficLimit > math.MaxInt64-traffic {
			return shopError("流量额度超出范围")
		}
		u.TrafficLimit += traffic
		return nil
	}
	u.PlanID, u.GroupID, u.MaxRules = p.ID, p.GroupID, p.MaxRules
	u.SpeedLimit, u.IPLimit, u.ConnLimit = int64(p.Speed*125000), p.IPLimit, p.ConnLimit
	u.TrafficLimit, u.TrafficUsed = traffic, 0
	if !p.periodic() {
		u.ExpireAt = nil
		return nil
	}
	from := time.Now()
	if renew && u.ExpireAt != nil && u.ExpireAt.After(from) {
		from = *u.ExpireAt
	}
	exp := p.extend(from)
	if exp.Year() > 9999 {
		return shopError("续费时间超出范围")
	}
	u.ExpireAt = &exp
	return nil
}
func purchase(tx *gorm.DB, u *User, id uint, kind, code, no string, expectedPrice *float64) error {
	if kind != "指定套餐" && !u.Enabled {
		return shopError("账号已停用")
	}
	if kind == "指定套餐" && id == 0 {
		return tx.Model(u).Update("plan_id", 0).Error
	}
	var codes []redeemCode
	var selected *redeemCode
	if kind == "兑换" {
		if err := readKV(tx.Clauses(clause.Locking{Strength: "UPDATE"}), "redeem", &codes); err != nil {
			return err
		}
		for i := range codes {
			if codes[i].Code == code && codes[i].Remain > 0 {
				selected = &codes[i]
				break
			}
		}
		if selected == nil || selected.Discount < 0 || selected.Discount > 100 {
			return shopError("兑换码无效或已用完")
		}
		id = selected.PlanID
	}
	auto := kind == "自动续费"
	renew := auto || kind == "续费"
	if renew {
		if id != 0 && id != u.PlanID {
			return writeError{409, "所用套餐已变更，请刷新后再续费"}
		}
		id = u.PlanID
	}
	var plans []plan
	if err := readKV(tx.Clauses(clause.Locking{Strength: "UPDATE"}), "plans", &plans); err != nil {
		return err
	}
	var p *plan
	for i := range plans {
		if plans[i].ID == id {
			p = &plans[i]
			break
		}
	}
	if p == nil || !p.valid() || kind == "购买套餐" && p.Hidden || renew && !p.periodic() {
		return shopError("套餐不可用，请刷新后再试")
	}
	if expectedPrice != nil && *expectedPrice != p.Price {
		return writeError{409, "套餐价格已变更，请重新确认"}
	}
	price, info := p.Price, p.Name
	if auto {
		window := min(24*time.Hour, time.Until(p.extend(time.Now()))/2)
		renew = u.ExpireAt != nil && time.Until(*u.ExpireAt) < window
		if !u.AutoRenew || (!renew && (u.TrafficLimit == 0 || u.TrafficUsed < u.TrafficLimit)) {
			return errNoRenew
		}
		kind, info = "续费", p.Name+"（自动续费）"
	}
	if selected != nil {
		price = math.Round(float64(cents(price))*(100-selected.Discount)/100) / 100
		selected.Remain--
		raw, err := json.Marshal(codes)
		if err != nil {
			return err
		}
		if err = tx.Model(&KV{Key: "redeem"}).Update("value", string(raw)).Error; err != nil {
			return err
		}
	}
	if kind == "指定套餐" {
		price = 0
	} else if err := walletChange(tx, u, -price); err != nil {
		return err
	}
	if err := applyPlan(u, p, renew); err != nil {
		return err
	}
	if err := tx.Model(u).Select("PlanID", "GroupID", "MaxRules", "SpeedLimit", "IPLimit", "ConnLimit", "TrafficLimit", "TrafficUsed", "ExpireAt").Updates(u).Error; err != nil {
		return err
	}
	return bookOrder(tx, u.ID, kind, info, price, no)
}
func orderPlan(c *gin.Context, kind string) {
	var req struct {
		PlanID        uint     `json:"plan_id"`
		ExpectedPrice *float64 `json:"expected_price"`
		Code          string   `json:"code"`
	}
	if (kind != "续费" || c.Request.ContentLength != 0) && c.ShouldBindJSON(&req) != nil {
		fail(c, 400, "请求格式错误")
		return
	}
	id := me(c).ID
	if kind == "指定套餐" {
		n, e := strconv.ParseUint(c.Param("id"), 10, 32)
		if e != nil || n == 0 {
			fail(c, 400, "用户编号无效")
			return
		}
		id = uint(n)
	}
	u, err := orderTransaction(c, id, kind == "指定套餐", func(tx *gorm.DB, u *User, no string) error {
		return purchase(tx, u, req.PlanID, kind, strings.TrimSpace(req.Code), no, req.ExpectedPrice)
	})
	if shopFailed(c, err) {
		return
	}
	nudgeAll()
	c.JSON(200, publicUser(u))
}
func handleBuyPlan(c *gin.Context)          { orderPlan(c, "购买套餐") }
func handleRenew(c *gin.Context)            { orderPlan(c, "续费") }
func handleRedeem(c *gin.Context)           { orderPlan(c, "兑换") }
func handleAdminSetUserPlan(c *gin.Context) { orderPlan(c, "指定套餐") }
func handleAdminManualOrder(c *gin.Context) {
	var req struct {
		UserID uint `json:"user_id"`
		Info   string
		Amount float64
	}
	if c.ShouldBindJSON(&req) != nil || req.Amount == 0 || len(req.Info) > 1024 {
		fail(c, 400, "请检查金额和说明")
		return
	}
	u, err := orderTransaction(c, req.UserID, true, func(tx *gorm.DB, u *User, no string) error {
		if err := walletChange(tx, u, req.Amount); err != nil {
			return err
		}
		return bookOrder(tx, u.ID, "手动记账", req.Info, req.Amount, no)
	})
	if !shopFailed(c, err) {
		c.JSON(200, gin.H{"balance": u.Balance})
	}
}
func visibleOrder(o Order) gin.H {
	info := o.Info
	switch o.Type {
	case "兑换":
		info, _, _ = strings.Cut(info, "（兑换码 ")
	case "手动记账", "邀请返利":
		info = o.Type
	}
	return gin.H{"id": o.ID, "no": o.No, "type": o.Type, "status": o.Status, "amount": o.Amount, "pay_amount": o.PayAmount, "channel": o.Channel, "created_at": o.CreatedAt, "paid_at": o.PaidAt, "info": info}
}
func handleMyOrders(c *gin.Context) {
	var orders []Order
	if dbFail(c, db.Where("user_id = ? AND (hidden = ? OR hidden IS NULL)", me(c).ID, false).Order("id desc").Limit(500).Find(&orders).Error) {
		return
	}
	out := make([]gin.H, 0, len(orders))
	for _, o := range orders {
		out = append(out, visibleOrder(o))
	}
	c.JSON(200, out)
}

var errNoRenew = errors.New("未到自动续费时间")

func autoRenew() {
	var ids []uint
	if db.Model(&User{}).Where("enabled = ? AND auto_renew = ? AND plan_id > 0", true, true).Pluck("id", &ids).Error != nil {
		return
	}
	changed := false
	for _, id := range ids {
		_, err := userTransaction(id, func(tx *gorm.DB, u *User) error { return purchase(tx, u, 0, "自动续费", "", "", nil) })
		if err == nil {
			changed = true
		}
	}
	if changed {
		nudgeAll()
	}
}
