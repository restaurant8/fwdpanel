package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"
)

func initRoutes(t *testing.T, active bool, rules ...ruleCfg) {
	t.Helper()
	previous := env.healthCheck
	watchEgress(nil)
	env.healthCheck = active
	t.Cleanup(func() {
		watchEgress(nil)
		env.healthCheck = previous
	})
	watchEgress(rules)
}

func sampleOut() *outCfg {
	return &outCfg{
		Proto: "direct", Key: "local-fixture", GroupID: 7, NodeIDs: []uint{12, 13},
		Addrs:    []string{"127.0.0.1:2020", "127.0.0.1:2021"},
		UDPAddrs: []string{"127.0.0.1:2020", "127.0.0.1:3021"},
	}
}

func TestRouteWatchScopeAndRetention(t *testing.T) {
	o := sampleOut()
	o.Fallback = &outCfg{GroupID: 4, Key: "backup-fixture", Proto: "tls", Addrs: []string{"127.0.0.1:1091"}}
	rules := []ruleCfg{
		{Out: o, Proto: "tcp"}, {Out: o, Proto: "both"}, {Out: o, Proto: "both"},
		{Out: &outCfg{Key: "reverse", GroupID: 2, Reverse: true, Addrs: []string{"127.0.0.1:1234"}, Fallback: o.Fallback}},
		{Targets: []string{"127.0.0.1:2020", "127.0.0.1:2021"}},
		{Targets: []string{"127.0.0.1:2020", "127.0.0.1:2021"}, LB: "failover", Proto: "udp"},
	}
	initRoutes(t, true, rules...)
	m := routeSnapshot()
	if len(m) != 5 || len(pendingChecks(time.Now())) != 5 || len(healthState) != 0 ||
		!m[0].Backup || m[0].NodeID != 0 || m[0].GroupID != 4 || m[1].Transport != "tcp" || m[2].Transport != "udp" || m[3].NodeID != 13 {
		t.Fatal("unexpected watch scope or order", m)
	}
	b, err := json.Marshal(m)
	if err != nil || bytes.Contains(b, []byte("127.0.0.1")) || bytes.Contains(b, []byte("fixture")) {
		t.Fatal("route report exposed configuration")
	}
	old := orderedRoutes[1].state
	old.recordProbe(time.Now(), time.Millisecond, true)
	changed := *o
	changed.Schedule = "latency"
	changed.Weights = []int{9, 3}
	watchEgress([]ruleCfg{{Out: &changed, Proto: "tcp"}})
	m = routeSnapshot()
	if len(m) != 3 || m[1].Weight != 9 || m[1].Samples != 1 || m[1].Schedule != "latency" ||
		orderedRoutes[1].state != old || orderedRoutes[1].peer != nil {
		t.Fatal("resync discarded healthy state or retained unused UDP", m)
	}
	rotated := changed
	rotated.Key = "rotated"
	watchEgress([]ruleCfg{{Next: &rotated}})
	if orderedRoutes[1].state == old || routeSnapshot()[1].Samples != 0 {
		t.Fatal("different tunnel key inherited observations")
	}
	staleJob := pendingChecks(time.Now())[0]
	watchEgress(nil)
	staleJob.run()
	if len(routes) != 0 || len(pendingChecks(time.Now())) != 0 || staleJob.r.state.samples != 0 {
		t.Fatal("retired route probed or retained")
	}
}

func TestRouteSnapshotLimit(t *testing.T) {
	o := &outCfg{GroupID: 5, Key: "fixture"}
	for i := 0; i < 160; i++ {
		o.Addrs = append(o.Addrs, fmt.Sprintf("127.0.0.1:%d", 10000+i))
		o.NodeIDs = append(o.NodeIDs, uint(160-i))
	}
	initRoutes(t, false, ruleCfg{Out: o})
	m := routeSnapshot()
	if len(m) != 129 || m[0].NodeID != 1 || m[128].NodeID != 129 || len(routes) != 160 {
		t.Fatal("snapshot truncation must not trim the scheduler")
	}
}

func TestRouteWindowEWMAAndRecovery(t *testing.T) {
	now := time.Now()
	s := new(routeState)
	r := &route{state: s, out: &outCfg{MaxFail: 2}}
	if state, score := s.health(now); state != "unknown" || score != 50 {
		t.Fatal(state, score)
	}
	for _, d := range []time.Duration{10 * time.Millisecond, 30 * time.Millisecond} {
		s.recordProbe(now, d, true)
		r.result(now, true)
	}
	if s.latency != 15 || s.jitter != 5 || s.samples != 2 {
		t.Fatal("EWMA", s.latency, s.jitter)
	}
	_, best := s.health(now)
	s.recordProbe(now, 0, false)
	r.result(now, false)
	if state, score := s.health(now); state != "degraded" || score >= best || s.failures != 1 {
		t.Fatal(state, score)
	}
	r.result(now, false) // passive failure does not change window
	if state, score := s.health(now); state != "down" || score != 0 || s.samples != 3 || s.failurePct() != 100.0/3 || s.retryAt.Sub(now) != 5*time.Second {
		t.Fatal(state, score, s.samples, s.failurePct(), s.retryAt)
	}
	for _, delay := range []int{10, 20, 30, 30} {
		now = s.retryAt
		r.result(now, false)
		if s.retryAt.Sub(now) != time.Duration(delay)*time.Second {
			t.Fatalf("retry %v", s.retryAt.Sub(now))
		}
	}
	now = s.retryAt
	r.result(now, true)
	if state, _ := s.health(now); state != "recovering" || s.retryAt.Sub(now) != time.Second {
		t.Fatal(state)
	}
	r.result(s.retryAt, false)
	if state, _ := s.health(now); state != "down" {
		t.Fatal("one success must not recover", state)
	}
	r.result(s.retryAt, true)
	r.result(s.retryAt, true)
	if state, _ := s.health(s.lastGood); state != "healthy" || !s.retryAt.IsZero() || s.backoff != 0 || s.failures != 0 {
		t.Fatal(state)
	}
	now = s.lastGood
	for i := 0; i < checkWindow-1; i++ {
		s.recordProbe(now, 5*time.Millisecond, true)
	}
	if s.samples != 20 || s.failurePct() != 5 || s.latency != 5 || s.jitter != 0 {
		t.Fatal("recent window", s.samples, s.failurePct(), s.latency)
	}
	s.recordProbe(now, time.Millisecond, true)
	if s.failurePct() != 0 {
		t.Fatal("old failure did not expire")
	}
	s.recordLoss(now, 0b0001)
	if s.riskPct(now) != 75 {
		t.Fatal("loss not reflected in risk")
	}
	if a, b := s.delay(now.Add(measurementTTL + 1)); a != 0 || b != 0 || s.riskPct(now.Add(measurementTTL+1)) != 0 {
		t.Fatal("stale measurement retained")
	}
}

func TestRoutePassiveHalfOpen(t *testing.T) {
	o := &outCfg{Key: "fixture", Addrs: []string{"127.0.0.1:2030"}, MaxFail: 1, FailTimeout: 2}
	initRoutes(t, false, ruleCfg{Out: o})
	runHealthCheck() // HEALTH_CHECK=0 must return without starting work
	a, _ := pickEgress(o, nil)
	old, _ := pickEgress(o, nil)
	a.finish(nil, false)
	old.finish(nil, true)
	s := orderedRoutes[0].state
	if _, ok := pickEgress(o, nil); ok || s.retryAt.IsZero() || time.Until(s.retryAt) > 2*time.Second {
		t.Fatal("late handshake cleared open circuit")
	}
	for _, state := range []string{"recovering", "healthy"} {
		s.retryAt = time.Now().Add(-time.Second)
		a, ok := pickEgress(o, nil)
		if !ok || !a.trial {
			t.Fatal("missing half-open trial")
		}
		if _, ok := pickEgress(o, nil); ok {
			t.Fatal("concurrent trial")
		}
		a.finish(nil, true)
		if m := routeSnapshot()[0]; m.State != state || m.Samples != 0 || m.Active != 0 || m.Selected != 0 || m.LastCheck != 0 {
			t.Fatal("passive check counted as a probe", m)
		}
	}
}

func TestRouteSelectors(t *testing.T) {
	o := sampleOut()
	initRoutes(t, true, ruleCfg{Out: o, Proto: "both"})
	a, u, b, v := orderedRoutes[0], orderedRoutes[1], orderedRoutes[2], orderedRoutes[3]
	now := time.Now()
	observe := func(r *route, delay time.Duration) {
		r.state.recordProbe(now, delay, true)
		r.result(now, true)
	}
	choose := func(mode string, udp bool, want *route) {
		t.Helper()
		cfg := *o
		cfg.Schedule = mode
		pick, ok := reserveRoute(&cfg, nil, udp)
		if !ok {
			t.Fatal("no route", mode)
		}
		pick.finish(nil, true)
		if pick.r != want {
			t.Fatalf("mode %s, udp=%v: selected node %d instead of %d", mode, udp, pick.r.id.node, want.id.node)
		}
	}
	observe(a, 10*time.Millisecond)
	observe(b, 90*time.Millisecond)
	choose("latency", false, a)
	choose("latency", true, u) // missing UDP observations use sibling TCP delay
	a.state.lastDelay = now.Add(-measurementTTL - time.Second)
	choose("latency", false, b)
	observe(a, 10*time.Millisecond)
	observe(u, 20*time.Millisecond)
	observe(v, 45*time.Millisecond)
	u.state.recordLoss(now, 1)
	choose("latency", true, v)
	choose("latency", false, a)
	choose("smart", true, v)
	choose("smart", false, a)
	u.state.retryAt = now.Add(time.Minute)
	choose("latency", true, v)
	choose("latency", false, a) // identical port number must not mix transport health
	u.state.retryAt = time.Time{}
	a.state.rate = 10 * 125000
	choose("bandwidth", false, b)
	a.state.rate = 0
	o.CapacityMbps = []int{100, 20}
	watchEgress([]ruleCfg{{Out: o, Proto: "both"}})
	a, u, b = orderedRoutes[0], orderedRoutes[1], orderedRoutes[2]
	choose("bandwidth", false, a)
	u.state.rate = 99 * 125000
	choose("bandwidth", false, b)
	u.state.rate = 0
	a.state.active.Store(10)
	choose("bandwidth", false, b)
	a.state.active.Store(0)
	o.CapacityMbps = []int{0, 100}
	o.Weights = []int{2, 1}
	watchEgress([]ruleCfg{{Out: o, Proto: "both"}})
	choose("bandwidth", false, orderedRoutes[0])
}

func TestRouteWeightedConcurrency(t *testing.T) {
	o := sampleOut()
	o.Weights = []int{1, 3}
	initRoutes(t, false, ruleCfg{Out: o})
	var pending []*reservation
	for i := 0; i < 40; i++ {
		a, ok := pickEgress(o, nil)
		if !ok {
			t.Fatal("missing route")
		}
		pending = append(pending, a)
	}
	if m := routeSnapshot(); m[0].Active != 10 || m[1].Active != 30 || m[0].Schedule != "least_load" {
		t.Fatal("weighted reservations", m)
	}
	for _, a := range pending {
		a.finish(nil, true)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			for range 100 {
				a, ok := pickEgress(o, nil)
				if !ok {
					t.Error("no route")
					return
				}
				c, p := net.Pipe()
				up := a.finish(c, true)
				up.Close()
				up.Close()
				p.Close()
			}
		})
	}
	for range 100 {
		clone := *o
		watchEgress([]ruleCfg{{Out: &clone}})
		for _, m := range routeSnapshot() {
			if m.Active < 0 {
				t.Error("counter underflow")
			}
		}
	}
	wg.Wait()
	if m := routeSnapshot(); m[0].Active+m[1].Active != 0 || m[0].Selected+m[1].Selected != 800 {
		t.Fatal("lost or leaked counts", m)
	}
}
