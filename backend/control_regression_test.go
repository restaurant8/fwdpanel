package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"
)

func TestProfileOnlyOnEmptyDatabase(t *testing.T) {
	old := initialProfile
	t.Cleanup(func() { initialProfile = old })
	t.Setenv("PANEL_ADMIN_PASSWORD", "test-profile-only")
	for _, profile := range []string{"multi", "personal"} {
		dir := t.TempDir()
		db = maintenanceDB(t, filepath.Join(dir, "panel.db"))
		initialProfile = profile
		if err := ensureAdmin(dir, "admin", false); err != nil {
			t.Fatal(err)
		}
		if profile == "multi" {
			initialProfile = "personal"
		} else {
			initialProfile = "multi"
		}
		if err := ensureAdmin(dir, "admin", false); err != nil {
			t.Fatal(err)
		}
		var site siteSettings
		if !getKV("site", &site) || site.AllowRegister == nil || *site.AllowRegister != (profile == "multi") || site.PublicOnly != (profile == "multi") {
			t.Fatal("profile overwritten", profile)
		}
	}
}

func TestPanelRebaseAndNodeCleanup(t *testing.T) {
	sampleDB(t)
	saved := webDomainList{Base: panelDomains{"old.example", "node.example"}, Extra: panelDomains{"other.example"}, Revision: 3}
	saveKV(panelDomainsKey, saved)
	web := newPanelWeb(panelDomains{"new.example", "node.example", "old.example"}, false, false)
	if !slices.Contains(web.domains(), "other.example") || web.active.Load().Revision != 3 {
		t.Fatal("extra entry lost")
	}
	policy := addressPolicy.Load()
	t.Cleanup(func() { addressPolicy.Store(policy) })
	addressPolicy.Store(&nodeAddressPolicy{Backups: []string{"https://other.example"}})
	var g DeviceGroup
	if err := db.First(&g, 1).Error; err != nil {
		t.Fatal(err)
	}
	n := Node{GroupID: g.ID, UID: "cleaned", TLSSPKI: strings.Repeat("a", 64), LastSeen: time.Now().Add(-time.Hour)}
	if err := db.Create(&n).Error; err != nil {
		t.Fatal(err)
	}
	pruneOfflineNodes(600)
	var count int64
	if err := db.Model(&Node{}).Count(&count).Error; err != nil || count != 0 || checkRegistration(db, &g, n.UID) != nil {
		t.Fatal("lost registration", err, count)
	}
	r := gin.New()
	r.GET("/ws", handleNodeWS)
	srv := httptest.NewServer(r)
	defer srv.Close()
	probe := func(uid string) bool {
		hdr := http.Header{"Host": {"other.example"}, "Authorization": {"Bearer " + g.Token}}
		hdr.Set("X-Node-Check-UID", uid)
		hdr.Set("X-Node-Check-Mode", "standby")
		dial := websocket.Dialer{HandshakeTimeout: time.Second}
		ws, resp, err := dial.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", hdr)
		if resp != nil {
			defer resp.Body.Close()
		}
		if err != nil {
			return false
		}
		defer ws.Close()
		ws.SetReadDeadline(time.Now().Add(time.Second))
		var msg ctlMsg
		return ws.ReadJSON(&msg) == nil && msg.T == "origin_ready"
	}
	if probe("unknown") || !probe(n.UID) {
		t.Fatal("unexpected backup probe scope")
	}
	var next Node
	if err := db.Transaction(func(tx *gorm.DB) error { return registerNode(tx, &g, n.UID, &next) }); err != nil || next.ID == n.ID {
		t.Fatal("re-enroll", err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error { return removeRegistration(tx, &next) }); err != nil {
		t.Fatal(err)
	}
	if probe(n.UID) || !errors.Is(registerNode(db, &g, n.UID, &Node{}), errNodeRevoked) {
		t.Fatal("revoked enrollment restored")
	}
	old := g
	if err := resetGroupCredentials(&g); err != nil {
		t.Fatal(err)
	}
	if probe(n.UID) || !errors.Is(registerNode(db, &old, n.UID, &Node{}), errNodeRevoked) {
		t.Fatal("rotated token accepted")
	}
	if err := registerNode(db, &g, n.UID, &Node{}); err != nil {
		t.Fatal(err)
	}
}

func TestPanelSourceTrust(t *testing.T) {
	for _, trusted := range []bool{true, false} {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, r.RemoteAddr) }), ReadHeaderTimeout: time.Second}
		cidr := "192.0.2.0/24"
		if trusted {
			cidr = "127.0.0.1/32"
		}
		wrapped, err := useProxyListener(srv, ln, cidr)
		if err != nil {
			ln.Close()
			t.Fatal(err)
		}
		go srv.Serve(wrapped)
		defer srv.Shutdown(context.Background())
		dial := func(header bool) string {
			c, err := net.DialTimeout("tcp4", ln.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(2 * time.Second))
			if header {
				io.WriteString(c, "\r\n\r\n\x00\r\nQUIT\n\x21\x11\x00\x0c\xc0\x00\x02\x04\x7f\x00\x00\x01\x04\xd2\x01\xbb")
			}
			io.WriteString(c, "GET / HTTP/1.1\r\nHost: admin.example\r\nX-Forwarded-For: 192.0.2.55\r\nConnection: close\r\n\r\n")
			res, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil || res.StatusCode != 200 {
				return ""
			}
			defer res.Body.Close()
			raw, _ := io.ReadAll(res.Body)
			return string(raw)
		}
		if trusted && (dial(true) != "192.0.2.4:1234" || dial(false) != "") {
			t.Fatal("trusted proxy header policy")
		}
		if !trusted && (dial(true) != "" || !strings.HasPrefix(dial(false), "127.0.0.1:")) {
			t.Fatal("untrusted proxy")
		}
	}
	if _, err := useProxyListener(&http.Server{}, nil, "0.0.0.0/0"); err == nil {
		t.Fatal("trust all")
	}
}

func TestWebhookRotationAndRedaction(t *testing.T) {
	sampleDB(t)
	original := tgAPIBase
	defer func() { tgAPIBase = original }()
	secrets := make(chan string, 2)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/setWebhook") {
			var body map[string]any
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				t.Error("body")
			}
			key, _ := body["secret_token"].(string)
			secrets <- key
		}
		io.WriteString(w, `{"ok":true,"result":{"username":"example"}}`)
	}))
	defer s.Close()
	tgAPIBase = s.URL
	cfg := pushConfig{TGEnabled: true, Webhook: "https://admin.example/hook", BotToken: "fixture"}
	saveKV("push", cfg)
	migrateWebhook()
	first := <-secrets
	if !validHook(cfg.BotToken, first) {
		t.Fatal("migration")
	}
	var row KV
	if db.First(&row, &KV{Key: "push"}).Error != nil {
		t.Fatal("push")
	}
	if _, err := configurePush(cfg, settingTag(row.Value), nil); err != nil {
		t.Fatal(err)
	}
	next := <-secrets
	if first == next || validHook(cfg.BotToken, first) || !validHook(cfg.BotToken, next) || validHook("other", next) || strings.Contains(row.Value, first) {
		t.Fatal("rotation")
	}
	s.Close()
	if err := tgCall(cfg.BotToken, "getMe", nil, nil); err == nil || strings.Contains(err.Error(), cfg.BotToken) || strings.Contains(err.Error(), tgAPIBase) {
		t.Fatal("transport error leaked")
	}
}

func TestSlowProbeContinuous(t *testing.T) {
	p := defaultOperationPolicy()
	p.HoldSec = 30
	s := OperationState{Stage: "normal", Pct: 100}
	latency := 500.0
	for i := int64(0); i <= 40; i += 5 {
		now := 1000 + i
		s.advance(p, operationReading{State: "healthy", LatencyMS: &latency, report: time.Unix(now, 0).UnixNano(), UpdatedAt: now, probe: 1000 + i/20*20}, now)
		if i < 40 && s.Stage == "reduced" {
			t.Fatal("duplicate sample advanced timer")
		}
	}
	if s.Stage != "reduced" {
		t.Fatal(s)
	}
}

func TestManualOrderRepeatAndRevokedAdmin(t *testing.T) {
	r, _, u, key := accessRouter(t)
	req := func(orderID string) int {
		w := httptest.NewRecorder()
		x := httptest.NewRequest("POST", "/api/v1/admin/orders/manual", strings.NewReader(fmt.Sprintf(`{"user_id":%d,"amount":1.23}`, u.ID)))
		x.Header.Set("Authorization", "Bearer "+key)
		x.Header.Set("Content-Type", "application/json")
		x.Header.Set("Idempotency-Key", orderID)
		r.ServeHTTP(w, x)
		return w.Code
	}
	id := randHex(16)
	if req(id) != 200 || req(id) != 409 || db.First(u).Error != nil || u.Balance != 1.23 {
		t.Fatal("repeat payment")
	}
	if db.Where("token=?", key).Delete(&Session{}).Error != nil || req(randHex(16)) != 401 {
		t.Fatal("revoked admin")
	}
	if validMoney(1.000001) || validMoney(1.235) || !validMoney(0.29) {
		t.Fatal("currency precision")
	}
}

func TestHistorySkipsBrokenPointAndMergesCoarse(t *testing.T) {
	sampleDB(t)
	for _, item := range []struct {
		at   int64
		span int
		n    float64
	}{{3615, 5, 10}, {3605, 5, 0}, {3610, 5, 30}, {3600, 60, 20}} {
		v := monitorValue{state: "healthy"}
		v.put(0, item.n)
		point, err := v.point(1, item.at, item.span)
		if err != nil {
			t.Fatal(err)
		}
		if item.n == 0 {
			point.Data = "{"
		}
		if err := db.Create(&point).Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := rollHistory(db, 5, 60, 7200); err != nil {
			t.Fatal(err)
		}
	}
	var rows []HistoryPoint
	var v monitorValue
	if err := db.Find(&rows).Error; err != nil || len(rows) != 1 || v.merge(rows[0]) != nil || v.Count[0] != 3 || *v.mean(0) != 20 {
		t.Fatal("history lost", err)
	}
}

func TestFullPanelDomainsRemainAfterMenuChange(t *testing.T) {
	sampleDB(t)
	old := webDomainList{Base: panelDomains{"admin.example", "node.example"}}
	for i := 0; i < maxPanelDomains-len(old.Base); i++ {
		old.Extra = append(old.Extra, fmt.Sprintf("extra%d.example", i))
	}
	saveKV(panelDomainsKey, old)
	web := newPanelWeb(panelDomains{"new.example", "node.example", "admin.example"}, false, false)
	if len(web.domains()) != maxPanelDomains+1 || !slices.Contains(web.domains(), old.Extra[0]) {
		t.Fatal("existing domains dropped")
	}
}

func TestUninstallResultCannotRemoveNewRegistration(t *testing.T) {
	sampleDB(t)
	g := DeviceGroup{}
	if err := db.First(&g, 1).Error; err != nil {
		t.Fatal(err)
	}
	var n Node
	if err := registerNode(db, &g, "device", &n); err != nil {
		t.Fatal(err)
	}
	token := randHex(32)
	job := NodeUninstall{NodeID: n.ID, State: "pending", TokenHash: uninstallTokenHash(token), ExpiresAt: time.Now().Add(time.Minute)}
	if err := db.Create(&job).Error; err != nil {
		t.Fatal(err)
	}
	if err := resetGroupCredentials(&g); err != nil {
		t.Fatal(err)
	}
	var next Node
	if err := registerNode(db, &g, n.UID, &next); err != nil || next.ID != n.ID {
		t.Fatal("re-enroll failed", err)
	}
	w := request(t, nil, func(c *gin.Context) {
		c.Request.Header.Set("Authorization", "Bearer "+token)
		handleNodeUninstallResult(c)
	}, "POST", `{"ok":true}`)
	if w.Code != 200 || db.First(&next).Error != nil || checkRegistration(db, &g, n.UID) != nil {
		t.Fatal("obsolete receipt removed a new registration")
	}
}
