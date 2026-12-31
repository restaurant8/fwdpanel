package main

import (
	"encoding/json"
	"fmt"
	"gorm.io/gorm"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestOpsThresholdsRecoveryAndGaps(t *testing.T) {
	p := defaultOperationPolicy()
	p.Enabled = true
	p.HoldSec, p.HealthySec, p.RampSec = 10, 5, 20
	s := OperationState{Stage: "normal", Pct: 100}
	n := int64(1000)
	var events []string
	step := func(seconds int, lat float64, health, stage string, pct int) {
		t.Helper()
		n += int64(seconds)
		r := operationReading{State: health, report: n, probe: n}
		if lat >= 0 {
			r.LatencyMS = &lat
		}
		if event := s.advance(p, r, n); event != nil {
			events = append(events, event.Stage)
		}
		if s.Stage != stage || s.Pct != pct {
			t.Fatalf("at %d expected %s %d%% got %+v", n, stage, pct, s)
		}
	}
	step(0, 300, "healthy", "watch", 100)
	step(5, 20, "healthy", "normal", 100)
	step(5, 310, "healthy", "watch", 100)
	step(5, 310, "healthy", "watch", 100)
	first := s
	bad := 330.
	if s.advance(p, operationReading{State: "healthy", LatencyMS: &bad, probe: n, report: n + 1}, n+5) != nil || first != s {
		t.Fatal("same probe was counted twice")
	}
	step(25, 310, "healthy", "watch", 100)
	step(10, 310, "healthy", "reduced", 20)
	step(5, 250, "healthy", "reduced", 20)
	step(5, 20, "healthy", "reduced", 20)
	step(5, -1, "healthy", "reduced", 20)
	step(5, 20, "healthy", "reduced", 20)
	step(5, 20, "healthy", "recovering", 20)
	step(5, 20, "healthy", "recovering", 40)
	step(60, 20, "healthy", "recovering", 40)
	step(5, 320, "healthy", "reduced", 20)
	step(5, 25, "healthy", "reduced", 20)
	step(5, 25, "healthy", "recovering", 20)
	step(10, 25, "healthy", "recovering", 60)
	step(10, 25, "healthy", "normal", 100)
	step(5, -1, "down", "reduced", 20)
	step(5, -1, "recovering", "reduced", 20)
	if !slices.Equal(events, []string{"reduced", "recovering", "reduced", "recovering", "normal", "reduced"}) {
		t.Fatal(events)
	}
}

func TestOpsThresholdReasons(t *testing.T) {
	p := defaultOperationPolicy()
	p.Enabled = true
	f := func(n float64) *float64 { return &n }
	for _, c := range []struct {
		r             operationReading
		prior, reason string
		clear         bool
	}{
		{operationReading{State: "healthy", LossPct: f(10)}, "", "loss", false},
		{operationReading{State: "healthy", FailurePct: f(20)}, "", "failure", false},
		{operationReading{State: "healthy", UtilizationPct: f(90)}, "", "congestion", false},
		{operationReading{State: "healthy", UtilizationPct: f(80)}, "congestion", "", false},
		{operationReading{State: "healthy", UtilizationPct: f(79)}, "congestion", "", true},
		{operationReading{State: "healthy"}, "loss", "", false},
		{operationReading{State: "healthy"}, "congestion", "", false},
		{operationReading{State: "down", LossPct: f(50), UtilizationPct: f(100)}, "", "down", false},
		{operationReading{State: "healthy", FailurePct: f(16)}, "failure", "", false},
		{operationReading{State: "healthy", FailurePct: f(15)}, "failure", "", true},
	} {
		if reason, clear := c.r.classify(p, c.prior); reason != c.reason || clear != c.clear {
			t.Fatal(c, reason, clear)
		}
	}
	r := operationReading{State: "healthy", LatencyMS: f(500), UtilizationPct: f(99)}
	p.QualityEnabled = false
	if reason, _ := r.classify(p, ""); reason != "congestion" {
		t.Fatal(reason)
	}
	p.QualityEnabled, p.CongestionEnabled = true, false
	if reason, _ := r.classify(p, ""); reason != "latency" {
		t.Fatal(reason)
	}
}

func TestOpsPolicyChecks(t *testing.T) {
	u := sampleDB(t)
	policy := defaultOperationPolicy()
	asJSON := func(p operationPolicy) string { v, _ := json.Marshal(p); return string(v) }
	put := func(body string, code int) {
		t.Helper()
		w := request(t, u, handleOperationPolicy, "PUT", body)
		if w.Code != code {
			t.Fatal(body, w.Code, w.Body.String())
		}
	}
	put(asJSON(policy), 403)
	monitorGET(t, u, handleAdminOperations, "", 403)
	u.Admin = true
	for _, bad := range []string{"{}", "null", asJSON(policy) + "{}", strings.Replace(asJSON(policy), "false", "null", 1), strings.Replace(asJSON(policy), "[]", "null", 1), strings.Replace(asJSON(policy), "300", "0", 1), strings.Replace(asJSON(policy), "15", "3.5", 1), strings.Replace(asJSON(policy), "{", `{"server":1,`, 1)} {
		put(bad, 400)
	}
	for _, mutate := range []func(*operationPolicy){
		func(p *operationPolicy) { p.GroupIDs = []uint{1} },
		func(p *operationPolicy) { p.GroupIDs = []uint{2, 2} },
		func(p *operationPolicy) { p.GroupIDs = []uint{10} },
		func(p *operationPolicy) { p.GroupIDs = []uint{0} },
		func(p *operationPolicy) { p.LossPct = 0 },
		func(p *operationPolicy) { p.FailurePct = 101 },
		func(p *operationPolicy) { p.CongestionPct = 49 },
		func(p *operationPolicy) { p.RampSec = 9 },
		func(p *operationPolicy) { p.FloorPct = 91 },
		func(p *operationPolicy) { p.HoldSec = 4 },
		func(p *operationPolicy) { p.HealthySec = 601 },
		func(p *operationPolicy) { p.Enabled = true; p.QualityEnabled = false; p.CongestionEnabled = false },
	} {
		bad := policy
		mutate(&bad)
		put(asJSON(bad), 400)
	}
	for _, id := range []uint{2, 3} {
		if err := db.Create(&DeviceGroup{ID: id, Name: fmt.Sprint("g", id), Type: GroupOut, Token: fmt.Sprint("t", id)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	old := scheduleSnapshot.Swap(nil)
	t.Cleanup(func() { scheduleSnapshot.Store(old) })
	policy.Enabled = true
	policy.GroupIDs = []uint{3, 2}
	put(asJSON(policy), 200)
	put(asJSON(policy), 409)
	read, err := readOperationPolicy(db)
	if err != nil || !read.Enabled || read.Revision != 1 || !slices.Equal(read.GroupIDs, []uint{2, 3}) {
		t.Fatal(read, err)
	}
	if !read.includes(2) || read.includes(4) {
		t.Fatal("group scoping")
	}
}

func TestOpsPersistentIndependentPaths(t *testing.T) {
	u := sampleDB(t)
	u.Admin = true
	old := scheduleSnapshot.Swap(nil)
	t.Cleanup(func() { scheduleSnapshot.Store(old) })
	for _, n := range []any{
		&DeviceGroup{ID: 2, Name: "out", Type: GroupOut, Token: "not-public"},
		&Node{ID: 4, GroupID: 1, UID: "in", Name: "A"},
		&Node{ID: 5, GroupID: 2, UID: "target", Name: "E"},
	} {
		if err := db.Create(n).Error; err != nil {
			t.Fatal(err)
		}
	}
	p := defaultOperationPolicy()
	p.Enabled = true
	p.HoldSec, p.HealthySec, p.RampSec = 5, 5, 20
	now := time.Now().Truncate(time.Second).Add(-10 * time.Second)
	p, err := saveOperationPolicy(db, p, now)
	if err != nil {
		t.Fatal(err)
	}
	out := &syncOut{GroupID: 2, Addrs: []string{"hidden:2"}, UDPAddrs: []string{"hidden:3"}, Schedule: "global", NodeIDs: []uint{5}, Weights: []int{4}}
	live := newRouteLive(&syncReq{RouteReport: true, GlobalCapable: true, OpsCapable: true, ActiveChecks: true}, &syncResp{Rules: []syncRule{{ID: 7, Out: out}}})
	push := func(offset int64, loss float64) *scheduleView {
		t.Helper()
		at := now.Add(time.Duration(offset) * time.Second)
		row := routeMetric{GroupID: 2, NodeID: 5, Transport: "tcp", State: "healthy", Samples: 10, LastCheck: at.Unix(), OpsPct: 100}
		dgram := row
		dgram.Transport, dgram.LossPct, dgram.LossSamples = "udp", loss, 20
		live = live.snapshot([]routeMetric{row, dgram}, false, at)
		v := &scheduleView{at: at, exits: loadMap{exitKey{2, 5}: {paths: map[uint]*pathLoad{4: {}}, expires: at.Add(scheduleTTL)}}}
		if err := publishScheduling(db, v, map[uint]*routeLive{4: live}); err != nil {
			t.Fatal(err)
		}
		return v
	}
	push(0, 20)
	protected := push(5, 20)
	hints, _ := protected.hints(4, live, protected.at)
	if len(hints) != 1 || hints[0].OpsUDPPct != 20 || hints[0].OpsTCPPct != 100 || hints[0].OpsRampSec != 20 || hints[0].OpsFloorPct != 20 {
		t.Fatal(hints)
	}
	legacy := *live
	legacy.opsCapable = false
	h, _ := protected.hints(4, &legacy, protected.at)
	if len(h) != 1 || h[0].OpsUDPPct != 0 || h[0].OpsTCPPct != 0 {
		t.Fatal(h)
	}
	// 数据库是进度的来源，丢弃内存快照模拟面板重启。
	scheduleSnapshot.Store(nil)
	push(10, 0)
	var state OperationState
	if err := db.First(&state).Error; err != nil || state.Stage != "reduced" || !state.Clear {
		t.Fatal(state, err)
	}
	check := func(routes, events int) {
		t.Helper()
		data := monitorGET(t, u, handleAdminOperations, "", 200)
		var got struct {
			Routes []operationRow
			Events []operationEventRow
		}
		if json.Unmarshal([]byte(data), &got) != nil || len(got.Routes) != routes || len(got.Events) != events || strings.Contains(data, "not-public") || strings.Contains(data, "hidden:") {
			t.Fatal(data)
		}
	}
	check(2, 1)
	p.Enabled = false
	if _, err := saveOperationPolicy(db, p, time.Now()); err != nil {
		t.Fatal(err)
	}
	disabled := scheduleSnapshot.Load()
	hints, _ = disabled.hints(4, live, disabled.at)
	if len(hints) != 1 || hints[0].OpsUDPPct != 0 {
		t.Fatal(hints)
	}
	check(2, 2)
	if err := db.First(&OperationState{}).Error; err != gorm.ErrRecordNotFound {
		t.Fatal(err)
	}
	if err := db.Model(&DeviceGroup{}).Where("id=2").Update("hide_in_status", 2).Error; err != nil {
		t.Fatal(err)
	}
	check(0, 0)
}
