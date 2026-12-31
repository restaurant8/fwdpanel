package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestImportOverridesAndChanges(t *testing.T) {
	u := sampleDB(t)
	u.MaxRules = 1
	post := func(body string) string { return request(t, u, handleBatchRules, "POST", body).Body.String() }
	result := post(`{"in_group_id":1,"rules":[{"name":"one","listen_port":25111,"dest":["example.test:99"],"paused":true,"connection_limit":4,"dest_policy":"random","tls":{"mode":1,"sni":"example.test"}}],"defaults":{"dest_policy":"round","accept_proxy_protocol":1}}`)
	if !strings.Contains(result, `"created":1`) {
		t.Fatal(result)
	}
	var r Rule
	if db.First(&r).Error != nil || r.ConnLimit != 4 || !r.AcceptPP || r.LB != "roundrobin" {
		t.Fatal(r)
	}
	db.Model(&r).Update("traffic_used", 234)
	result = post(`{"mode":"update","in_group_id":1,"rules":[{"listen_port":25111,"connection_limit":0,"dest":["other.test:88"],"dest_policy":"least_load"},{"listen_port":25112,"name":"missing"},{"name":"no-port"}]}`)
	if !strings.Contains(result, `"updated":1`) || !strings.Contains(result, "未匹配") {
		t.Fatal(result)
	}
	db.First(&r, r.ID)
	if !r.Paused || r.ConnLimit != 0 || r.TLS == nil || r.Name != "one" || r.LB != "least_load" || r.Targets != "other.test:88" || r.TrafficUsed != 234 {
		t.Fatal(r)
	}
	result = post(`{"in_group_id":1,"mode":"update","lines":"two#25111#127.0.0.1#1234"}`)
	if !strings.Contains(result, `"updated":1`) {
		t.Fatal(result)
	}
	u.ID = 999
	result = post(`{"in_group_id":1,"mode":"update","lines":"hijacked#25111#127.0.0.1#5678"}`)
	if !strings.Contains(result, `"updated":0`) {
		t.Fatal(result)
	}
	db.First(&r, r.ID)
	if r.Name != "two" || r.Targets != "127.0.0.1:1234" || r.TLS == nil || r.UserID != 17 {
		t.Fatal(r)
	}
	if request(t, u, handleBatchRules, "POST", `{"defaults":{"dest":["x:1"]}}`).Code != 400 {
		t.Fatal("dest override accepted")
	}
}

func TestPersonalAndDirectPolicy(t *testing.T) {
	u := User{ID: 19}
	in := DeviceGroup{Type: GroupIn, DirectPolicy: 1, OutLimit: "4,禁止单端", SplitOutPolicy: true}
	own := DeviceGroup{ID: 6, Type: GroupOut, OwnerID: 19}
	if checkRulePerm(&u, &in, nil) != nil || checkRulePerm(&u, &in, &own) == nil {
		t.Fatal("personal and direct must be independent")
	}
	in.SplitOutPolicy = false
	if checkRulePerm(&u, &in, nil) == nil {
		t.Fatal("old group gained access")
	}
	in.OutLimit = "4"
	if checkRulePerm(&u, &in, &own) == nil {
		t.Fatal("old whitelist no longer enforced")
	}
	in.SplitOutPolicy = true
	if checkRulePerm(&u, &in, &own) != nil {
		t.Fatal("personal route blocked")
	}
	own.OwnerID = 27
	if checkRulePerm(&u, &in, &own) == nil {
		t.Fatal("unowned egress")
	}
	own.OwnerID = 0
	if checkRulePerm(&u, &in, &own) == nil {
		t.Fatal("site whitelist ignored")
	}
	in.DirectPolicy = 0
	if checkRulePerm(&u, &in, nil) == nil {
		t.Fatal("disabled direct route")
	}
}

func TestProxyModeMapping(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  int
	}{
		{`{"proxy_protocol":2}`, 3}, {`{"proxy_protocol":3}`, 2}, {`{"send_pp":2}`, 2},
		{`{"accept_pp":false,"lb":"random","conn_limit":0,"proxy_protocol":2}`, 2}} {
		fields, err := importFields(tc.input, false)
		if err != nil || string(fields["send_pp"]) != strconv.Itoa(tc.want) {
			t.Fatal(tc.input, err)
		}
	}
}

func TestLoadDeadline(t *testing.T) {
	g := DeviceGroup{OfflineDrain: 60}
	n := Node{LastSeen: time.Now().Add(-40 * time.Second)}
	if !availableForLoad(&g, &n) {
		t.Fatal("removed too early")
	}
	n.LastSeen = time.Now().Add(-61 * time.Second)
	if availableForLoad(&g, &n) {
		t.Fatal("stale target")
	}
}

func TestOwnedDevices(t *testing.T) {
	u := sampleDB(t)
	if request(t, u, handleCreateMyEgress, "POST", `{"name":"private"}`).Code != 403 {
		t.Fatal("policy")
	}
	u.AllowDevice = true
	w := request(t, u, handleCreateMyEgress, "POST", `{"name":"private"}`)
	var g DeviceGroup
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &g) != nil || g.OwnerID != u.ID || g.Token == "" {
		t.Fatal(w.Code)
	}
	id := strconv.Itoa(int(g.ID))
	withID := func(h gin.HandlerFunc) gin.HandlerFunc { return func(c *gin.Context) { c.Params[0].Value = id; h(c) } }
	clear := func(c *gin.Context) {
		c.Params = gin.Params{{Key: "action", Value: "reset_traffic"}}
		handlePersonalBatch(c)
	}
	u.ID = 999
	if request(t, u, withID(handleEditMyEgress), "PUT", `{"name":"foreign"}`).Code != 404 || request(t, u, withID(handlePersonalToken), "POST", "").Code != 404 || request(t, u, withID(handleDeleteMyEgress), "DELETE", "").Code != 404 {
		t.Fatal("foreign device")
	}
	u.ID = 17
	db.Model(&g).Update("traffic_used", 456)
	if request(t, u, clear, "POST", `{"ids":[1,`+id+`]}`).Code != 400 {
		t.Fatal("foreign batch")
	}
	if request(t, u, withID(handleEditMyEgress), "PUT", `{"name":"new","tunnel_proto":"ws"}`).Code != 200 || request(t, u, withID(handlePersonalToken), "POST", "").Code != 200 {
		t.Fatal("own device")
	}
	var after DeviceGroup
	db.First(&after, g.ID)
	if after.Name != "new" || after.TunnelProto != "ws" || after.Token == g.Token || after.TrafficUsed != 456 {
		t.Fatal("edit/token/batch rollback")
	}
	if request(t, u, clear, "POST", `{"ids":[`+id+`]}`).Code != 200 {
		t.Fatal("clear")
	}
	if request(t, u, withID(handleDeleteMyEgress), "DELETE", "").Code != 200 {
		t.Fatal("delete")
	}
}

func TestLookingGlassAndRoutes(t *testing.T) {
	u := sampleDB(t)
	registerRoutes(gin.New().Group("/api/v1"))
	if request(t, u, handleLookingGlass, "POST", `{"node_id":1,"host":"localhost"}`).Code != 403 {
		t.Fatal("default policy")
	}
	saveKV("site", siteSettings{AllowLookingGlass: true})
	if request(t, u, handleLookingGlass, "POST", `{"node_id":1,"host":"127.0.0.1:80"}`).Code != 400 {
		t.Fatal("invalid host")
	}
	for _, s := range []string{"", "foo;bar", "a b", "http://example.test", "fe80::1%en0", "example.test:80", "-V"} {
		if validProbeHost(s) {
			t.Fatal(s)
		}
	}
	if !validProbeHost("::1") || !validProbeHost("one.example.test") {
		t.Fatal("valid host rejected")
	}
	if err := cliRenameUser("test", "new.name"); err != nil {
		t.Fatal(err)
	}
	if err := cliRenameUser("new.name", "!"); err == nil {
		t.Fatal("bad username")
	}
}
