package main

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSharedPressureAndTTL(t *testing.T) {
	now := time.Now().Truncate(5 * time.Second)
	group := &syncOut{Schedule: "global", GroupID: 7, NodeIDs: []uint{17}, Addrs: []string{"a"}, UDPAddrs: []string{"b"}}
	resp := syncResp{Rules: []syncRule{{ID: 14, Out: group}}}
	current := map[uint]*routeLive{}
	readings := map[HistoryStream]monitorValue{}
	for _, id := range []uint{1, 2, 3} {
		l := newRouteLive(&syncReq{RouteReport: true, GlobalCapable: true}, &resp)
		l.updated = now.Add(-time.Duration(id) * time.Second)
		if id == 3 {
			l.updated = now.Add(-scheduleTTL)
		}
		current[id] = l
		for _, tr := range []string{"tcp", "udp"} {
			v := monitorValue{state: "healthy"}
			v.put(6, 100)
			if id == 1 && tr == "udp" {
				v.put(2, 35)
			}
			v.put(4, float64(id)*bytesPerMbps)
			v.put(5, float64(id))
			readings[HistoryStream{SourceID: id, GroupID: 7, TargetID: 17, Transport: tr}] = v
		}
	}
	nodes := []Node{{ID: 17, GroupID: 7, CapacityMbps: 10}}
	h := scheduleHistory{}
	v := h.view(now, nodes, current, readings)
	k := exitKey{7, 17}
	load := v.exits[k]
	if load.Active != 6 || load.RateBPS != 6*bytesPerMbps || load.AvailableMbps != 4 || load.State != "healthy" || len(load.paths) != 2 || load.Samples != 1 {
		t.Fatal(load)
	}
	a, ttl := v.hints(1, current[1], now)
	b, _ := v.hints(2, current[2], now)
	if ttl != 13 || len(a) != 1 || len(b) != 1 || a[0].OtherBPS != 4*bytesPerMbps || a[0].OtherActive != 4 || a[0].Sources != 2 || b[0].OtherActive != 2 || b[0].OtherBPS != 2*bytesPerMbps || a[0].RiskPct != 70 || b[0].RiskPct != 0 {
		t.Fatal(a, b, ttl)
	}
	if stale, lifetime := v.hints(1, current[1], now.Add(13*time.Second)); len(stale) != 0 || lifetime != 0 {
		t.Fatal(stale, lifetime)
	}
	if rows, _ := v.hints(3, current[3], now); len(rows) != 0 {
		t.Fatal("stale source got hints")
	}
	revoked := newRouteLive(&syncReq{RouteReport: true, GlobalCapable: true}, &syncResp{})
	if rows, _ := v.hints(1, revoked, now); len(rows) != 0 {
		t.Fatal("hints after route revocation")
	}
	cut := *current[1]
	cut.truncated = true
	if rows, _ := v.hints(1, &cut, now); len(rows) > 0 {
		t.Fatal("sent aggregate to truncated source")
	}
	nodes = append(nodes, Node{ID: 1, LastSeen: now})
	current[1] = &cut
	if len(h.view(now, nodes, current, readings).exits) != 0 {
		t.Fatal("partial pressure reported to other sources")
	}
	// 新一轮修改不得改写已下发的快照。
	h.view(now.Add(time.Hour), nodes, current, readings)
	if len(h) != 0 || load.Trend[0].RateBPS != 6*bytesPerMbps {
		t.Fatal("window expiry or mutation")
	}
}

func TestSchedulingForecastAndEstimation(t *testing.T) {
	for _, c := range []struct {
		rates []ratePoint
		want  int64
		ready bool
	}{
		{[]ratePoint{{5, 50}, {10, 60}}, 0, false},
		{[]ratePoint{{0, 10}, {5, 15}, {15, 25}}, 0, false},
		{[]ratePoint{{0, 20}, {5, 20}, {10, 40}}, 0, true},
		{[]ratePoint{{0, 20}, {5, 40}, {10, 39}}, 0, true},
		{[]ratePoint{{0, 20}, {5, 40}, {10, 55}}, 30, true},
	} {
		if got, ok := forecast(c.rates); got != c.want || ok != c.ready {
			t.Fatal(c, got, ok)
		}
	}
	e := exitLoad{CapacityMbps: 100, EstimatedMbps: 900, RateBPS: 55 * bytesPerMbps, ReserveBPS: 30 * bytesPerMbps}
	e.classify()
	if e.State != "warning" || e.AvailableMbps != 15 {
		t.Fatal(e)
	}
	e.RateBPS = 90 * bytesPerMbps
	e.classify()
	if e.State != "congested" || e.AvailableMbps != 0 {
		t.Fatal(e)
	}
	e.CapacityMbps = 0
	e.classify()
	if e.State != "healthy" || e.AvailableMbps != 780 {
		t.Fatal(e)
	}
	e.EstimatedMbps = 0
	e.classify()
	if e.State != "unknown" || e.AvailableMbps != -1 {
		t.Fatal(e)
	}
	rates := make([]ratePoint, 100)
	for i := range 20 {
		rates[i] = ratePoint{int64(i) * 5, 40 * bytesPerMbps}
	}
	rates[0].RateBPS = 40000 * bytesPerMbps
	if passiveCapacity(rates[:5]) != 0 || passiveCapacity(rates[20:]) != 0 || passiveCapacity(rates) != 50 {
		t.Fatal("short samples, idle or isolated spike")
	}
}

func TestSchedulingWarmupFromRealHistory(t *testing.T) {
	sampleDB(t)
	now := time.Now().Truncate(5 * time.Second)
	var m monitor
	key := HistoryStream{SourceID: 4, GroupID: 6, TargetID: 8, Transport: "tcp"}
	alt := key
	alt.SourceID = 5
	v := monitorValue{state: "healthy"}
	v.put(4, 2*bytesPerMbps)
	v.put(5, 5)
	v.put(6, 90)
	for i := range 6 {
		if err := m.save(db, now.Unix()-int64(5*(i+1)), map[HistoryStream]monitorValue{key: v, alt: v}); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.save(db, now.Unix()-scheduleWindow, map[HistoryStream]monitorValue{key: v}); err != nil {
		t.Fatal(err)
	}
	h := scheduleHistory{}
	if err := h.restore(db, now); err != nil {
		t.Fatal(err)
	}
	k := exitKey{6, 8}
	s := h[k]
	if s == nil || len(s.rates) != 6 || len(s.risks[4]) != 6 || passiveCapacity(s.rates) != 5 {
		t.Fatalf("unexpected history %v", s)
	}
	if len(h.view(now, nil, nil, nil).exits) > 0 {
		t.Fatal("history was mistaken for live traffic")
	}
	v.put(6, 100)
	next := h.view(now, []Node{{ID: 8, GroupID: 6}}, map[uint]*routeLive{4: {updated: now}}, map[HistoryStream]monitorValue{key: v})
	e := next.exits[k]
	if e.EstimatedMbps != 5 || e.Samples != 7 || e.paths[4].RiskPct != 8.57 || len(e.Trend) != 7 {
		t.Fatal(e)
	}
	if err := db.Create(&HistoryPoint{StreamID: m.streams[key], Span: 5, At: now.Unix() - 100, Data: "{"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := (scheduleHistory{}).restore(db, now); err != nil {
		t.Fatal("corrupt row interrupted startup", err)
	}
}

func TestGlobalCompatibilityLogAndPermissions(t *testing.T) {
	u := sampleDB(t)
	now := time.Now()
	group := DeviceGroup{ID: 2, Type: GroupOut, Name: "shared", Token: "out", TunnelKey: "not-visible", TunnelProto: "tls_simple", Config: `{"schedule":"global"}`}
	rule := Rule{ID: 9, UserID: u.ID, InGroupID: 1, OutGroupID: 2, ListenPort: 13011, Targets: "private.example:80"}
	if err := db.Create(&group).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&rule).Error; err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"x", "y"} {
		syncNodeForTest(t, "out", syncReq{UID: name, Name: name, PortReport: true, TLSPort: 445, Advertise: name + ".example"}, 200)
	}
	requestIn := syncReq{UID: "in", Name: "A", RouteReport: true}
	if old := syncNodeForTest(t, "fixture", requestIn, 200); old.Rules[0].Out.Schedule != "smart" || old.GlobalTTL != 0 {
		t.Fatal(old)
	}
	requestIn.GlobalCapable = true
	requestIn.Routes = []routeMetric{{GroupID: 2, NodeID: 1, Transport: "tcp", State: "healthy", Score: 98, RateBPS: 100, Active: 2}, {GroupID: 2, NodeID: 2, Transport: "tcp", State: "healthy", Score: 100}}
	resp := syncNodeForTest(t, "fixture", requestIn, 200)
	if resp.Rules[0].Out.Schedule != "global" || !slices.Equal(resp.Rules[0].Out.NodeIDs, []uint{1, 2}) {
		t.Fatal(resp)
	}
	previous := scheduleSnapshot.Load()
	t.Cleanup(func() { scheduleSnapshot.Store(previous) })
	m := monitor{scheduling: scheduleHistory{}}
	if err := m.collect(db, time.Now()); err != nil {
		t.Fatal(err)
	}
	refreshed := syncNodeForTest(t, "fixture", requestIn, 200)
	if len(refreshed.Global) != 2 || refreshed.GlobalTTL < 1 || refreshed.Global[0].OtherActive != 0 {
		t.Fatal(refreshed)
	}
	l := getLive(3).Routes
	d := routeDecision{ID: "start-1", At: now.Unix(), RuleID: 9, GroupID: 2, NodeID: 1, AlternateID: 2, Candidates: 2, Transport: "tcp", Mode: "global", Reason: "cost", Sources: 1, Cost: 1e-9, AlternateCost: 2e-9, Weight: 1, AlternateWeight: 2}
	if !d.valid(l, now) {
		t.Fatal("valid decision rejected")
	}
	for _, change := range []func(*routeDecision){
		func(d *routeDecision) { d.ID = "ip:injected" }, func(d *routeDecision) { d.At += 100 },
		func(d *routeDecision) { d.At -= 90000 }, func(d *routeDecision) { d.RuleID++ },
		func(d *routeDecision) { d.GroupID++ }, func(d *routeDecision) { d.NodeID = 10 },
		func(d *routeDecision) { d.AlternateID = 25 }, func(d *routeDecision) { d.Backup = true },
		func(d *routeDecision) { d.Reason = "override" }, func(d *routeDecision) { d.Cost = math.NaN() },
		func(d *routeDecision) { d.Transport = "udp" }, func(d *routeDecision) { d.RiskPct = -1 },
		func(d *routeDecision) { d.LocalBPS = -1 }, func(d *routeDecision) { d.AlternateCapacityMbps = -1 },
	} {
		bad := d
		change(&bad)
		if bad.valid(l, now) {
			t.Fatal("invalid decision accepted", bad)
		}
	}
	for range 2 {
		var j decisionJournal
		j.accept(3, l, []routeDecision{d, d}, now)
		if len(j.pending) != 1 {
			t.Fatal("duplicate report in queue")
		}
		if err := j.flush(db); err != nil {
			t.Fatal(err)
		}
	}
	monitorGET(t, u, handleAdminScheduling, "", 403)
	u.Admin = true
	fetch := func() (int, int) {
		data := monitorGET(t, u, handleAdminScheduling, "", 200)
		var res struct {
			Exits     []scheduleExit
			Decisions []decisionRow
		}
		if json.Unmarshal([]byte(data), &res) != nil || strings.Contains(data, "not-visible") || strings.Contains(data, ".example") {
			t.Fatal(data)
		}
		return len(res.Exits), len(res.Decisions)
	}
	if ex, ds := fetch(); ex != 2 || ds != 1 {
		t.Fatal(ex, ds)
	}
	if err := db.Model(&group).Update("hide_in_status", 2).Error; err != nil {
		t.Fatal(err)
	}
	if ex, ds := fetch(); ex != 0 || ds != 0 {
		t.Fatal("hidden", ex, ds)
	}
	var j decisionJournal
	for i := range decisionLimit + 5 {
		d.ID = fmt.Sprintf("test-%d", i)
		j.accept(3, l, []routeDecision{d}, now)
	}
	if len(j.pending) != decisionLimit {
		t.Fatal("queue unbounded")
	}
	if err := j.flush(db); err != nil {
		t.Fatal(err)
	}
	var total int64
	if err := db.Model(&ScheduleDecision{}).Count(&total).Error; err != nil || total != decisionLimit {
		t.Fatal(total, err)
	}
}
