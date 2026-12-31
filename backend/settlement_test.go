package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func testCharge(t *testing.T) (*User, *User, func() int) {
	t.Helper()
	u := sampleDB(t)
	parent := &User{Username: "sponsor", Enabled: true}
	if err := db.Create(parent).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(u).Update("inviter_id", parent.ID).Error; err != nil {
		t.Fatal(err)
	}
	ch := payChannel{Name: "local", Type: "epay", PID: "fake-merchant", Secret: "fixture", Enabled: true}
	saveKV("invite", inviteConfig{Enabled: true, Rate: 10})
	saveKV("pay", payConfig{Channels: []payChannel{ch}})
	o := Order{UserID: u.ID, No: "local-order", Type: "充值", Status: "待支付", Amount: 30, PayAmount: 33, Channel: ch.Name}
	if err := db.Create(&o).Error; err != nil {
		t.Fatal(err)
	}
	p := map[string]string{"out_trade_no": o.No, "pid": ch.PID, "money": "33.00", "trade_status": "TRADE_SUCCESS", "trade_no": "mock-trade"}
	p["sign"] = md5hex(signString(p) + ch.Secret)
	form := url.Values{}
	for k, v := range p {
		form.Set(k, v)
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/:no", handlePayNotify)
	return u, parent, func() int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/"+o.No, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.ServeHTTP(w, req)
		return w.Code
	}
}

func TestPaymentAtomicRebateAndRepeat(t *testing.T) {
	u, parent, notify := testCharge(t)
	if err := db.Exec(`CREATE TRIGGER reject_rebate BEFORE INSERT ON orders WHEN NEW.type = '邀请返利'
 BEGIN SELECT RAISE(ABORT,'test');END`).Error; err != nil {
		t.Fatal(err)
	}
	if notify() != 503 {
		t.Fatal("failed rebate acknowledged")
	}
	var o Order
	if db.First(u).Error != nil || db.First(parent).Error != nil || db.First(&o).Error != nil || u.Balance != 0 || parent.Balance != 0 || o.Status != "待支付" {
		t.Fatal("partial settlement")
	}
	if err := db.Exec("DROP TRIGGER reject_rebate").Error; err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if notify() != 200 {
				t.Error("callback was not idempotent")
			}
		})
	}
	wg.Wait()
	var n int64
	if db.First(u).Error != nil || db.First(parent).Error != nil || db.Model(&Order{}).Count(&n).Error != nil || u.Balance != 30 || parent.Balance != 3 || n != 2 {
		t.Fatal("incorrect balances or duplicate ledger")
	}
}

func TestGatewayDoesNotBlockWallet(t *testing.T) {
	u, _, _ := testCharge(t)
	saveKV("pay", payConfig{Channels: []payChannel{{Name: "local", Type: "tokenpay", Enabled: true, Secret: "fixture"}}})
	reader, writer := io.Pipe()
	defer reader.Close()
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Params = gin.Params{{Key: "no", Value: "local-order"}}
		c.Request = httptest.NewRequest("POST", "/", reader)
		close(started)
		handlePayNotify(c)
	}()
	<-started
	if _, err := writer.Write([]byte("{")); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := userTransaction(u.ID, func(tx *gorm.DB, u *User) error { return walletChange(tx, u, 1) })
		result <- err
	}()
	select {
	case err := <-result:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Error("gateway read blocked wallet")
	}
	writer.Close()
	<-done
}
func TestLocalGatewayAmountAndCurrency(t *testing.T) {
	old := cryptomusBase
	defer func() { cryptomusBase = old }()
	for _, tc := range []struct {
		amount, cur, id, status string
		paid                    bool
	}{
		{"12.00", "CNY", "local", "paid", true}, {"11.99", "CNY", "local", "paid", false}, {"12", "USD", "local", "paid", false}, {"12", "CNY", "other", "paid", false}, {"12", "CNY", "local", "pending", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"state":0,"result":{"order_id":%q,"uuid":"abc","payment_status":%q,"amount":%q,"currency":%q}}`, tc.id, tc.status, tc.amount, tc.cur)
		}))
		cryptomusBase = srv.URL
		paid, _, _, _ := verifyNotify(&payChannel{Type: "cryptomus", Secret: "dummy"}, &Order{No: "local", PayAmount: 12}, nil)
		srv.Close()
		if paid != tc.paid {
			t.Fatal("amount/currency mismatch", tc)
		}
	}
	for _, raw := range []string{"javascript:message()", "//gateway.example", "https://name@bad.example", "https://bad.example\\x", "data:text/html,test"} {
		if paymentURL(raw) {
			t.Error("unsafe redirect")
		}
	}
}

func TestRedeemRollbackAndStaleEditor(t *testing.T) {
	u := sampleDB(t)
	saveKV("plans", []plan{{ID: 1, Name: "daily", Type: planDaily, Price: 1, TrafficGB: 2}})
	saveKV("redeem", []redeemCode{{ID: 5, Code: "demo", PlanID: 1, Remain: 1, Discount: 100}})
	var row KV
	if err := db.Take(&row, &KV{Key: "redeem"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TRIGGER reject_order BEFORE INSERT ON orders BEGIN SELECT RAISE(ABORT,'test');END`).Error; err != nil {
		t.Fatal(err)
	}
	redeem := func() int { return request(t, u, handleRedeem, "POST", `{"code":"demo"}`).Code }
	if redeem() == 200 {
		t.Fatal("failed debit accepted")
	}
	if err := db.Exec("DROP TRIGGER reject_order").Error; err != nil {
		t.Fatal(err)
	}
	if redeem() != 200 || redeem() != 400 {
		t.Fatal("redemption was not atomic")
	}
	if err := db.Transaction(func(tx *gorm.DB) error { return saveSetting(tx, "redeem", settingTag(row.Value), row.Value) }); err != errSettingConflict {
		t.Fatal("stale admin reset a spent code", err)
	}
	if err := db.First(u).Error; err != nil {
		t.Fatal(err)
	}
	if u.PlanID != 1 || u.TrafficLimit != 2<<30 {
		t.Fatal("plan not activated")
	}
}

func TestDailyRenewalAndCashPrecision(t *testing.T) {
	u := sampleDB(t)
	saveKV("plans", []plan{{ID: 1, Name: "daily", Type: planDaily, Price: 0.1, Duration: 1}})
	exp := time.Now().Add(-time.Minute)
	if err := db.Model(u).Updates(map[string]any{"plan_id": 1, "auto_renew": true, "enabled": false, "expire_at": exp, "balance": 0.30}).Error; err != nil {
		t.Fatal(err)
	}
	autoRenew()
	if db.First(u).Error != nil || u.Balance != 0.30 {
		t.Fatal("disabled account billed")
	}
	if err := db.Model(u).Update("enabled", true).Error; err != nil {
		t.Fatal(err)
	}
	autoRenew()
	autoRenew()
	if db.First(u).Error != nil || u.Balance != 0.20 {
		t.Fatal("charged twice or lost precision")
	}
	if applyPlan(u, &plan{ID: 2, Type: planPackStack, TrafficGB: 1}, false) == nil || u.TrafficLimit != 0 {
		t.Fatal("unlimited quota reduced")
	}
}

func TestDeletedAndMovedRulesStillSettle(t *testing.T) {
	for _, remove := range []bool{true, false} {
		req := trafficFixture(t)
		var r Rule
		if err := db.First(&r).Error; err != nil {
			t.Fatal(err)
		}
		err := db.Transaction(func(tx *gorm.DB) error {
			if err := archiveTraffic(tx, []Rule{r}); err != nil {
				return err
			}
			if remove {
				return tx.Delete(&r).Error
			}
			return tx.Model(&r).Update("in_group_id", 2).Error
		})
		if err != nil {
			t.Fatal(err)
		}
		syncNodeForTest(t, "fixture", req, 200)
		syncNodeForTest(t, "fixture", req, 200)
		var u User
		var daily TrafficDaily
		if db.First(&u).Error != nil || db.First(&daily).Error != nil || u.TrafficUsed != 150 || daily.Bytes != 100 {
			t.Fatal("receipt without historical settlement")
		}
		req.Traffic[1] = math.MaxInt64
		syncNodeForTest(t, "fixture", req, 422)
	}
}
func TestTGErrorDoesNotEchoCredentials(t *testing.T) {
	old := tgAPIBase
	defer func() { tgAPIBase = old }()
	const secret = "fixture-credential"
	tgAPIBase = "://not-a-url"
	if err := tgCall(secret, "getMe", nil, nil); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("request error disclosed credential")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(gin.H{"ok": false, "description": secret})
	}))
	defer srv.Close()
	tgAPIBase = srv.URL
	if err := tgCall(secret, "getMe", nil, nil); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("provider error disclosed credential")
	}
}

func TestSignedLocalNotifications(t *testing.T) {
	for _, kind := range []string{"tokenpay", "epusdt"} {
		ch := payChannel{Type: kind, Secret: randHex(8)}
		o := Order{No: "local", UserID: 42, PayAmount: 10.25}
		for _, tc := range []string{"paid", "wrong-amount", "wrong-order", "not-paid", "bad-signature", "wrong-currency", "wrong-user"} {
			p := map[string]string{"order_id": "local", "amount": "10.25", "status": "2", "trade_id": "demo"}
			sign, amount, order, status := "signature", "amount", "order_id", "status"
			if kind == "tokenpay" {
				p = map[string]string{"Id": "demo", "OutOrderId": "local", "OrderUserKey": "42", "Currency": "USDT_TRC20", "Status": "1", "ActualAmount": "10.25"}
				sign, amount, order, status = "Signature", "ActualAmount", "OutOrderId", "Status"
			}
			switch tc {
			case "wrong-amount":
				p[amount] = "10.24"
			case "wrong-order":
				p[order] = "other"
			case "not-paid":
				p[status] = "0"
			case "wrong-currency":
				if kind == "epusdt" {
					continue
				}
				p["Currency"] = "other"
			case "wrong-user":
				if kind == "epusdt" {
					continue
				}
				p["OrderUserKey"] = "43"
			}
			p[sign] = md5hex(signString(p) + ch.Secret)
			if tc == "bad-signature" {
				p[sign] = "invalid"
			}
			b, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/", strings.NewReader(string(b)))
			paid, trade, _, err := verifyNotify(&ch, &o, c)
			if paid != (tc == "paid") || paid && (err != nil || trade != "demo") {
				t.Fatalf("%s %s", kind, tc)
			}
		}
	}
}

func TestPurchasePriceChange(t *testing.T) {
	u := sampleDB(t)
	if err := db.Model(u).Update("balance", 100).Error; err != nil {
		t.Fatal(err)
	}
	saveKV("plans", []plan{{ID: 1, Name: "demo", Price: 12, Type: planMonthly, Duration: 1}})
	w := request(t, u, handleBuyPlan, "POST", `{"plan_id":1,"expected_price":10}`)
	if w.Code != 409 || db.First(u).Error != nil || u.Balance != 100 || u.PlanID != 0 {
		t.Fatal("old quote charged", w.Code)
	}
	w = request(t, u, handleBuyPlan, "POST", `{"plan_id":1,"expected_price":12}`)
	if w.Code != 200 || db.First(u).Error != nil || u.Balance != 88 || u.PlanID != 1 {
		t.Fatal("correct price rejected", w.Code)
	}
}
