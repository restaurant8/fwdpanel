package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestOfficialJSONLines(t *testing.T) {
	u := sampleDB(t)
	lines := []string{
		`{"name":"plain","listen_port":23001,"dest":["one.test:443","two.test:443"],"dest_policy":"round","accept_proxy_protocol":1,"proxy_protocol":2,"connection_limit":11,"ip_limit":2,"speed_limit":125000}`,
		`{"name":"single","listen_port":23002,"dest":["127.0.0.1:443"],"proxy_protocol":3,"tls":{"sni":"One.Test","shared_type":0,"shaping":[3,2000],"origin_fetch":3,"alpn":["h2"]}}`,
		`{"name":"legacy","listen_port":23003,"dest":["one.test:443"],"tls":{"shared_type":1}}`,
		`{"name":"unsupported","listen_port":23004,"dest":["one.test:443"],"tls":{"sni":"one.test","origin_fetch":1}}`,
	}
	body, _ := json.Marshal(map[string]any{"in_group_id": 1, "defaults": map[string]bool{"paused": true}, "lines": "\uFEFF" + strings.Join(lines, "\r\n")})
	w := request(t, u, handleBatchRules, "POST", string(body))
	var result struct {
		Created int
		Errors  []string
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Created != 2 || len(result.Errors) != 2 || !strings.Contains(result.Errors[0], "第 3 行") || !strings.Contains(result.Errors[1], "origin_fetch=1") {
		t.Fatal(w.Body.String())
	}
	var rows []Rule
	if err := db.Order("listen_port").Find(&rows).Error; err != nil || len(rows) != 2 {
		t.Fatal(err, len(rows))
	}
	a, b := rows[0], rows[1]
	if !a.Paused || a.InGroupID != 1 || a.Targets != "one.test:443\ntwo.test:443" || a.LB != "roundrobin" || !a.AcceptPP || a.SendPP != 3 || a.ConnLimit != 11 || a.IPLimit != 2 || a.SpeedLimit != 125000 || a.TLS != nil {
		t.Fatalf("wrong plain fields %+v", a)
	}
	if !b.Paused || b.SendPP != 2 || b.TLS == nil || b.TLS.Mode != tlsStandalone || !b.TLS.OriginTLS || b.TLS.OriginName != "one.test" || len(b.TLS.Shape) != 2 || len(b.TLS.ALPN) != 1 {
		t.Fatalf("wrong TLS fields %+v", b)
	}
}

func TestImportPartialTLSKeepsOriginAndPolicy(t *testing.T) {
	u := sampleDB(t)
	req := `{"in_group_id":1,"rules":[{"name":"tls","listen_port":23450,"dest":["127.0.0.1:443"],"tls":{"sni":"public.test","origin_tls":true,"origin_name":"origin.test"}}]}`
	if w := request(t, u, handleBatchRules, "POST", req); !strings.Contains(w.Body.String(), `"created":1`) {
		t.Fatal(w.Body.String())
	}
	w := request(t, u, handleBatchRules, "POST", `{"in_group_id":1,"mode":"update","rules":[{"listen_port":23450,"tls":{"sni":"changed.test"}}]}`)
	var r Rule
	if !strings.Contains(w.Body.String(), `"updated":1`) || db.First(&r).Error != nil || r.TLS == nil || r.TLS.SNI != "changed.test" || !r.TLS.OriginTLS || r.TLS.OriginName != "origin.test" {
		t.Fatal(w.Body.String(), r)
	}
	if err := db.Model(&DeviceGroup{}).Where("id=1").Update("config", `{"tls_inbound_policy":2}`).Error; err != nil {
		t.Fatal(err)
	}
	if w := request(t, u, handleBatchRules, "POST", req); !strings.Contains(w.Body.String(), "只允许管理员") {
		t.Fatal(w.Body.String())
	}
	if len(syncNodeForTest(t, "fixture", syncReq{UID: "in-test", Name: "in"}, 200).Rules) != 0 {
		t.Fatal("non-admin TLS rule under admin-only policy")
	}
	u.Admin = true
	if err := db.Save(u).Error; err != nil {
		t.Fatal(err)
	}
	if len(syncNodeForTest(t, "fixture", syncReq{UID: "in-test", Name: "in"}, 200).Rules) != 1 {
		t.Fatal("admin TLS rule missing")
	}
}

func TestRejectUnsupportedTLS(t *testing.T) {
	u := sampleDB(t)
	for _, raw := range []string{
		`{"mode":2}`, `{"mode":3,"share_port":443}`, `{"sni":"a.test","share_port":443}`, `{"uid":"1"}`,
		`{"shared_type":1}`, `{"shared_type":2,"parent_port":443}`, `{"sni":"a.test","parent_port":443}`, `{"shared_uid":[1]}`,
		`{"origin_fetch":2,"sni":"a.test"}`, `{"sni":"a.test,b.test","origin_fetch":3}`, `{"origin_fetch":3,"empty_sni":true}`,
		`{"origin_fetch":3,"sni":"a.test","origin_tls":true}`, `{"origin_fetch":9}`, `{"shared_type":0,"mode":0}`,
	} {
		rule := `{"name":"bad","in_group_id":1,"listen_port":23001,"targets":"a.test:443","tls":` + raw + `}`
		if w := request(t, u, handleCreateRule, "POST", rule); w.Code != 400 {
			t.Fatal(raw, w.Body.String())
		}
		w := request(t, u, handleBatchRules, "POST", `{"in_group_id":1,"rules":[`+rule+`],"defaults":{"tls":null}}`)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"created":0`) || !strings.Contains(w.Body.String(), "第 1 条") {
			t.Fatal(raw, w.Body.String())
		}
	}
}

func TestUnsupportedTLSIsQuarantined(t *testing.T) {
	u := sampleDB(t)
	legacy := []string{`{"mode":2,"uid":"0"}`, `{"mode":3,"share_port":23001,"sni":"a.test"}`, `{"broken"`, `{"shared_type":2,"sni":"a.test"}`}
	for i, raw := range legacy {
		r := Rule{UserID: u.ID, Name: "old", InGroupID: 1, ListenPort: 23001 + i, Targets: "a.test:443", LB: "random", TLSConfig: raw}
		if err := db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}
	resp := syncNodeForTest(t, "fixture", syncReq{UID: "in-test", Name: "in"}, 200)
	if len(resp.Rules) != 0 {
		t.Fatal("retired TLS rules reached node")
	}
	w := request(t, u, handleBatchAction, "POST", `{"action":"resume","ids":[1,2,3,4]}`)
	if !strings.Contains(w.Body.String(), `"done":0`) {
		t.Fatal(w.Body.String())
	}
	w = request(t, u, handleBatchRules, "POST", `{"in_group_id":1,"mode":"update","rules":[{"listen_port":23001,"tls":null,"paused":false}]}`)
	if !strings.Contains(w.Body.String(), `"updated":0`) {
		t.Fatal(w.Body.String())
	}
	var rows []Rule
	if err := db.Order("listen_port").Find(&rows).Error; err != nil || len(rows) != len(legacy) {
		t.Fatal(err, len(rows))
	}
	for i, r := range rows {
		if r.TLS != nil || !r.TLSUnsupported || !r.Paused || r.TLSConfig != legacy[i] {
			t.Fatal("lost legacy TLS config", i)
		}
	}
	w = request(t, u, handleBatchRules, "POST", `{"in_group_id":1,"mode":"update","rules":[{"listen_port":23001,"tls":{"mode":1,"sni":"a.test"}}]}`)
	if !strings.Contains(w.Body.String(), `"updated":1`) {
		t.Fatal(w.Body.String())
	}
	var r Rule
	if db.First(&r, 1).Error != nil || !r.Paused || r.TLSUnsupported || r.TLS == nil || r.TLS.Mode != 1 {
		t.Fatal("bad migration", r)
	}
	if w = request(t, u, handleBatchAction, "POST", `{"action":"resume","ids":[1]}`); !strings.Contains(w.Body.String(), `"done":1`) {
		t.Fatal(w.Body.String())
	}
	resp = syncNodeForTest(t, "fixture", syncReq{UID: "in-test", Name: "in"}, 200)
	if len(resp.Rules) != 1 || resp.Rules[0].TLS == nil || resp.Rules[0].TLS.Mode != 1 {
		t.Fatal("standalone rule missing", resp.Rules)
	}
}
