package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestPanelMoveChallenge(t *testing.T) {
	old := addressPolicy.Load()
	t.Cleanup(func() { addressPolicy.Store(old) })
	policy := &nodeAddressPolicy{URL: "https://node.example.test:8443", Nodes: []uint{17}, Revision: 1}
	addressPolicy.Store(policy)
	now := time.Now()
	for _, tc := range []struct {
		id              uint
		current, status string
	}{
		{18, "https://a.test", ""}, {17, "https://a.test", "manual"}, {17, "", ""}, {17, policy.URL, ""},
	} {
		if newPanelMove(policy, tc.id, tc.current, tc.status, now) != nil {
			t.Fatal("unexpected migration")
		}
	}
	offer := func(at time.Time) *panelMove { return newPanelMove(policy, 17, "https://a.test", "", at) }
	verify := func(challenge, host string, code int) string {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "https://"+host+"/api/v1/node/check-origin", strings.NewReader(`{"challenge":"`+challenge+`"}`))
		handleCheckOrigin(c)
		c.Writer.WriteHeaderNow()
		if w.Code != code || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("challenge status %d expected %d", w.Code, code)
		}
		if code != 200 {
			return ""
		}
		var got struct {
			Proof string `json:"proof"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got.Proof
	}
	const host = "node.example.test:8443"
	challenge := offer(now)
	verify(challenge.Challenge, "other.test:8443", 403)
	verify(challenge.Challenge, "node.example.test", 403)
	verify(strings.Repeat("0", 64), host, 403)
	verify(offer(now.Add(-2*time.Minute)).Challenge, host, 403)
	if proof := verify(challenge.Challenge, host, 200); proof != challenge.Proof || len(proof) != 64 {
		t.Fatal("mismatched proof")
	}
	verify(challenge.Challenge, host, 403)
	stale := offer(now)
	addressPolicy.Store(&nodeAddressPolicy{URL: policy.URL, Revision: 2})
	verify(stale.Challenge, host, 403)
}

func TestNodeAddressAdminPolicy(t *testing.T) {
	saved, old, defaultURL := db, addressPolicy.Load(), defaultNodeBaseURL
	db = maintenanceDB(t, filepath.Join(t.TempDir(), "address.db"))
	defaultNodeBaseURL = "https://nodes.example.test"
	t.Cleanup(func() { db = saved; addressPolicy.Store(old); defaultNodeBaseURL = defaultURL })
	loadNodeAddress()
	if installOrigin() != defaultNodeBaseURL {
		t.Fatal("server default")
	}
	node := Node{ID: 55, GroupID: 3, UID: "fixture"}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	update := func(raw string, want int) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPut, "/api/v1/admin/node_address", strings.NewReader(raw))
		handleAdminNodeAddress(c)
		if w.Code != want {
			t.Fatalf("response %d expected %d (%s)", w.Code, want, w.Body)
		}
	}
	for _, addr := range []string{"http://bad.test", "https://bad.test?demo", "https://user:secret@b.test", "https://bad.test/a", "https://bad.test:65536", "https://.invalid", "https://error.test#fragment", "https://[127.0.0.1]", "https://127.1", "https://0x7f000001", "https://[bad.test]"} {
		update(`{"url":"`+addr+`"}`, 400)
	}
	update(`{"nodes":[55]}`, 400)
	update(`{"url":"https://example.test","nodes":[56]}`, 400)
	update(`{"url":"https://NEW.example.test:443/","nodes":[55,55]}`, 200)
	update(`{"revision":0}`, 409)
	addressPolicy.Store(nil)
	loadNodeAddress()
	if installOrigin() != "https://new.example.test" || len(currentAddress().Nodes) != 1 || currentAddress().Nodes[0] != 55 {
		t.Fatal("saved address missing after restart")
	}
	update(`{"revision":1}`, 200)
	if installOrigin() != defaultNodeBaseURL || len(currentAddress().Nodes) != 0 {
		t.Fatal("restore fallback")
	}
}

func TestPanelMoveWSGuard(t *testing.T) {
	saved, old := db, addressPolicy.Load()
	db = maintenanceDB(t, filepath.Join(t.TempDir(), "check.db"))
	t.Cleanup(func() { db = saved; addressPolicy.Store(old) })
	g := DeviceGroup{Name: "probe", Type: "in", Token: "local-fixture"}
	if err := db.Create(&g).Error; err != nil {
		t.Fatal(err)
	}
	nodes := []Node{{ID: 13, GroupID: g.ID, UID: "chosen"}, {ID: 14, GroupID: g.ID, UID: "unchosen"}}
	if err := db.Create(&nodes).Error; err != nil {
		t.Fatal(err)
	}
	addressPolicy.Store(&nodeAddressPolicy{URL: "https://next.example.test", Nodes: []uint{13}})
	for _, tc := range []struct {
		host, token, check, uid string
		want                    int
	}{
		{"next.example.test", "bad", "chosen", "", 401},
		{"next.example.test", g.Token, "chosen", "chosen", 400},
		{"next.example.test", g.Token, "", "", 404},
		{"next.example.test", g.Token, "missing", "", 404},
		{"next.example.test", g.Token, "unchosen", "", 403},
		{"old.example.test", g.Token, "chosen", "", 403},
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "https://"+tc.host+"/api/v1/node/ws", nil)
		c.Request.Header.Set("Authorization", "Bearer "+tc.token)
		c.Request.Header.Set("X-Node-Check-UID", tc.check)
		c.Request.Header.Set("X-Node-UID", tc.uid)
		handleNodeWS(c)
		c.Writer.WriteHeaderNow()
		if w.Code != tc.want {
			t.Fatalf("unexpected WS check %s %s got %d, want %d", tc.host, tc.check, w.Code, tc.want)
		}
	}
}
