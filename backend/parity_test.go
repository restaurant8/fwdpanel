package main

import (
	"encoding/json"
	"flag"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func sampleDB(t *testing.T) *User {
	t.Helper()
	var err error
	db, err = openDB(filepath.Join(t.TempDir(), "example.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err = db.AutoMigrate(allModels...); err != nil {
		t.Fatal(err)
	}
	s, _ := db.DB()
	t.Cleanup(func() { s.Close() })
	u := User{ID: 17, Username: "test", Enabled: true}
	g := DeviceGroup{ID: 1, Name: "In", Type: GroupIn, Token: "fixture", DirectPolicy: 1, Ratio: 1.5}
	for _, obj := range []any{&u, &g} {
		if e := db.Create(obj).Error; e != nil {
			t.Fatal(e)
		}
	}
	return &u
}
func request(t *testing.T, u *User, h gin.HandlerFunc, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, "/test", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = gin.Params{gin.Param{Key: "id", Value: "1"}}
	c.Set("user", u)
	h(c)
	return w
}
func TestRuleRoundTrip(t *testing.T) {
	u := sampleDB(t)
	if err := db.Model(&DeviceGroup{}).Where("id=1").Update("config", `{"tls_inbound_policy":1}`).Error; err != nil {
		t.Fatal(err)
	}
	w := request(t, u, handleBatchRules, "POST", `{"in_group_id":1,"rules":[{"name":"round-trip","listen_port":23456,"dest":["example.test:443"],"group_name":"demo","group_id":99,"paused":true,"proxy_protocol":2,"tls":{"mode":1,"sni":"example.test","origin_tls":true,"shape":[1,3]}},{"name":"secret","requires_tls_key":true}]}`)
	var r Rule
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"created":1`) || !strings.Contains(w.Body.String(), "requires_tls_key") || db.First(&r).Error != nil {
		t.Fatal(w.Body.String())
	}
	if r.TLS == nil || !r.TLS.OriginTLS || len(r.TLS.Shape) != 2 || !r.Paused || r.GroupID == 0 || r.GroupID == 99 || r.SendPP != 3 || r.ListenPort != 23456 {
		t.Fatalf("lost fields: %+v", r)
	}
	var g RuleGroup
	if db.First(&g, r.GroupID).Error != nil || g.Name != "demo" || g.UserID != u.ID {
		t.Fatal(g)
	}
	var tls ruleTLS
	if err := json.Unmarshal([]byte(`{"mode":1,"cert":["C","D"],"key":["a","b"]}`), &tls); err != nil || strings.TrimSpace(tls.Cert) != "C\nD" || strings.TrimSpace(tls.Key) != "a\nb" {
		t.Fatal(err, tls)
	}
}
func TestReverseGroupExclusions(t *testing.T) {
	ids := []uint{0, 7}
	if prefersV6(ids, 7) || !prefersV6(ids, 8) || wantsReverse(ids, 7) || !wantsReverse(ids, 8) {
		t.Fatal(ids)
	}
}

func TestResetWeight(t *testing.T) {
	u := sampleDB(t)
	expired := time.Now().Add(-time.Hour)
	u.ExpireAt = &expired
	if err := db.Save(u).Error; err != nil {
		t.Fatal(err)
	}
	s := Session{Token: "test-session", UserID: u.ID, ExpireAt: time.Now().Add(time.Hour)}
	if err := db.Create(&s).Error; err != nil {
		t.Fatal(err)
	}
	n := Node{GroupID: 1, Weight: 3, PanelWeight: 6}
	if err := db.Create(&n).Error; err != nil {
		t.Fatal(err)
	}
	for _, preview := range []bool{true, false} {
		count, err := cliClean(2, preview)
		if count != 1 || err != nil {
			t.Fatal(count, err)
		}
		if db.First(u).Error != nil || db.First(&s).Error != nil || db.First(&n).Error != nil || n.Weight != 3 || (preview && n.PanelWeight != 6) || (!preview && n.PanelWeight != 0) {
			t.Fatal("unexpected mutation", n)
		}
	}
}
func TestSyncOverrides(t *testing.T) {
	u := sampleDB(t)
	if err := db.Create(&Rule{ID: 1, InGroupID: 1, UserID: u.ID, Targets: "example.test:443", ListenPort: 22444, LB: "failover", TLSConfig: `{"mode":1,"sni":"example.test","origin_tls":true,"shape":[3]}`}).Error; err != nil {
		t.Fatal(err)
	}
	w := request(t, u, func(c *gin.Context) { c.Request.Header.Set("Authorization", "Bearer fixture"); handleNodeSync(c) }, "POST", `{"uid":"test","local_group":{"disable_udp":true,"max_fail":4,"fail_timout_sec":10,"blocked_host":["example.org"]}}`)
	var data struct {
		Rules []struct {
			MaxFail int     `json:"max_fail"`
			Timeout int     `json:"fail_timeout"`
			Proto   string  `json:"proto"`
			Origin  bool    `json:"origin_tls"`
			TLS     ruleTLS `json:"tls"`
		} `json:"rules"`
	}
	if json.Unmarshal(w.Body.Bytes(), &data) != nil || len(data.Rules) != 1 {
		t.Fatal(w.Body.String())
	}
	r := data.Rules[0]
	if r.MaxFail != 4 || r.Timeout != 10 || r.Proto != "tcp" || !r.Origin || len(r.TLS.Shape) != 1 {
		t.Fatal(w.Body.String())
	}
	if loadGroup(1).BlockUDP {
		t.Fatal("local override persisted to device group")
	}
}
func TestGroupOrderAndRetention(t *testing.T) {
	u := sampleDB(t)
	groups := []DeviceGroup{{ID: 1}, {ID: 2}, {ID: 3}}
	w := request(t, u, func(c *gin.Context) { c.Params = gin.Params{{Key: "key", Value: "device_order"}}; handleAdminPutKV(c) }, "PUT", "[3,2,1]")
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	orderGroups("device_order", groups, func(g DeviceGroup) uint { return g.ID })
	if groups[0].ID != 3 || groups[2].ID != 1 {
		t.Fatal(groups)
	}
	var cfg pushConfig
	if err := json.Unmarshal([]byte(`{"keep_on":true,"keep":3600,"overrides":{"1":{"keep_on":true,"keep":25},"2":{"keep_on":true,"keep":0}}}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.retentionFor(1, 86400) != 600 || cfg.retentionFor(2, 86400) != 0 || cfg.retentionFor(3, 86400) != 3600 {
		t.Fatal("retention priority")
	}
}
func TestCaptchaRequired(t *testing.T) {
	u := sampleDB(t)
	prev := allowRegister
	allowRegister = true
	t.Cleanup(func() { allowRegister = prev })
	saveKV("site", map[string]any{"register_captcha_policy": 1, "allow_register": true})
	w := request(t, u, handleCaptcha, "GET", "")
	var captcha struct{ ID, Image string }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &captcha) != nil || captcha.ID == "" || !strings.HasPrefix(captcha.Image, "data:image/png;base64,") {
		t.Fatal("missing captcha")
	}
	w = request(t, u, handleRegister, "POST", `{"username":"newuser","password":"samplepassword"}`)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "验证码") {
		t.Fatal(w.Body.String())
	}
}
func TestPanelConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.yml")
	os.WriteFile(path, []byte("database-path: sample.db\nlisten: remote\ndisable-queue: true\nuser-rate-limit:\n  rate: 60\n  limit: 55\n"), 0600)
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	db := fs.String("db", "", "")
	listen := fs.String("listen", "", "")
	q := fs.Bool("disable-queue", false, "")
	limit := fs.String("user-rate", "", "")
	fs.Parse([]string{"-listen", "local"})
	if err := loadPanelConfig(fs, path); err != nil || *db != "sample.db" || *listen != "local" || !*q || *limit != "55/60" {
		t.Fatal(err, *db, *listen, *q, *limit)
	}
}
func TestGroupSettings(t *testing.T) {
	u := sampleDB(t)
	body := `{"protocol":"tls","tls":{"sni":"example.test","alpn":["h2"]},"udp_over_tcp":true,"fail_timout_sec":45}`
	w := request(t, u, handleAdminGroupConfig, "PUT", body)
	if w.Code != 200 || loadGroup(1).cfg().FailTimeoutSec != 45 {
		t.Fatal(w.Body.String())
	}
	if tunnelProto(&DeviceGroup{TunnelProto: "http"}) != "http" {
		t.Fatal("http folded to ws")
	}
	g := DeviceGroup{ID: 5, Name: "out", Type: GroupOut, Token: "other", TunnelPort: 2222}
	db.Create(&g)
	db.Create(&Node{GroupID: 5, IP: "127.0.0.1", UDPPort: 3210, LastSeen: time.Now()})
	if o := mustOutInfo(t, &g, false); len(o.UDPAddrs) != 1 || o.UDPAddrs[0] != "127.0.0.1:3210" {
		t.Fatal(o)
	}
	g.Config = `{"udp_over_tcp":true}`
	if len(mustOutInfo(t, &g, false).UDPAddrs) != 0 {
		t.Fatal("UDP must be framed")
	}
}
func TestOldAndJSONLine(t *testing.T) {
	u := sampleDB(t)
	lines := "one##example.test#443\n" + `{"name":"two","listen_port":0,"dest":["example.test:443","example.test:80"],"proxy_protocol":2}`
	b, _ := json.Marshal(map[string]any{"in_group_id": 1, "lines": lines})
	w := request(t, u, handleBatchRules, "POST", string(b))
	var rs []Rule
	db.Order("id").Find(&rs)
	if len(rs) != 2 || rs[0].ListenPort < 2000 || rs[1].ListenPort < 2000 || rs[1].SendPP != 3 || rs[1].Targets != "example.test:443\nexample.test:80" {
		t.Fatal(w.Body.String())
	}
	t.Log("legacy and JSON lines assigned ports, mapped targets and proxy_protocol")
}
func TestTraffic(t *testing.T) {
	trafficWriter = newTrafficQueue(2)
	defer func() { close(trafficWriter.jobs); trafficWriter = nil }()
	u := sampleDB(t)
	out := DeviceGroup{ID: 2, Name: "Out", Type: GroupOut, Token: "fixture-out", Ratio: 0.5}
	if e := db.Create(&out).Error; e != nil {
		t.Fatal(e)
	}
	r := Rule{ID: 1, UserID: u.ID, InGroupID: 1, OutGroupID: 2}
	if e := db.Create(&r).Error; e != nil {
		t.Fatal(e)
	}
	for _, id := range []uint{1, 2} {
		if err := submitTraffic(loadGroup(id), map[uint]int64{1: 600}, nil); err != nil {
			t.Fatal(err)
		}
	}
	var daily TrafficDaily
	db.First(&daily)
	db.First(&r)
	db.First(u)
	t.Logf("600 B each; rule=%d daily=%d user=%d", r.TrafficUsed, daily.Bytes, u.TrafficUsed)
	if r.TrafficUsed != 600 || daily.Bytes != 600 || u.TrafficUsed != 1200 {
		t.Fatal("incorrect traffic")
	}
}
