package main

import (
	"encoding/json"
	"fmt"
	"github.com/gin-gonic/gin"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestScheduleCompatibility(t *testing.T) {
	if scheduleOrDefault("") != "least_load" || scheduleOrDefault("unsupported") != "least_load" {
		t.Fatal("default schedule")
	}
	for _, mode := range []string{"", "least_load", "latency", "bandwidth", "smart", "global", "invalid"} {
		cfg := groupConfig{Schedule: mode}
		p, err := parsePersonalConfig(json.RawMessage(fmt.Sprintf(`{"schedule":%q}`, mode)))
		invalid := mode == "invalid"
		if (cfg.validate() != "") != invalid || (err != nil) != invalid {
			t.Fatal(mode, err)
		}
		if !invalid {
			g := DeviceGroup{Config: `{"schedule":"bandwidth","max_fail":9}`}
			if err := p.apply(&g); err != nil || g.cfg().Schedule != mode || g.cfg().MaxFail != 9 {
				t.Fatal(mode, g.Config, err)
			}
		}
	}
}

func TestRouteSnapshotAuthorization(t *testing.T) {
	now := time.Now()
	backup := &syncOut{GroupID: 3, NodeIDs: []uint{0}, Addrs: []string{"static:2"}}
	root := &syncOut{GroupID: 2, NodeIDs: []uint{1}, Addrs: []string{"node:1"}, UDPAddrs: []string{"node:5"}, Fallback: backup, Schedule: "smart", CapacityMbps: []int{400}, Weights: []int{3}}
	resp := &syncResp{Rules: []syncRule{{Out: root}, {Next: root}, {Out: &syncOut{GroupID: 4, NodeIDs: []uint{6}, Addrs: []string{"node:1"}, Reverse: true}}}}
	if newRouteLive(&syncReq{}, resp) != nil {
		t.Fatal("legacy node")
	}
	ok := routeMetric{GroupID: 2, NodeID: 1, Transport: "tcp", State: "healthy", Schedule: "injected", CapacityMbps: 9999, Weight: 333, LossSamples: 4, LossPct: 25}
	udp := ok
	udp.Transport = "udp"
	spare := routeMetric{GroupID: 3, Transport: "tcp", State: "down", Backup: true}
	reports := []routeMetric{ok, ok, udp, spare}
	l := newRouteLive(&syncReq{RouteReport: true, Routes: reports}, resp)
	if len(l.allowed) != 3 || len(l.metrics) != 3 || l.metrics[0].LossSamples != 0 || l.metrics[1].LossPct != 25 || l.metrics[2].Schedule != "least_load" || l.metrics[0].Weight != 3 || l.metrics[0].CapacityMbps != 400 || l.metrics[0].Schedule != "smart" {
		t.Fatalf("%+v", l)
	}
	for _, mutate := range []func(*routeMetric){
		func(m *routeMetric) { m.GroupID = 9 }, func(m *routeMetric) { m.NodeID = 2 }, func(m *routeMetric) { m.Backup = true },
		func(m *routeMetric) { m.Transport = "ssh" }, func(m *routeMetric) { m.State = "injected" }, func(m *routeMetric) { m.LatencyMS = -1 },
		func(m *routeMetric) { m.Samples = 21 }, func(m *routeMetric) { m.FailurePct = 102 }, func(m *routeMetric) { m.LossSamples = 21 }, func(m *routeMetric) { m.LossPct = -1 },
	} {
		bad := udp
		mutate(&bad)
		if len(l.snapshot([]routeMetric{bad}, false, now).metrics) > 0 {
			t.Fatal(bad)
		}
	}
	extra := make([]routeMetric, maxRouteMetrics+1)
	extra[maxRouteMetrics] = ok
	if n := l.snapshot(extra, false, now); !n.truncated || len(n.metrics) > 0 {
		t.Fatal("missing truncation")
	}
	const id = 300099
	t.Cleanup(func() { liveMu.Lock(); delete(live, id); liveMu.Unlock() })
	l.updated = now.Add(-2 * time.Second)
	setLive(id, nodeLive{Routes: l})
	updateRouteLive(id, []routeMetric{udp}, false)
	updateRouteLive(id, []routeMetric{spare}, false)
	curr := getLive(id).Routes
	if len(l.metrics) != 3 || len(curr.metrics) != 1 || curr.metrics[0].Transport != "udp" {
		t.Fatal("in-place mutation or missing rate limit")
	}
	setLive(id, nodeLive{Routes: newRouteLive(&syncReq{RouteReport: true, Routes: reports}, &syncResp{})})
	if len(getLive(id).Routes.metrics) != 0 {
		t.Fatal("revoked routes still visible")
	}
}

func TestRouteSyncAndCapacity(t *testing.T) {
	u := sampleDB(t)
	g := DeviceGroup{ID: 2, Type: GroupOut, Name: "Primary", Token: "out", TunnelKey: "opaque-key", TunnelProto: "tls_simple", Config: `{"schedule":"smart"}`, FailoverGroupID: 3}
	for _, v := range []any{&g, &DeviceGroup{ID: 3, Type: GroupOut, Name: "Backup", Token: "spare", TunnelKey: "other-key", TunnelProto: "tls_simple", Config: `{"connect_type":"static","connect_address":"secondary.test","connect_port":8443}`},
		&Rule{UserID: u.ID, InGroupID: 1, OutGroupID: g.ID, ListenPort: 13456, Targets: "example.test:80"}} {
		if err := db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	req := syncReq{UID: "a", Name: "Edge A", PortReport: true, Weight: 4, TLSPort: 444, UDPPort: 445, Advertise: "edge.test"}
	syncNodeForTest(t, "out", req, 200)
	other := req
	other.UID, other.Name, other.Advertise, other.Weight = "b", "Edge B", "b.test", 2
	syncNodeForTest(t, "out", other, 200)
	capacity := func(id string, value string, code int) {
		t.Helper()
		w := request(t, u, func(c *gin.Context) { c.Params[0].Value = id; handleAdminNodeCapacity(c) }, "PUT", value)
		if w.Code != code {
			t.Fatal(id, value, w.Code, w.Body.String())
		}
	}
	if request(t, u, handleAdminRoutes, "GET", "").Code != 403 {
		t.Fatal("private routes")
	}
	capacity("1", `{"capacity_mbps":50}`, 403)
	u.Admin = true
	for _, body := range []string{"{}", `{"capacity_mbps":-1}`, `{"capacity_mbps":null}`, `{"capacity_mbps":1.1}`, `{"capacity_mbps":1000001}`} {
		capacity("1", body, 400)
	}
	capacity("invalid", `{"capacity_mbps":1}`, 400)
	capacity("1", `{"capacity_mbps":50}`, 200)
	capacity("2", `{"capacity_mbps":1000000}`, 200)
	capacity("2", `{"capacity_mbps":0}`, 200)
	syncNodeForTest(t, "out", req, 200)
	var n Node
	if db.First(&n, 1).Error != nil || n.CapacityMbps != 50 || statusRow(&n, false).CapacityMbps != 0 || statusRow(&n, true).CapacityMbps != 50 {
		t.Fatal("capacity persistence or visibility")
	}
	metrics := []routeMetric{{GroupID: 2, NodeID: 1, Transport: "udp", State: "healthy", Samples: 3, LossPct: 25, LossSamples: 4}, {GroupID: 3, Backup: true, Transport: "tcp", State: "down"}}
	R := syncNodeForTest(t, "fixture", syncReq{UID: "in", Name: "Ingress", RouteReport: true, ActiveChecks: true, Routes: metrics}, 200)
	if len(R.Rules) != 1 || R.Rules[0].Out == nil || R.Interval != 5 {
		t.Fatal(R)
	}
	o := R.Rules[0].Out
	if !slices.Equal(o.NodeIDs, []uint{1, 2}) || !slices.Equal(o.Weights, []int{4, 2}) || !slices.Equal(o.CapacityMbps, []int{50, 0}) || o.Schedule != "smart" || o.Fallback == nil || !slices.Equal(o.Fallback.NodeIDs, []uint{0}) {
		t.Fatal(o)
	}
	capacity("3", `{"capacity_mbps":1}`, 400)
	fetch := func() routeSource {
		t.Helper()
		w := request(t, u, handleAdminRoutes, "GET", "")
		var data struct{ Sources []routeSource }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil || len(data.Sources) != 1 || strings.Contains(w.Body.String(), "opaque-key") || strings.Contains(w.Body.String(), ".test") || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(w.Body.String())
		}
		return data.Sources[0]
	}
	s := fetch()
	if !s.ActiveChecks || !s.Reporting || len(s.Routes) != 2 || s.Routes[0].NodeName != "Edge A" || s.Routes[0].LossPct != 25 || s.Routes[1].NodeName != "固定地址" {
		t.Fatal(s)
	}
	if err := db.Model(&g).Update("hide_in_status", 2).Error; err != nil {
		t.Fatal(err)
	}
	if s = fetch(); len(s.Routes) != 1 || !s.Routes[0].Backup {
		t.Fatal(s)
	}
	syncNodeForTest(t, "fixture", syncReq{UID: "in"}, 200)
	if s = fetch(); s.Reporting || len(s.Routes) != 0 {
		t.Fatal(s)
	}
}
