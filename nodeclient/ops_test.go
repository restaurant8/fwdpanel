package main

import (
	"bytes"
	"encoding/json"
	"math"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func opsHint(group, node uint, tcp, udp int) globalHint {
	return globalHint{GroupID: group, NodeID: node, Sources: 1,
		OpsTCPPct: tcp, OpsUDPPct: udp, OpsRampSec: 60, OpsFloorPct: 20}
}

func TestOpsWeightsAndWire(t *testing.T) {
	o, _ := globalFixture(t)
	o.Weights = []int{2, 1}
	watchEgress([]ruleCfg{{Out: o, Proto: "both"}})
	msg := []byte(`{"t":"global","global_ttl":15,"global":[
		{"group_id":7,"node_id":12,"sources":1,"ops_tcp_pct":20,"ops_udp_pct":80,"ops_ramp_sec":60,"ops_floor_pct":20},
		{"group_id":7,"node_id":13,"sources":1,"ops_tcp_pct":70,"ops_udp_pct":15,"ops_ramp_sec":60,"ops_floor_pct":10}]}`)
	var body syncResp
	var push ctlMsg
	if json.Unmarshal(msg, &body) != nil || json.Unmarshal(msg, &push) != nil || !slices.Equal(body.Global, push.Global) {
		t.Fatal("HTTP and WS use different hints")
	}
	new(control).handle(push)
	a, ok := pickEgress(o, nil)
	if !ok {
		t.Fatal("no TCP reservation")
	}
	tcp := a.decision
	if tcp.NodeID != 13 || tcp.OpsPct != 70 || tcp.Weight != 1 || tcp.AlternateID != 12 ||
		tcp.AlternateOpsPct != 20 || tcp.AlternateWeight != 2 ||
		math.Abs(tcp.Cost-4.0/(0.7*4*125000)) > 1e-15 || math.Abs(tcp.AlternateCost-4.0/(0.4*6*125000)) > 1e-15 {
		t.Fatal("TCP cost must use fractional weights", tcp)
	}
	if d := inspectChoice(t, o, true); d.NodeID != 12 || d.OpsPct != 80 || d.AlternateOpsPct != 15 || d.Weight != 2 {
		t.Fatal("UDP must use independent weights", d)
	}
	metrics := routeSnapshot()
	for i, pct := range []int{20, 80, 70, 15} {
		if metrics[i].OpsPct != pct || metrics[i].Weight != o.Weights[i/2] {
			t.Fatal("metric not aligned with actual selection", metrics[i])
		}
	}
	expireGlobal() // 完成握手之前过期，记录仍须反映选路时的系数。
	c, peer := net.Pipe()
	a.established(c, 8, false).Close()
	peer.Close()
	d := decisionSnapshot()
	if len(d) != 1 || d[0].OpsPct != 70 || d[0].AlternateOpsPct != 20 {
		t.Fatal("lost decision snapshot", d)
	}
	raw, err := json.Marshal(syncReq{OpsCapable: true, Routes: metrics, Decisions: d})
	if err != nil || !bytes.Contains(raw, []byte(`"ops_capable":true`)) ||
		!bytes.Contains(raw, []byte(`"ops_pct":70`)) || !bytes.Contains(raw, []byte(`"alternate_ops_pct":20`)) {
		t.Fatal("missing ops fields", err, string(raw))
	}
	if d := inspectChoice(t, o, false); d.Reason != "expired" || d.NodeID != 12 ||
		d.OpsPct != 0 || d.AlternateOpsPct != 0 || routeSnapshot()[0].OpsPct != 0 {
		t.Fatal("stale weights survived local fallback", d)
	}
}

func TestOpsValidationAndCompatibility(t *testing.T) {
	o, old := globalFixture(t)
	h := opsHint(7, 12, 1, 0)
	for _, b := range [][4]int{
		{-1, 0, 10, 10}, {101, 0, 10, 10}, {0, -1, 10, 10}, {0, 101, 10, 10},
		{1, 0, 9, 10}, {100, 0, 1801, 10}, {1, 1, 10, 0}, {1, 1, 10, 91},
	} {
		bad := opsHint(7, 13, b[0], b[1])
		bad.OpsRampSec, bad.OpsFloorPct = b[2], b[3]
		setGlobal([]globalHint{h, bad}, 15)
		if d := inspectChoice(t, o, false); d.Mode != "local" || d.NodeID != 12 || d.OpsPct != 0 || routeSnapshot()[0].OpsPct != 0 {
			t.Fatalf("invalid hint %v leaked into group %+v", b, d)
		}
	}
	b := opsHint(7, 13, 100, 0)
	h.OpsRampSec, h.OpsFloorPct, b.OpsRampSec, b.OpsFloorPct = 10, 1, 1800, 90
	setGlobal([]globalHint{h, b}, 15)
	if d := inspectChoice(t, o, false); d.NodeID != 13 || d.AlternateOpsPct != 1 || d.OpsPct != 100 {
		t.Fatal("legal boundary rejected", d)
	}
	if d := inspectChoice(t, o, true); d.NodeID != 12 || d.OpsPct != 0 || d.AlternateOpsPct != 0 || d.Mode != "global" {
		t.Fatal("zero should disable ops only on this transport", d)
	}
	cfg := *o
	cfg.Schedule = "smart"
	watchEgress([]ruleCfg{{Out: &cfg, Proto: "both"}})
	a, ok := pickEgress(&cfg, nil)
	if !ok || a.r.id.node != 12 || a.decision != nil || routeSnapshot()[0].OpsPct != 0 {
		t.Fatal("local strategy changed")
	}
	a.discard()
	watchEgress([]ruleCfg{{Out: o, Proto: "both"}})
	setGlobal(old, 15)
	if d := inspectChoice(t, o, false); d.NodeID != 12 || d.OpsPct != 0 || d.Mode != "global" {
		t.Fatal("old panel incompatible", d)
	}
}

func TestOpsBreakerRamp(t *testing.T) {
	o, _ := globalFixture(t)
	o.MaxFail = 1
	now := time.Now()
	r := orderedRoutes[0]
	hints := []globalHint{opsHint(7, 12, 100, 100), opsHint(7, 13, 100, 100)}
	setGlobal(hints, 15)
	late, _ := pickEgress(o, nil)
	r.result(now, false)
	late.finish(nil, true)
	if m := routeSnapshot()[0]; m.State != "down" || m.OpsPct != 20 {
		t.Fatal("late handshake must not recover breaker", m)
	}
	r.result(r.state.retryAt, true)
	if m := routeSnapshot()[0]; m.State != "recovering" || m.OpsPct != 20 {
		t.Fatal("missing half-open confirmation", m)
	}
	r.result(r.state.retryAt, true)
	start := r.state.lastGood
	if m := routeSnapshot(); m[0].State != "healthy" || m[0].OpsPct != 20 || m[1].OpsPct != 100 {
		t.Fatal("premature full weight or sibling affected", m)
	}
	if d := inspectChoice(t, o, false); d.NodeID != 13 || d.AlternateOpsPct != 20 {
		t.Fatal("local ramp did not affect selection", d)
	}
	watchEgress([]ruleCfg{{Out: o, Proto: "both"}})
	r = orderedRoutes[0]
	for _, v := range [][3]int{{15, 100, 40}, {30, 45, 45}, {30, 100, 60}, {59, 100, 98}, {60, 80, 80}, {60, 100, 100}} {
		r.result(start.Add(time.Duration(v[0])*time.Second), true)
		hints[0].OpsTCPPct = v[1]
		setGlobal(hints, 15)
		if m := routeSnapshot()[0]; m.OpsPct != v[2] {
			t.Fatalf("elapsed, panel, expected %v got %+v", v, m)
		}
	}
	if d := inspectChoice(t, o, false); d.NodeID != 12 || d.OpsPct != 100 {
		t.Fatal("route never regained its weight", d)
	}
	r.result(start.Add(time.Minute), false)
	r.result(r.state.retryAt, true)
	r.result(r.state.retryAt, true)
	if m := routeSnapshot()[0]; m.OpsPct != 20 {
		t.Fatal("relapse did not reset ramp", m)
	}
}

func TestOpsContinuousHealthAndDisable(t *testing.T) {
	o, _ := globalFixture(t)
	o.MaxFail = 2
	hints := []globalHint{opsHint(7, 12, 100, 100), opsHint(7, 13, 100, 100)}
	setGlobal(hints, 15)
	r := orderedRoutes[0]
	start := time.Now()
	r.result(start, false)
	r.result(start, false)
	r.result(r.state.retryAt, true)
	r.result(r.state.retryAt, true)
	check := func(want int) {
		t.Helper()
		if got := routeSnapshot()[0].OpsPct; got != want {
			t.Fatalf("expected %d%%, got %d%%", want, got)
		}
	}
	r.result(r.state.lastGood.Add(15*time.Second), true)
	check(40)
	// 断档不折算为健康时长。一次失败也需退回起点，但不改变熔断阈值。
	r.result(r.state.lastGood.Add(measurementTTL+time.Second), true)
	check(40)
	r.result(r.state.lastGood.Add(time.Second), false)
	check(20)
	if m := routeSnapshot()[0]; m.State != "degraded" {
		t.Fatal("recovery changed circuit threshold", m)
	}
	r.result(r.state.lastGood.Add(10*time.Second), true)
	check(20)
	r.result(r.state.lastGood.Add(30*time.Second), true)
	check(60)
	expireGlobal()
	check(0)
	setGlobal(hints[:1], 15)
	check(0)
	setGlobal(hints, 15)
	check(60)
	// 关停期间没有业务，也不能在重新开启时复用旧进度。
	hints[0].OpsTCPPct = 0
	setGlobal(hints, 15)
	hints[0].OpsTCPPct = 100
	setGlobal(hints, 15)
	check(100)

	// 面板始终满权重，本机达到恢复时长时无需等到下一次选路才清除回切状态。
	start = time.Now()
	r.result(start.Add(-66*time.Second), false)
	r.result(start.Add(-66*time.Second), false)
	r.result(r.state.retryAt, true)
	r.result(r.state.retryAt, true)
	r.result(start.Add(-30*time.Second), true)
	r.result(start, true)
	if r.state.recovery.active {
		t.Fatal("local failback completion was delayed until next request")
	}
}

func TestOpsFailbackOrder(t *testing.T) {
	o, _ := globalFixture(t)
	o.MaxFail = 1
	spare := &outCfg{GroupID: 8, Key: "spare", NodeIDs: []uint{14}, Addrs: []string{"127.0.0.1:1042"}}
	tail := &outCfg{GroupID: 9, Key: "last"}
	o.Fallback, spare.Fallback = spare, tail
	rules := []ruleCfg{{Out: o, Proto: "both"}}
	watchEgress(rules)
	hints := []globalHint{opsHint(7, 12, 20, 100), opsHint(7, 13, 60, 100)}
	setGlobal(hints, 15)
	a, b, backup := orderedRoutes[0], orderedRoutes[2], orderedRoutes[4]
	backup.result(time.Now(), true)
	expect := func(first, second *outCfg) {
		t.Helper()
		got := slices.Collect(dialGroups(o, false))
		if !slices.Equal(got, []*outCfg{first, second, tail}) {
			t.Fatalf("wrong failback order %p, %p, %p, got %p", first, second, tail, got)
		}
	}
	recoverRoute := func(r *route) {
		r.result(time.Now(), false)
		r.result(r.state.retryAt, true)
		r.result(r.state.retryAt, true)
	}
	expect(o, spare) // 仅面板拥塞，不改变主备顺序。
	recoverRoute(a)
	expect(o, spare) // 还有无需回切的可用主线路。
	b.result(time.Now(), false)
	b.state.retryAt = time.Now().Add(-time.Second)
	expect(o, spare)
	trial, ok := pickEgress(o, nil)
	if !ok || !trial.trial || trial.r != b || trial.decision.OpsPct != 20 {
		t.Fatal("passive trial was bypassed")
	}
	if other, ok := pickEgress(o, nil); !ok || other.r != a {
		t.Fatal("second half-open trial was admitted")
	} else {
		other.discard()
	}
	trial.finish(nil, false)
	backup.state.lastGood = time.Now().Add(-measurementTTL)
	expect(o, spare) // 备用健康信息过期。
	backup.result(time.Now(), true)
	expireGlobal()
	expect(o, spare)
	setGlobal(hints[:1], 15)
	expect(o, spare)
	setGlobal(hints, 15)
	for range 4 {
		expect(spare, o)
		watchEgress(rules) // 规则同步不丢失累计份额。
	}
	expect(o, spare)
	// 两条主线都在回切，采用进度最快的一条。检查并发下的确定性份额。
	recoverRoute(b)
	b.result(b.state.lastGood.Add(30*time.Second), true)
	var primary atomic.Int64
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			for group := range dialGroups(o, false) {
				if group == o {
					primary.Add(1)
				}
				break
			}
		})
	}
	for range 10 {
		watchEgress(rules)
		setGlobal(hints, 15)
	}
	wg.Wait()
	if primary.Load() != 60 {
		t.Fatal("wrong concurrent share", primary.Load())
	}
	b.result(b.state.lastGood.Add(30*time.Second), true)
	expect(spare, o) // 本机已满，面板仍限制 60%。
	hints[1].OpsTCPPct = 100
	setGlobal(hints, 15)
	hints[1].OpsTCPPct = 10
	setGlobal(hints, 15)
	expect(o, spare) // 两轮快照之间没有业务，回切完成后的降权也不再跨组。
}

func TestOpsLiveFailback(t *testing.T) {
	o, _ := globalFixture(t)
	tcpTarget, opens := echoTCP(t)
	udpTarget, packets := countedDatagramEcho(t)
	targets := []string{tcpTarget, udpTarget}
	main := localEgress(t, "direct", o.Key, targets, true)
	backup := localEgress(t, "direct", "spare", targets, true)
	spare := &outCfg{
		Proto: "direct", Key: "spare", GroupID: 8, NodeIDs: []uint{14}, MaxFail: 1, Schedule: "global",
		Addrs: []string{backup.listeners["direct"].Addr().String()}, UDPAddrs: []string{backup.udp.Addr().String()},
	}
	o.NodeIDs, o.MaxFail, o.Mux, o.Fallback = []uint{12}, 1, true, spare
	o.Addrs, o.UDPAddrs = []string{main.listeners["direct"].Addr().String()}, []string{main.udp.Addr().String()}
	initRoutes(t, true, ruleCfg{Out: o, Proto: "both"})
	hints := []globalHint{opsHint(7, 12, 100, 100), opsHint(8, 14, 100, 100), opsHint(8, 15, 100, 100)}
	hints[0].OpsRampSec = 1800 // 前 22 秒都处于 20% 刻度，避免断言依赖机器处理速度。
	setGlobal(hints, 15)
	for _, job := range pendingChecks(time.Now()) {
		job.run()
	}
	tcp, udp := orderedRoutes[0], orderedRoutes[1]
	var assignments int
	check := func(transport string, standby bool, pct int) {
		t.Helper()
		assignments++
		rows := decisionSnapshot()
		if len(rows) != assignments {
			t.Fatalf("expected %d actual assignments, got %d", assignments, len(rows))
		}
		d := rows[len(rows)-1]
		if d.Transport != transport || d.Backup != standby || d.OpsPct != pct || d.Mode != "global" ||
			standby && d.NodeID != 14 || !standby && d.NodeID != 12 {
			t.Fatalf("unexpected dispatch %d: %+v", assignments, d)
		}
	}
	open := func(standby bool, pct int) net.Conn {
		t.Helper()
		c, err := dialTunnel(o, tunnelHello{Rule: 1, Net: "tcp", Target: tcpTarget})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		roundTripTunnel(t, c, []byte("tcp echo"))
		check("tcp", standby, pct)
		return c
	}
	long := open(false, 100)
	main.selected.Store("") // 拒接新的隧道，原有 MUX 仍能传输。
	forceCheck(t, tcp)
	open(true, 100).Close()
	openUDPPath(t, o, udpTarget, false).Close()
	check("udp", false, 100)
	main.selected.Store("direct")
	forceCheck(t, tcp)
	open(true, 100).Close()
	forceCheck(t, tcp)
	for range 4 {
		open(true, 100).Close()
	}
	open(false, 20).Close()
	backup.selected.Store("") // 原本应优先试备用，握手失败后立即返回主组。
	open(false, 20).Close()
	if m := routeSnapshot(); m[2].State != "down" || m[2].Selected != 6 || m[0].Selected != 3 || m[0].Active != 1 || opens.Load() != 9 {
		t.Fatal("wrong TCP failback, retry or probe accounting", m, opens.Load())
	}
	roundTripTunnel(t, long, []byte("old MUX stream is still live"))
	long.Close()

	// 注入一次被动失败。真实 DTLS 探测、握手和数据报转发均走回环。
	lease, ok := reserveRoute(o, nil, true)
	if !ok {
		t.Fatal("missing UDP route")
	}
	lease.finish(nil, false)
	openUDPPath(t, o, udpTarget, false).Close()
	check("udp", true, 100)
	forceCheck(t, udp)
	forceCheck(t, udp)
	// 备用组的优先候选不回包，第二台胜出。竞速不能重复投递或消耗两份回切额度。
	silent, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	raced, pair := *o, *spare
	raced.Fallback = &pair
	pair.Addrs = []string{spare.Addrs[0], ""}
	pair.UDPAddrs = []string{spare.UDPAddrs[0], silent.LocalAddr().String()}
	pair.NodeIDs, pair.CapacityMbps = []uint{14, 15}, []int{1, 10000}
	watchEgress([]ruleCfg{{Out: &raced, Proto: "both"}})
	openUDPPath(t, &raced, udpTarget, false).Close()
	check("udp", true, 100)
	silent.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, _, err := silent.ReadFrom(make([]byte, 2048)); err != nil {
		t.Fatal("second DTLS handshake did not race", err)
	}
	watchEgress([]ruleCfg{{Out: o, Proto: "both"}})
	for range 3 {
		openUDPPath(t, o, udpTarget, false).Close()
		check("udp", true, 100)
	}
	openUDPPath(t, o, udpTarget, false).Close()
	check("udp", false, 20)
	if m := routeSnapshot(); m[1].Selected != 2 || m[3].Selected != 5 || m[1].Active+m[3].Active != 0 || packets.Load() != 7 {
		t.Fatal("wrong UDP failback or duplicated payload", m, packets.Load())
	}
}
