package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func personalRequest(t *testing.T, u *User, method string, id uint, body string, status int) personalGroup {
	t.Helper()
	handler := map[string]gin.HandlerFunc{"POST": handleCreateMyEgress, "PUT": handleEditMyEgress, "DELETE": handleDeleteMyEgress}[method]
	w := request(t, u, func(c *gin.Context) {
		c.Params = gin.Params{{Key: "id", Value: strconv.Itoa(int(id))}}
		handler(c)
	}, method, body)
	if w.Code != status {
		t.Fatalf("%s %d got %d, want %d: %s", method, id, w.Code, status, w.Body.String())
	}
	var row personalGroup
	if status == 200 && method != "DELETE" {
		if err := json.Unmarshal(w.Body.Bytes(), &row); err != nil || row.ID == 0 {
			t.Fatalf("invalid personal group: %v", err)
		}
	}
	return row
}

func TestPersonalConfigAndPartialUpdate(t *testing.T) {
	u := sampleDB(t)
	personalRequest(t, u, "POST", 0, `{"name":"disabled"}`, 403)
	u.AllowDevice = true
	g := personalRequest(t, u, "POST", 0, `{"id":0,"name":"egress","tunnel_proto":"ws","offline_drain":90,"note":"keep"}`, 200)
	if g.Config != "{}" || g.OwnerID != u.ID || g.Type != GroupOut {
		t.Fatal("invalid empty defaults")
	}
	privileged := `{"connect_type":"static","connect_address":"admin.test","connect_port":443,"tunnel_port":2345,"future_admin_option":1}`
	if err := db.Model(&DeviceGroup{}).Where("id=?", g.ID).Update("config", privileged).Error; err != nil {
		t.Fatal(err)
	}
	cfg := `{"mux":false,"udp_over_tcp":true,"tls":{"sni":"proxy.test","alpn":["h2","http/1.1"]},"ws":{"host":"edge.test:443","path":"/path?x=1"}}`
	body, _ := json.Marshal(map[string]string{"config": cfg})
	got := personalRequest(t, u, "PUT", g.ID, string(body), 200)
	if got.Name != g.Name || got.OfflineDrain != 90 || got.Note != "keep" || got.TunnelProto != "ws" || got.Config != cfg {
		t.Fatalf("partial edit lost fields or leaked administrator options: %q", got.Config)
	}
	got = personalRequest(t, u, "PUT", g.ID, `{"name":"renamed"}`, 200)
	if got.Config != cfg || got.Note != "keep" || got.TunnelProto != "ws" {
		t.Fatal("ordinary edit cleared advanced options")
	}
	list := request(t, u, handleListMyEgress, "GET", "")
	if list.Code != 200 || strings.Contains(list.Body.String(), "admin.test") || !strings.Contains(list.Body.String(), "proxy.test") {
		t.Fatal("incorrect advanced config in list")
	}
	for _, bad := range []string{
		`{"owner_id":1}`, `{"id":999,"name":"wrong"}`, `{"offline_drain":19}`, `{"tunnel_proto":"bad"}`,
		`{"config":null}`, `{"config":"{} {}"}`, `{"config":[]}`, `{"config":{"mux":"false"}}`,
		`{"config":{"connect_address":"other.test"}}`, `{"config":{"tunnel_port":9999}}`, `{"config":{"reverse_group":[0]}}`,
		`{"config":{"ws":{"path":"//other.test/"}}}`, `{"config":{"ws":{"path":"not-relative"}}}`,
		`{"config":{"ws":{"host":"other.test:99999"}}}`, `{"config":{"ws":{"host":"user@test"}}}`,
		`{"config":{"tls":{"sni":"x.test/path"}}}`, `{"config":{"tls":{"alpn":[""]}}}`, `{"config":{"tls":{"unknown":1}}}`,
		`{"config":{"protocol":"http"}}`, `{"config":{"ws":{"path":"/x","port":1}}}`, `{"name":"bad"}{}`,
	} {
		personalRequest(t, u, "PUT", g.ID, bad, 400)
	}
	got = personalRequest(t, u, "PUT", g.ID, `{"config":{}}`, 200)
	stored := loadGroup(g.ID)
	if got.Config != "{}" || stored.cfg().ConnectAddress != "admin.test" || !strings.Contains(stored.Config, "future_admin_option") || stored.cfg().Mux != nil || stored.Name != "renamed" {
		t.Fatal("reset did not preserve administrator options", stored.Config)
	}
}

func TestPersonalFailoverOwnershipAndDeletion(t *testing.T) {
	u := sampleDB(t)
	u.AllowDevice = true
	makeGroup := func(name string) uint {
		return personalRequest(t, u, "POST", 0, `{"name":"`+name+`"}`, 200).ID
	}
	a, b, d := makeGroup("a"), makeGroup("b"), makeGroup("c")
	for _, group := range []DeviceGroup{
		{ID: 20, Type: GroupOut, Token: "other", OwnerID: 99},
		{ID: 21, Type: GroupOut, Token: "site"},
		{ID: 22, Type: GroupChain, Token: "chain", OwnerID: u.ID},
	} {
		if err := db.Create(&group).Error; err != nil {
			t.Fatal(err)
		}
	}
	link := func(id, backup uint, status int) {
		t.Helper()
		personalRequest(t, u, "PUT", id, fmt.Sprintf(`{"failover_group_id":%d}`, backup), status)
	}
	link(a, b, 200)
	link(b, d, 200)
	link(d, a, 400)
	for _, bad := range []uint{a, 1, 20, 21, 22, 9999} {
		link(a, bad, 400)
	}
	for _, id := range []uint{1, 20, 21, 22, 9999} {
		personalRequest(t, u, "PUT", id, `{"config":{"mux":false}}`, 404)
		personalRequest(t, u, "DELETE", id, "", 404)
	}
	row := personalRequest(t, u, "PUT", a, `{"name":"edited"}`, 200)
	if row.FailoverGroupID != b || loadGroup(d).FailoverGroupID != 0 {
		t.Fatal("invalid references persisted")
	}
	link(b, 0, 200)
	r := Rule{UserID: u.ID, InGroupID: 1, OutGroupID: b, ListenPort: 2345, Targets: "example.test:80"}
	if err := db.Create(&r).Error; err != nil {
		t.Fatal(err)
	}
	personalRequest(t, u, "DELETE", b, "", 400)
	if loadGroup(a).FailoverGroupID != b {
		t.Fatal("partial update on failed delete")
	}
	if err := db.Delete(&r).Error; err != nil {
		t.Fatal(err)
	}
	personalRequest(t, u, "DELETE", b, "", 200)
	if loadGroup(a).FailoverGroupID != 0 || loadGroup(b) != nil {
		t.Fatal("dangling backup")
	}
}

func TestPersonalFailoverSync(t *testing.T) {
	u := sampleDB(t)
	u.AllowDevice = true
	backup := personalRequest(t, u, "POST", 0, `{"name":"backup","config":{"mux":false,"udp_over_tcp":true,"tls":{"sni":"edge.test","alpn":["h2"]}}}`, 200)
	primary := personalRequest(t, u, "POST", 0, fmt.Sprintf(`{"name":"primary","tunnel_proto":"ws","config":{"ws":{"host":"ws.test","path":"/abc"}},"failover_group_id":%d}`, backup.ID), 200)
	r := Rule{UserID: u.ID, InGroupID: 1, OutGroupID: primary.ID, ListenPort: 2222, Targets: "example.test:80"}
	if err := db.Create(&r).Error; err != nil {
		t.Fatal(err)
	}
	report := syncReq{UID: "backup", PortReport: true, TLSPort: 2200, UDPPort: 2201, Advertise: "node.test"}
	b := syncNodeForTest(t, backup.Token, report, 200)
	if len(b.Rules) != 1 || b.Rules[0].ID != r.ID || b.EnableUDP || !slices.Equal(b.TunnelALPN, []string{"h2"}) {
		t.Fatal("backup rules not propagated")
	}
	route := func() *syncOut {
		t.Helper()
		in := syncNodeForTest(t, "fixture", syncReq{UID: "in", PortReport: true}, 200)
		if len(in.Rules) != 1 || in.Rules[0].Out == nil {
			t.Fatal("missing personal route")
		}
		return in.Rules[0].Out
	}
	o := route()
	if len(o.Addrs) != 0 || o.Proto != "ws" || o.WSHost != "ws.test" || o.WSPath != "/abc" {
		t.Fatal("bad primary configuration")
	}
	fb := o.Fallback
	if fb == nil || fb.Mux || fb.Proto != "tls" || !slices.Equal(fb.Addrs, []string{"node.test:2200"}) || fb.TLS == nil || fb.TLS.SNI != "edge.test" || len(fb.UDPAddrs) != 0 || fb.Key != loadGroup(backup.ID).TunnelKey {
		t.Fatal("missing or incorrect failover route")
	}
	if err := recordTraffic(loadGroup(backup.ID), map[uint]int64{r.ID: 100}, nil); err != nil || loadGroup(backup.ID).TrafficUsed != 100 {
		t.Fatal("backup traffic not counted", err)
	}
	if err := db.Model(&DeviceGroup{}).Where("id=?", backup.ID).Update("in_limit", "99").Error; err != nil {
		t.Fatal(err)
	}
	if route().Fallback != nil || len(syncNodeForTest(t, backup.Token, report, 200).Rules) != 0 {
		t.Fatal("backup bypassed ingress restriction")
	}
	// Simulate stale references after an administrative change.
	if err := db.Model(&DeviceGroup{}).Where("id=?", backup.ID).Updates(map[string]any{"owner_id": 99, "in_limit": ""}).Error; err != nil {
		t.Fatal(err)
	}
	if route().Fallback != nil || len(syncNodeForTest(t, backup.Token, report, 200).Rules) != 0 {
		t.Fatal("foreign fallback exposed configuration")
	}
	if err := recordTraffic(loadGroup(backup.ID), map[uint]int64{r.ID: 100}, nil); err != nil || loadGroup(backup.ID).TrafficUsed != 100 {
		t.Fatal("foreign group accepted traffic", err)
	}
}

func TestConcurrentPersonalFailover(t *testing.T) {
	u := sampleDB(t)
	u.AllowDevice = true
	a := personalRequest(t, u, "POST", 0, `{"name":"first"}`, 200)
	b := personalRequest(t, u, "POST", 0, `{"name":"second"}`, 200)
	router := gin.New()
	router.PUT("/:id", func(c *gin.Context) { c.Set("user", u); handleEditMyEgress(c) })
	results := make(chan int, 2)
	for _, pair := range [][2]uint{{a.ID, b.ID}, {b.ID, a.ID}} {
		go func() {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest("PUT", fmt.Sprintf("/%d", pair[0]), strings.NewReader(fmt.Sprintf(`{"failover_group_id":%d}`, pair[1]))))
			results <- w.Code
		}()
	}
	codes := []int{<-results, <-results}
	slices.Sort(codes)
	if !slices.Equal(codes, []int{200, 400}) {
		t.Fatal("concurrent cycle not blocked", codes)
	}
}
