package main

import (
	"bytes"
	"encoding/json"
	"math"
	"net"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"
)

func globalFixture(t *testing.T) (*outCfg, []globalHint) {
	t.Helper()
	reset := func() {
		setGlobal(nil, 0)
		healthMu.Lock()
		recentDecisions = decisionRing{}
		healthMu.Unlock()
	}
	reset()
	t.Cleanup(reset)
	o := sampleOut()
	o.Schedule, o.CapacityMbps = "global", []int{6, 4}
	initRoutes(t, false, ruleCfg{Out: o, Proto: "both"})
	return o, []globalHint{
		{GroupID: 7, NodeID: 12, Sources: 2},
		{GroupID: 7, NodeID: 13, Sources: 2},
	}
}

func inspectChoice(t *testing.T, o *outCfg, udp bool) routeDecision {
	t.Helper()
	a, ok := reserveRoute(o, nil, udp)
	if !ok || a.decision == nil {
		t.Fatal("expected global policy reservation")
	}
	a.discard()
	return *a.decision
}

func TestGlobalPressureAndCapacity(t *testing.T) {
	o, hints := globalFixture(t)
	check := func(node uint, capacity float64) {
		t.Helper()
		setGlobal(hints, 15)
		for _, udp := range []bool{false, true} {
			d := inspectChoice(t, o, udp)
			if d.Mode != "global" || d.Reason != "cost" || d.Candidates != 2 || d.NodeID != node ||
				d.AlternateID != 25-node || d.Cost >= d.AlternateCost || d.CapacityMbps != capacity {
				t.Fatalf("expected node %d, capacity %v, got %+v", node, capacity, d)
			}
		}
	}
	hints[0].EstimatedMbps, hints[1].EstimatedMbps = 1, 2000
	check(12, 6) // 人工标定优先于估算
	hints[0].OtherBPS = 3 * 125000
	check(13, 4)
	hints[0].OtherBPS, hints[0].OtherActive = 0, 1
	check(13, 4)
	hints[0].OtherActive, hints[0].ReserveBPS = 0, 3*125000
	check(13, 4)
	hints[0].ReserveBPS, hints[0].RiskPct = 0, 60
	check(13, 4)
	hints[0].RiskPct = 0
	orderedRoutes[1].state.rate = 3 * 125000
	check(13, 4) // 同节点 UDP 的业务压力也会影响 TCP
	orderedRoutes[1].state.rate = 0
	orderedRoutes[0].state.active.Store(1)
	check(13, 4)
	orderedRoutes[0].state.active.Store(0)
	o.CapacityMbps, o.Weights = nil, []int{1, 2}
	watchEgress([]ruleCfg{{Out: o, Proto: "both"}})
	hints[0].EstimatedMbps, hints[1].EstimatedMbps = 6.75, 4.25
	check(13, 4.25) // 容量较小但权重较高
	hints[1].EstimatedMbps = 0
	check(13, 6.75) // 未知时沿用同组最低有效值
	hints[0].EstimatedMbps = 0
	check(13, 0)
	hints[1].ReserveBPS = 2 * 125000
	check(12, 0) // 全部未知时按负载选择
	if len(decisionSnapshot()) != 0 {
		t.Fatal("discarded reservations must not be uploaded")
	}
}

func TestGlobalValidityAndLocalFallback(t *testing.T) {
	o, hints := globalFixture(t)
	hints[0].OtherBPS = 10 * 125000
	expectLocal := func(reason string) {
		t.Helper()
		d := inspectChoice(t, o, false)
		if d.Mode != "local" || d.NodeID != 12 || d.Reason != reason || d.Sources != 0 ||
			d.OtherBPS != 0 || d.OtherActive != 0 || d.ReserveBPS != 0 || d.RiskPct != 0 ||
			d.Cost != 4.0/(6*125000) || routeSnapshot()[0].Schedule != "global" {
			t.Fatalf("expected unchanged local smart score, got %+v", d)
		}
	}
	expectLocal("missing")
	start := time.Now()
	c := new(control)
	c.handle(ctlMsg{T: "global", Global: hints, GlobalTTL: math.MaxInt})
	if d := inspectChoice(t, o, false); d.Mode != "global" || d.NodeID != 13 {
		t.Fatal("control hint was ignored", d)
	}
	expires := panelHints.expires
	if expires.Before(start.Add(15*time.Second)) || expires.After(time.Now().Add(15*time.Second)) {
		t.Fatal("unexpected TTL", expires.Sub(start))
	}
	if _, reason := hintsForGroup(o, o.Addrs, expires.Add(-time.Nanosecond)); reason != "" {
		t.Fatal("premature fallback")
	}
	if _, reason := hintsForGroup(o, o.Addrs, expires); reason != "expired" {
		t.Fatal("stale pressure accepted")
	}
	expireGlobal()
	expectLocal("expired")
	setGlobal(hints, 5)
	c.handle(ctlMsg{T: "global"}) // 空推送撤销旧值
	expectLocal("missing")
	setGlobal(hints, 5)
	setGlobal(nil, 10)
	expectLocal("missing")
	setGlobal(hints, 0)
	expectLocal("missing")
	setGlobal(hints[:1], 5)
	expectLocal("missing")
	setGlobal(append(slices.Clone(hints), hints[0]), 5)
	expectLocal("missing")
	for _, bad := range []globalHint{
		{GroupID: 8, NodeID: 13, Sources: 1},
		{GroupID: 7, NodeID: 13},
		{GroupID: 7, NodeID: 13, Sources: 2, OtherActive: -1},
		{GroupID: 7, NodeID: 13, Sources: 2, OtherActive: 2_000_000_001},
		{GroupID: 7, NodeID: 13, Sources: 2, RiskPct: math.NaN()},
		{GroupID: 7, NodeID: 13, Sources: 2, RiskPct: 101},
		{GroupID: 7, NodeID: 13, Sources: 2, EstimatedMbps: -1},
		{GroupID: 7, NodeID: 13, Sources: 2, ReserveBPS: -1},
	} {
		setGlobal([]globalHint{hints[0], bad}, 5)
		expectLocal("missing")
	}
	setGlobal(hints, 5)
	cfg := *o
	cfg.Schedule = "smart"
	a, ok := pickEgress(&cfg, nil)
	if !ok || a.r.id.node != 12 || a.decision != nil {
		t.Fatal("opt-in policy affected local smart")
	}
	a.discard()
}

func TestGlobalDecisionSnapshot(t *testing.T) {
	o, hints := globalFixture(t)
	o.CapacityMbps, o.Weights = []int{100, 0}, []int{2, 3}
	watchEgress([]ruleCfg{{Out: o, Proto: "both"}})
	now := time.Now()
	for i, r := range orderedRoutes {
		r.state.active.Store(int64(i + 1))
		r.state.rate = float64(111 * (i + 1))
		r.state.lastSample = now
	}
	for i, ms := range []int{10, 40} {
		r := orderedRoutes[2*i]
		r.state.recordProbe(now, time.Duration(ms)*time.Millisecond, true)
		r.result(now, true)
	}
	hints[0].OtherBPS, hints[0].OtherActive, hints[0].ReserveBPS, hints[0].RiskPct = 333, 3, 230, 20
	hints[1].OtherBPS, hints[1].OtherActive, hints[1].ReserveBPS, hints[1].RiskPct = 666, 6, 500, 70
	hints[1].EstimatedMbps = 10.5
	setGlobal(hints, 5)
	a, ok := pickEgress(o, nil)
	if !ok || len(decisionSnapshot()) != 0 {
		t.Fatal("decision published before success")
	}
	// 握手期间面板撤销快照、下一个会话也已预留，仍须保留选路当时的数值。
	setGlobal(nil, 0)
	orderedRoutes[3].state.active.Add(1)
	c, p := net.Pipe()
	a.established(c, 42, true).Close()
	p.Close()
	rows := decisionSnapshot()
	if len(rows) != 1 {
		t.Fatal("missing successful decision")
	}
	d := rows[0]
	want := 7.0 / (2 * (100*125000 - 333 - 333 - 230)) * 1.10 * 100 / 98 * 1.20
	if d.RuleID != 42 || !d.Backup || d.NodeID != 12 || d.GroupID != 7 || d.Transport != "tcp" || d.Reason != "cost" ||
		d.LocalBPS != 333 || d.LocalActive != 3 || d.LatencyMS != 10 || d.OtherBPS != 333 || d.OtherActive != 3 ||
		d.ReserveBPS != 230 || d.RiskPct != 20 || d.Sources != 2 || d.CapacityMbps != 100 || d.Weight != 2 ||
		math.Abs(d.Cost-want) > 1e-16 || d.AlternateID != 13 || d.AlternateBPS != 333+444+666 ||
		d.AlternateActive != 13 || d.AlternateReserveBPS != 500 || d.AlternateLatencyMS != 40 ||
		d.AlternateCapacityMbps != 10.5 || d.AlternateRiskPct != 70 || d.AlternateWeight != 3 {
		t.Fatalf("incorrect pre-dial snapshot %+v, expected cost %v", d, want)
	}
	for _, packet := range []any{syncReq{GlobalCapable: true, Decisions: rows}, ctlMsg{T: "routes", Decisions: rows}} {
		b, err := json.Marshal(packet)
		if err != nil || bytes.Contains(b, []byte(o.Key)) || bytes.Contains(b, []byte("127.0.0.1")) ||
			!bytes.Contains(b, []byte(`"decisions":[`)) || !bytes.Contains(b, []byte(`"alternate_bps":1443`)) {
			t.Fatal("invalid or unsafe wire format", err, string(b))
		}
	}
}

func TestGlobalSelectionReasonsAndRing(t *testing.T) {
	o, hints := globalFixture(t)
	o.CapacityMbps = []int{4, 4}
	watchEgress([]ruleCfg{{Out: o, Proto: "both"}})
	setGlobal(hints, 15)
	if d := inspectChoice(t, o, true); d.Reason != "tie" || d.AlternateID == d.NodeID || d.Cost != d.AlternateCost {
		t.Fatal("expected weighted tie", d)
	}
	s := orderedRoutes[0].state
	s.retryAt = time.Now().Add(time.Minute)
	if d := inspectChoice(t, o, false); d.Reason != "only" || d.NodeID != 13 || d.Candidates != 1 ||
		d.AlternateID != 0 || d.AlternateCost != 0 || d.AlternateWeight != 0 {
		t.Fatal("open circuit not excluded", d)
	}
	s.retryAt = time.Now().Add(-time.Second)
	a, _ := pickEgress(o, nil)
	if a.decision.Reason != "trial" || a.decision.NodeID != 12 || inspectChoice(t, o, false).NodeID != 13 {
		t.Fatal("half-open reservation not exclusive")
	}
	a.finish(nil, false)
	a, _ = pickEgress(o, nil)
	a.finish(nil, true)
	if len(decisionSnapshot()) != 0 {
		t.Fatal("failed or denied attempts must not be uploaded")
	}
	expireGlobal()
	for i := 1; i <= 20; i++ {
		a, _ = pickEgress(o, nil)
		c, p := net.Pipe()
		a.established(c, uint(i), false).Close()
		p.Close()
	}
	rows := decisionSnapshot()
	if len(rows) != 16 || !slices.Equal(rows, decisionSnapshot()) {
		t.Fatal("decision ring should be bounded and repeatable")
	}
	seen := map[string]bool{}
	validID := regexp.MustCompile(`^[A-Za-z0-9-]{1,48}$`)
	for i, d := range rows {
		if seen[d.ID] || !validID.MatchString(d.ID) || d.At <= 0 || d.RuleID != uint(i+5) || d.Mode != "local" || d.Reason != "expired" {
			t.Fatal("invalid decision identity or order", d)
		}
		seen[d.ID] = true
	}
}

func TestGlobalConcurrentRefresh(t *testing.T) {
	o, hints := globalFixture(t)
	hints[0].OtherActive = 50
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for range 100 {
				a, ok := reserveRoute(o, nil, i%2 == 0)
				if !ok || a.decision == nil {
					t.Error("missing reservation")
					return
				}
				c, p := net.Pipe()
				a.established(c, 1, false).Close()
				p.Close()
			}
		})
	}
	for range 50 {
		setGlobal(hints, 15)
		watchEgress([]ruleCfg{{Out: o, Proto: "both"}})
		for _, d := range decisionSnapshot() {
			if d.Mode == "global" && (d.NodeID != 13 || d.AlternateActive < 50) || d.Mode == "local" && d.Sources != 0 {
				t.Error("inconsistent hint snapshot", d)
			}
		}
		expireGlobal()
	}
	wg.Wait()
	var total uint64
	for _, r := range routeSnapshot() {
		if r.Active != 0 {
			t.Fatal("leaked reservation", r)
		}
		total += r.Selected
	}
	if total != 400 || len(decisionSnapshot()) != 16 {
		t.Fatal("lost assignments", total)
	}
}

func TestGlobalLivePaths(t *testing.T) {
	o, hints := globalFixture(t)
	tcpTarget, _ := echoTCP(t)
	udpTarget := datagramEcho(t)
	targets := []string{tcpTarget, udpTarget}
	a := localEgress(t, "direct", o.Key, targets, true)
	b := localEgress(t, "direct", o.Key, targets, true)
	silent, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	o.Mux, o.CapacityMbps = true, []int{100, 10}
	o.Addrs = []string{a.listeners["direct"].Addr().String(), b.listeners["direct"].Addr().String()}
	o.UDPAddrs = []string{silent.LocalAddr().String(), b.udp.Addr().String()}
	// 另一条规则用同组作备用，且只支持 TCP 分帧。线路登记时会与主组去重。
	framed := *o
	framed.UDPAddrs = nil
	root := &outCfg{GroupID: 8, Key: "empty", Proto: framed.Proto, Fallback: &framed}
	watchEgress([]ruleCfg{{Out: o, Proto: "both"}, {Out: root, Proto: "udp"}})
	setGlobal(hints, 15)
	forceCheck(t, orderedRoutes[0])
	forceCheck(t, orderedRoutes[2])
	if c, err := dialTunnel(o, tunnelHello{Rule: 1, Net: "tcp", Target: "127.0.0.1:1"}); err == nil {
		c.Close()
		t.Fatal("target should have been denied")
	}
	if len(decisionSnapshot()) != 0 {
		t.Fatal("probe or target denial was recorded")
	}
	open := func() net.Conn {
		t.Helper()
		c, err := dialTunnel(o, tunnelHello{Rule: 1, Net: "tcp", Target: tcpTarget})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		roundTripTunnel(t, c, []byte("new connection"))
		return c
	}
	first := open()
	hints[0].OtherBPS = 200 * 125000
	setGlobal(hints, 15)
	open().Close()
	roundTripTunnel(t, first, []byte("still on original route"))
	hints[0].OtherBPS = 0
	setGlobal(hints, 15)
	openUDPPath(t, o, udpTarget, false).Close()
	silent.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, _, err := silent.ReadFrom(make([]byte, 2048)); err != nil {
		t.Fatal("primary UDP path not tried before the successful second handshake", err)
	}
	openUDPPath(t, root, udpTarget, true).Close()
	rows := decisionSnapshot()
	if len(rows) != 4 || rows[0].NodeID != 12 || rows[1].NodeID != 13 || rows[1].AlternateBPS < 200*125000 ||
		rows[2].NodeID != 13 || rows[2].Transport != "udp" || rows[2].Backup ||
		rows[3].Transport != "tcp" || !rows[3].Backup || rows[3].NodeID != 12 {
		t.Fatalf("wrong winner, transport or backup %+v", rows)
	}
	for _, row := range rows {
		if row.RuleID != 1 || row.GroupID != 7 || row.Mode != "global" {
			t.Fatal("missing route identity", row)
		}
	}
}
