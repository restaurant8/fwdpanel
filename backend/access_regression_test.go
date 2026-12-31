package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"
)

// 使用独立临时库和真实路由。所有凭据仅在测试时创建。
func accessRouter(t *testing.T) (*gin.Engine, *User, *User, string) {
	t.Helper()
	member := sampleDB(t)
	admin := &User{ID: 23, Username: "operator", Enabled: true, Admin: true}
	session := randHex(24)
	pinFixture(t, admin, &Session{Token: session, UserID: admin.ID, ExpireAt: time.Now().Add(time.Hour)})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerRoutes(r.Group("/api/v1"))
	return r, admin, member, session
}
func accessRequest(router http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	router.ServeHTTP(w, req)
	return w
}
func accessStatus(t *testing.T, r http.Handler, method, path, token, body string, code int) string {
	t.Helper()
	w := accessRequest(r, method, path, token, body)
	if w.Code != code {
		t.Fatalf("%s %s: got %d, want %d", method, path, w.Code, code)
	}
	return w.Body.String()
}

func TestAccountPrivacySessionRotationAndRollback(t *testing.T) {
	r, _, u, admin := accessRouter(t)
	pw := randHex(6)
	u.PasswordHash = hashPassword(pw)
	u.Note = "internal-only"
	u.InviterID = 44
	u.TGChatID = 88
	u.APIKey = randHex(20)
	if err := db.Save(u).Error; err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(credReq{Username: u.Username, Password: pw})
	login := accessStatus(t, r, "POST", "/auth/login", "", string(raw), 200)
	var saved struct{ Token string }
	if json.Unmarshal([]byte(login), &saved) != nil || saved.Token == "" {
		t.Fatal("missing session")
	}
	profile := accessStatus(t, r, "GET", "/user/me", saved.Token, "", 200)
	for _, s := range []string{login, profile} {
		for _, field := range []string{"note", "internal-only", "tg_chat_id", "inviter_id", "password_hash", u.APIKey} {
			if strings.Contains(s, field) {
				t.Fatal("internal field exposed")
			}
		}
		if !strings.Contains(s, `"tg_bound":true`) {
			t.Fatal("missing binding state")
		}
	}
	accessStatus(t, r, "GET", "/admin/users", saved.Token, "", 403)
	accessStatus(t, r, "GET", "/open/status", u.APIKey, "", 200)
	failDelete := true
	if err := db.Callback().Delete().Before("gorm:delete").Register("test:account-rollback", func(tx *gorm.DB) {
		if failDelete && tx.Statement.Table == "sessions" {
			tx.AddError(errors.New("private database error"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	if s := accessStatus(t, r, "POST", "/admin/users/17/password", admin, "", 500); strings.Contains(s, "private database error") {
		t.Fatal("database error exposed")
	}
	failDelete = false
	var unchanged User
	if db.First(&unchanged, u.ID).Error != nil || unchanged.PasswordHash != u.PasswordHash || unchanged.APIKey != u.APIKey {
		t.Fatal("password reset not rolled back")
	}
	next := randHex(6)
	body, _ := json.Marshal(map[string]string{"old": pw, "new": next})
	reset := accessStatus(t, r, "POST", "/user/password", saved.Token, string(body), 200)
	var fresh struct{ Token string }
	if json.Unmarshal([]byte(reset), &fresh) != nil || fresh.Token == saved.Token {
		t.Fatal("session not rotated")
	}
	accessStatus(t, r, "GET", "/user/me", saved.Token, "", 401)
	accessStatus(t, r, "GET", "/open/status", u.APIKey, "", 401)
	accessStatus(t, r, "GET", "/user/me", fresh.Token, "", 200)
	accessStatus(t, r, "POST", "/admin/users/17/password", admin, "", 200)
	accessStatus(t, r, "GET", "/user/me", fresh.Token, "", 401)
}

func TestProfilePatchAndAccountingConflict(t *testing.T) {
	r, _, u, admin := accessRouter(t)
	revision := profileVersion(u)
	accessStatus(t, r, "POST", "/admin/orders/manual", admin, `{"user_id":17,"amount":1.23,"info":"credit"}`, 200)
	if err := db.Model(u).Update("traffic_used", 180).Error; err != nil {
		t.Fatal(err)
	}
	accessStatus(t, r, "PUT", "/admin/users/17", admin, `{"profile_version":"`+revision+`","balance":0,"traffic_used":0,"note":"changed"}`, 200)
	var fresh User
	if db.First(&fresh, u.ID).Error != nil || fresh.Balance != 1.23 || fresh.TrafficUsed != 180 || fresh.Note != "changed" || !fresh.Enabled {
		t.Fatal("stale form changed unrelated data")
	}
	accessStatus(t, r, "PUT", "/admin/users/17", admin, `{"profile_version":"`+revision+`","enabled":false}`, 409)
	accessStatus(t, r, "POST", "/admin/users/17/adjust", admin, `{"balance":2,"expected_balance":0}`, 409)
	accessStatus(t, r, "POST", "/admin/users/17/adjust", admin, `{"traffic_used":7,"expected_traffic_used":179}`, 409)
	accessStatus(t, r, "POST", "/admin/users/17/adjust", admin, `{"balance":1.13,"expected_balance":1.23}`, 200)
	accessStatus(t, r, "POST", "/admin/users/17/adjust", admin, `{"traffic_used":99,"expected_traffic_used":180}`, 200)
	var rows []Order
	if db.Find(&rows).Error != nil || len(rows) != 2 || rows[1].Amount != -0.10 || db.First(&fresh, u.ID).Error != nil || fresh.Balance != 1.13 || fresh.TrafficUsed != 99 {
		t.Fatal("incorrect adjustment records")
	}
}

func TestUserRemovalCleansRegistrationAndRetainsAccounting(t *testing.T) {
	for _, clean := range []bool{true, false} {
		t.Run(fmt.Sprint(clean), func(t *testing.T) {
			r, _, u, admin := accessRouter(t)
			yesterday := time.Now().Add(-24 * time.Hour)
			if err := db.Model(u).Update("expire_at", yesterday).Error; err != nil {
				t.Fatal(err)
			}
			pinFixture(t,
				&User{ID: 42, Username: "paid", Enabled: true, ExpireAt: &yesterday, Balance: 1},
				&DeviceGroup{ID: 31, OwnerID: u.ID, Token: "personal", Type: GroupOut},
				&Node{ID: 39, UID: "personal", GroupID: 31},
				&NodeRegistration{GroupID: 31, UID: "personal"},
				&Session{UserID: u.ID, Token: randHex(24), ExpireAt: time.Now().Add(time.Hour)},
				&Order{No: "settled", UserID: u.ID, Type: "充值", Status: "已完成", Amount: 1},
				&TrafficDaily{Date: "2020-01-01", UserID: u.ID, Bytes: 123},
				&RuleGroup{ID: 41, Name: "group", UserID: u.ID},
			)
			if clean {
				accessStatus(t, r, "POST", "/admin/clean", admin, `{"kind":"users"}`, 200)
			} else {
				pinFixture(t, &Rule{ID: 3, InGroupID: 1, OutGroupID: 31, UserID: u.ID, Name: "old-rule", ListenPort: 2323})
				accessStatus(t, r, "DELETE", "/admin/users/17", admin, "", 200)
				if db.Where("rule_id=3 AND group_id=1").First(&TrafficArchive{}).Error != nil {
					t.Fatal("traffic archive missing")
				}
			}
			for _, model := range []any{&User{ID: u.ID}, &DeviceGroup{ID: 31}, &Node{ID: 39}, &NodeRegistration{GroupID: 31}, &Session{UserID: u.ID}, &RuleGroup{ID: 41}, &Rule{UserID: u.ID}} {
				var n int64
				if err := db.Model(model).Where(model).Count(&n).Error; err != nil || n != 0 {
					t.Fatalf("remaining %T, err=%v", model, err)
				}
			}
			for _, model := range []any{&User{ID: 42}, &Order{No: "settled"}, &TrafficDaily{UserID: u.ID}} {
				if db.Where(model).First(model).Error != nil {
					t.Fatalf("missing %T", model)
				}
			}
		})
	}
}

func TestGroupReferencesAndOwnerIsolation(t *testing.T) {
	r, _, u, admin := accessRouter(t)
	pinFixture(t,
		&DeviceGroup{ID: 2, Name: "first", Type: GroupOut, Token: "first", TunnelProto: "tls_simple", TrafficUsed: 42},
		&DeviceGroup{ID: 3, Name: "last", Type: GroupOut, Token: "last"},
		&DeviceGroup{ID: 4, Name: "chain", Type: GroupChain, Token: "chain", Hops: "2,3"},
		&DeviceGroup{ID: 5, Name: "private", Type: GroupOut, OwnerID: 999, Token: "private"},
		&Rule{ID: 1, Name: "through", InGroupID: 1, OutGroupID: 4, UserID: u.ID, ListenPort: 2390, Targets: "example.test:80", TrafficUsed: 55},
	)
	accessStatus(t, r, "POST", "/admin/groups", admin, `{"name":"bad","type":"chain","hops":[2,5]}`, 400)
	accessStatus(t, r, "PUT", "/admin/groups/2", admin, `{"name":"bad","tunnel_proto":"tls_simple","failover_group_id":5}`, 400)
	report := accessStatus(t, r, "DELETE", "/admin/groups/2", admin, "", 409)
	if !strings.Contains(report, "chain") || !strings.Contains(report, "through") || loadGroup(2) == nil {
		t.Fatal("missing dependency report")
	}
	accessStatus(t, r, "PUT", "/admin/groups/2", admin, `{"name":"next","tunnel_proto":"tls_simple","traffic_used":0,"token":"bad"}`, 200)
	if g := loadGroup(2); g.Token != "first" || g.TrafficUsed != 42 {
		t.Fatal("credentials or counters overwritten")
	}
	accessStatus(t, r, "PUT", "/rules/1", admin, `{"name":"forbidden","in_group_id":1,"out_group_id":5,"targets":"example.test:80"}`, 400)
	accessStatus(t, r, "PUT", "/rules/1", admin, `{"name":"valid","in_group_id":1,"out_group_id":4,"targets":"example.test:80"}`, 200)
	var rule Rule
	if db.First(&rule, 1).Error != nil || rule.UserID != u.ID || rule.TrafficUsed != 55 {
		t.Fatal("owner or counters overwritten")
	}
	if err := db.Model(&DeviceGroup{}).Where("id=4").Update("hops", "2,5").Error; err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"fixture", "first", "private"} {
		if len(syncNodeForTest(t, key, syncReq{UID: key, PortReport: true}, 200).Rules) != 0 {
			t.Fatal("invalid chain reached node")
		}
	}
}

func TestConcurrentRuleQuotaAndPort(t *testing.T) {
	for _, samePort := range []bool{true, false} {
		t.Run(strconv.FormatBool(samePort), func(t *testing.T) {
			r, _, u, admin := accessRouter(t)
			token := randHex(24)
			pinFixture(t, &Session{UserID: u.ID, Token: token, ExpireAt: time.Now().Add(time.Hour)})
			if err := db.Model(u).Update("max_rules", 1).Error; err != nil {
				t.Fatal(err)
			}
			results := make(chan int, 12)
			for i := range 12 {
				k, port := token, 2350+i
				if samePort {
					port = 2387
					if i%2 == 1 {
						k = admin
					}
				}
				go func() {
					results <- accessRequest(r, "POST", "/rules", k, fmt.Sprintf(`{"name":"test","in_group_id":1,"listen_port":%d,"targets":"example.test:443"}`, port)).Code
				}()
			}
			ok := 0
			for range 12 {
				if <-results == 200 {
					ok++
				}
			}
			var count int64
			if db.Model(&Rule{}).Count(&count).Error != nil || ok != 1 || count != 1 {
				t.Fatalf("created %d, db %d", ok, count)
			}
		})
	}
}

func TestRuleTargetAndImportLimits(t *testing.T) {
	u := sampleDB(t)
	saveKV("site", siteSettings{PublicOnly: true})
	for _, target := range []string{"localhost", "127.0.0.1", "10.0.0.1", "169.254.169.254", "[::1]", "[::ffff:127.0.0.1]"} {
		if request(t, u, handleCreateRule, "POST", `{"name":"local","in_group_id":1,"targets":"`+target+`:80"}`).Code != 400 {
			t.Fatal("local target accepted")
		}
	}
	w := request(t, u, handleCreateRule, "POST", `{"name":"domain","in_group_id":1,"targets":"example.test:80"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"public_only":true`) {
		t.Fatal("policy missing")
	}
	if request(t, u, handleBatchRules, "POST", `{"lines":"`+strings.Repeat(`item#2000#example.test#80\n`, 1001)+`"}`).Code != 400 {
		t.Fatal("too many lines")
	}
	if request(t, u, handleBatchRules, "POST", `{"lines":"`+strings.Repeat("x", 4<<20)+`"}`).Code != 400 {
		t.Fatal("oversized import")
	}
	tls := &ruleTLS{Mode: tlsStandalone, EmptySNI: true, Cert: strings.Repeat("x", 66<<10), Key: "invalid"}
	if checkRuleTLS(tls, &DeviceGroup{}, u) == nil {
		t.Fatal("oversized certificate")
	}
}

func TestProbeScopeRevocationAndPreflight(t *testing.T) {
	r, admin, u, token := accessRouter(t)
	key, other := randHex(20), randHex(20)
	if err := db.Model(u).Update("api_key", key).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(admin).Update("api_key", other).Error; err != nil {
		t.Fatal(err)
	}
	pinFixture(t,
		&Node{ID: 1, GroupID: 1, UID: "in"},
		&DeviceGroup{ID: 2, Name: "hidden", Type: GroupOut, Token: "hidden", HideInStatus: 2},
		&Node{ID: 2, GroupID: 2, UID: "hidden"},
	)
	accessStatus(t, r, "GET", "/open/nodes/2", other, "", 404)
	accessStatus(t, r, "PUT", "/open/nodes/2/weight", other, `{"weight":5}`, 404)
	accessStatus(t, r, "PUT", "/open/nodes/1/note", key, `{"note":"bad"}`, 403)
	accessStatus(t, r, "PUT", "/open/nodes/1/weight", other, `{"weight":5}`, 404)
	accessStatus(t, r, "PUT", "/admin/users/17", token, `{"enabled":false}`, 200)
	accessStatus(t, r, "PUT", "/admin/users/17", token, `{"enabled":true}`, 200)
	accessStatus(t, r, "GET", "/open/status", key, "", 401)
	old := loginLimiter
	loginLimiter = &rateLimiter{limit: 1, window: time.Minute, m: map[string]*rateSlot{}}
	t.Cleanup(func() { loginLimiter = old })
	accessStatus(t, r, "GET", "/open/status", key, "", 401)
	queries := 0
	if err := db.Callback().Query().Before("gorm:query").Register("test:no-query", func(*gorm.DB) { queries++ }); err != nil {
		t.Fatal(err)
	}
	accessStatus(t, r, "GET", "/open/status", key, "", 429)
	if queries != 0 {
		t.Fatal("limited source reached database")
	}
}

// 通过内存双工连接运行真正的 WebSocket 握手和消息收发，不需要监听本机端口。
type pipeWriter struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (w *pipeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}
func pipeWS(t *testing.T, router http.Handler, path string, headers http.Header) *websocket.Conn {
	t.Helper()
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		req, err := http.ReadRequest(bufio.NewReader(server))
		if err != nil {
			return
		}
		router.ServeHTTP(&pipeWriter{httptest.NewRecorder(), server}, req)
	}()
	dialer := websocket.Dialer{NetDial: func(string, string) (net.Conn, error) { return client, nil }, HandshakeTimeout: 2 * time.Second}
	ws, _, err := dialer.Dial("ws://panel.test/api/v1"+path, headers)
	if err != nil {
		client.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ws.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("websocket handler did not exit")
		}
	})
	return ws
}

func TestOnlineTerminalRevocation(t *testing.T) {
	for _, mode := range []string{"logout", "expired", "reset", "disabled", "demoted", "local", "disconnect"} {
		t.Run(mode, func(t *testing.T) {
			r, _, u, admin := accessRouter(t)
			token := randHex(24)
			expire := time.Now().Add(time.Hour)
			if mode == "expired" {
				expire = time.Now().Add(700 * time.Millisecond)
			}
			if err := db.Model(u).Update("admin", true).Error; err != nil {
				t.Fatal(err)
			}
			pinFixture(t, &Session{UserID: u.ID, Token: token, ExpireAt: expire}, &Node{ID: 99, GroupID: 1, UID: "term"})
			setLive(99, nodeLive{Terminal: true})
			t.Cleanup(func() { disconnectNode(99) })
			node := pipeWS(t, r, "/node/ws", http.Header{"Authorization": {"Bearer fixture"}, "X-Node-Uid": {"term"}})
			defer node.Close()
			browser := pipeWS(t, r, "/admin/terminal/99", nil)
			if err := browser.WriteJSON(ctlMsg{T: "auth", Token: token, Cols: 80, Rows: 24}); err != nil {
				t.Fatal(err)
			}
			var open ctlMsg
			node.SetReadDeadline(time.Now().Add(3 * time.Second))
			if err := node.ReadJSON(&open); err != nil || open.T != "open" || open.SID == "" {
				t.Fatalf("open: %s %v", open.T, err)
			}
			switch mode {
			case "logout":
				accessStatus(t, r, "POST", "/auth/logout", token, "", 200)
			case "reset":
				accessStatus(t, r, "POST", "/admin/users/17/password", admin, "", 200)
			case "disabled":
				accessStatus(t, r, "PUT", "/admin/users/17", admin, `{"enabled":false}`, 200)
			case "demoted":
				accessStatus(t, r, "PUT", "/admin/users/17", admin, `{"admin":false}`, 200)
			case "local":
				setLive(99, nodeLive{Terminal: false})
			case "disconnect":
				browser.Close()
			}
			for {
				var msg ctlMsg
				if err := node.ReadJSON(&msg); err != nil {
					t.Fatal("terminal close missing", err)
				}
				if msg.T == "sync" {
					continue
				}
				if msg.T != "close" || msg.SID != open.SID {
					t.Fatal("wrong terminal closed")
				}
				break
			}
			browser.SetReadDeadline(time.Now().Add(time.Second))
			if _, _, err := browser.ReadMessage(); err == nil {
				t.Fatal("browser still reading")
			}
		})
	}
}

func TestInvitationAtomicIssuanceAndRegistration(t *testing.T) {
	r, _, member, adminToken := accessRouter(t)
	old := allowRegister
	allowRegister = true
	t.Cleanup(func() { allowRegister = old })
	saveKV("site", map[string]any{"allow_register": true, "register_policy": 2})
	saveKV("invite", map[string]any{"enabled": true})
	memberToken := randHex(24)
	pinFixture(t, &Session{Token: memberToken, UserID: member.ID, ExpireAt: time.Now().Add(time.Hour)})
	accessStatus(t, r, "GET", "/admin/users/not-a-number/invite", adminToken, "", 404)
	if err := db.Exec("CREATE TRIGGER reject_invite BEFORE UPDATE OF invite_code ON users BEGIN SELECT RAISE(ABORT,'private database error'); END").Error; err != nil {
		t.Fatal(err)
	}
	if body := accessStatus(t, r, "GET", "/user/invite", memberToken, "", 500); strings.Contains(body, "private database error") || strings.Contains(body, "code") {
		t.Fatal("failed invitation published")
	}
	if err := db.Exec("DROP TRIGGER reject_invite").Error; err != nil {
		t.Fatal(err)
	}
	responses := make(chan *httptest.ResponseRecorder, 8)
	for i := range 8 {
		go func() {
			if i%2 == 0 {
				responses <- accessRequest(r, "GET", "/admin/users/17/invite", adminToken, "")
			} else {
				responses <- accessRequest(r, "GET", "/user/invite", memberToken, "")
			}
		}()
	}
	var code string
	for range 8 {
		w := <-responses
		var body struct{ Code string }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Code == "" || code != "" && body.Code != code {
			t.Error("invitation mismatch", w.Code)
		}
		code = body.Code
	}
	register := func(name string, status int) {
		raw, _ := json.Marshal(map[string]string{"username": name, "password": randHex(8), "invite": code})
		accessStatus(t, r, "POST", "/auth/register", "", string(raw), status)
	}
	register("first_user", 200)
	var created User
	if err := db.First(&created, "username=?", "first_user").Error; err != nil || created.InviterID != member.ID {
		t.Fatal("inviter not recorded", err)
	}
	if err := db.Model(member).Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	register("second_user", 403)
	if err := db.Model(&KV{Key: "site"}).Update("value", "incomplete").Error; err != nil {
		t.Fatal(err)
	}
	register("third_user", 500)
}

func TestCopyPreservesDeletedIdentities(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "from.db"), filepath.Join(dir, "to.db")
	db = maintenanceDB(t, src)
	to := maintenanceDB(t, dst)
	pinFixture(t, &User{ID: 2, Username: "kept"}, &User{ID: 70, Username: "removed"}, &Rule{ID: 44}, &Node{ID: 51, GroupID: 8, UID: "old"}, &DeviceGroup{ID: 8, Token: "old"},
		&Order{UserID: 70, No: "history"}, &TrafficArchive{UserID: 70, GroupID: 8, RuleID: 45})
	for _, row := range []any{&User{ID: 70}, &Rule{ID: 44}, &Node{ID: 51}, &DeviceGroup{ID: 8}} {
		if err := db.Delete(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := cliCopyDatabase(src, dst); err != nil {
		t.Fatal(err)
	}
	u := User{Username: "new"}
	r := Rule{}
	n := Node{UID: "new"}
	g := DeviceGroup{Token: "new"}
	for _, row := range []any{&u, &r, &n, &g} {
		if err := to.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if u.ID <= 70 || r.ID <= 45 || n.ID <= 51 || g.ID <= 8 {
		t.Fatal("historical ID reused", u.ID, r.ID, n.ID, g.ID)
	}
	var old Order
	if err := to.First(&old, "no=?", "history").Error; err != nil || old.UserID != 70 {
		t.Fatal("lost original order", err)
	}
}

type revokeDuringRead struct {
	*strings.Reader
	revoke func()
}

func (r *revokeDuringRead) Read(b []byte) (int, error) {
	if r.revoke != nil {
		r.revoke()
		r.revoke = nil
	}
	return r.Reader.Read(b)
}

func TestSessionRevokedBeforeWrite(t *testing.T) {
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/rules", `{"name":"test","in_group_id":1,"listen_port":2023,"targets":"example.test:443"}`},
		{"PUT", "/admin/groups/1/config", `{"disable_udp":true}`},
		{"PUT", "/admin/users/17", `{"note":"stale"}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			router, _, _, token := accessRouter(t)
			w := httptest.NewRecorder()
			reader := &revokeDuringRead{strings.NewReader(tc.body), func() {
				if err := db.Where("token=?", token).Delete(&Session{}).Error; err != nil {
					t.Fatal(err)
				}
			}}
			req := httptest.NewRequest(tc.method, "/api/v1"+tc.path, reader)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			router.ServeHTTP(w, req)
			if reader.revoke != nil || w.Code != 401 {
				t.Fatal("stale credential accepted", w.Code)
			}
			var n int64
			var target User
			if db.Model(&Rule{}).Count(&n).Error != nil || n != 0 || db.First(&target, 17).Error != nil || target.Note != "" || loadGroup(1).BlockUDP {
				t.Fatal("stale request modified state")
			}
		})
	}
}
