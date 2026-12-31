package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func localEgress(t *testing.T, proto string, key string, targets []string, udp bool) *egress {
	t.Helper()
	t.Setenv("LOCAL_DEMO", "1")
	prev := ports
	ports = nodePorts{multi: true}
	t.Cleanup(func() { ports = prev })
	e := new(egress)
	t.Cleanup(e.stop)
	if err := e.apply(&syncResp{TunnelProto: proto, TunnelKey: key, EnableUDP: udp, Rules: []ruleCfg{localTestRule(t, targets)}}); err != nil {
		t.Fatal(err)
	}
	return e
}

func loopbackListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func TestProbeTransports(t *testing.T) {
	for _, proto := range []string{"direct", "http", "ws", "tls"} {
		t.Run(proto, func(t *testing.T) {
			ln := loopbackListener(t)
			e := localEgress(t, proto, "fixture", []string{ln.Addr().String()}, true)
			kind := proto
			if kind == "http" {
				kind = "ws"
			}
			o := &outCfg{Proto: proto, Key: "fixture", Addrs: []string{e.listeners[kind].Addr().String()}, UDPAddrs: []string{e.udp.Addr().String()}}
			trustTestEndpoints(t, o)
			initRoutes(t, true, ruleCfg{Out: o, Proto: "both"})
			jobs := pendingChecks(time.Now())
			if len(jobs) != 2 {
				t.Fatal("expected distinct TCP and UDP checks", len(jobs))
			}
			for _, job := range jobs {
				job.run()
			}
			if m := routeSnapshot(); m[0].State != "healthy" || m[1].State != "healthy" || m[1].LossSamples != lossBurst || m[1].LossPct != 0 || m[0].LossSamples != 0 || m[0].Selected+m[1].Selected != 0 {
				t.Fatal("transport probe failed or dispatched a target", m)
			}
			if len(pendingChecks(time.Now())) != 0 {
				t.Fatal("probe repeated immediately")
			}
			bad := *o
			bad.Key = "different"
			start := time.Now()
			if _, err := probeRoute(&route{out: &bad, id: endpointKey(&bad, o.Addrs[0], 0, false)}, start, start.Add(time.Second)); err == nil {
				t.Fatal("invalid MUX signature accepted")
			}
			wrong := "direct"
			if proto == "direct" {
				wrong = "tls"
			}
			o2 := &outCfg{Proto: wrong, Key: "fixture", Addrs: []string{e.listeners[wrong].Addr().String()}}
			trustTestEndpoints(t, o2)
			start = time.Now()
			if _, err := probeRoute(&route{out: o2, id: endpointKey(o2, o2.Addrs[0], 0, false)}, start, start.Add(time.Second)); err == nil {
				t.Fatal("inactive transport was marked healthy")
			}
			ln.(*net.TCPListener).SetDeadline(time.Now().Add(20 * time.Millisecond))
			if c, err := ln.Accept(); err == nil {
				c.Close()
				t.Fatal("health check reached a business target")
			}
		})
	}
}

func TestProbeTimeoutAndCapacity(t *testing.T) {
	ln := loopbackListener(t)
	start := time.Now()
	o := &outCfg{Proto: "direct", Key: "fixture"}
	r := &route{out: o, id: routeKey{addr: ln.Addr().String()}}
	if _, err := probeRoute(r, start, start.Add(100*time.Millisecond)); err == nil || time.Since(start) > time.Second {
		t.Fatal("unresponsive peer did not time out", err, time.Since(start))
	}
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	for i := 0; i < checkConcurrency+3; i++ {
		o.NodeIDs = append(o.NodeIDs, uint(i+1))
		o.Addrs = append(o.Addrs, ln.Addr().String())
	}
	initRoutes(t, true, ruleCfg{Out: o})
	slots := make(chan struct{}, checkConcurrency)
	done := make(chan struct{})
	go func() { dispatchChecks(slots); close(done) }()
	var opened []net.Conn
	ln.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
	for range checkConcurrency {
		c, err := ln.Accept()
		if err != nil {
			t.Fatal("probe did not obtain slot", err)
		}
		opened = append(opened, c)
		defer c.Close()
	}
	ln.(*net.TCPListener).SetDeadline(time.Now().Add(30 * time.Millisecond))
	if extra, err := ln.Accept(); err == nil {
		extra.Close()
		t.Fatal("concurrency cap exceeded")
	}
	if len(pendingChecks(time.Now())) != 3 {
		t.Fatal("duplicate in-flight checks")
	}
	// 在其余三次探测拿到名额之前撤销规则，已排队的旧配置不得再连接。
	watchEgress(nil)
	for _, c := range opened {
		c.Close()
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatcher locked during dial")
	}
	// 等所有已派发任务退出，防止影响其他测试。
	for range cap(slots) {
		slots <- struct{}{}
	}
	ln.(*net.TCPListener).SetDeadline(time.Now().Add(30 * time.Millisecond))
	if extra, err := ln.Accept(); err == nil {
		extra.Close()
		t.Fatal("stale queued probe reached removed address")
	}
	if len(routeSnapshot()) != 0 {
		t.Fatal("old result re-registered route")
	}
}

func forceCheck(t *testing.T, r *route) {
	t.Helper()
	healthMu.Lock()
	if r.state.retryAt.IsZero() {
		r.state.nextCheck = time.Time{}
	} else {
		r.state.retryAt = time.Now().Add(-time.Millisecond)
	}
	healthMu.Unlock()
	checkJob{r: r}.run()
}

func echoTCP(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	ln := loopbackListener(t)
	var opens atomic.Int64
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			opens.Add(1)
			wg.Go(func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(8 * time.Second))
				io.Copy(c, c)
			})
		}
	})
	t.Cleanup(func() {
		ln.Close()
		wg.Wait()
	})
	return ln.Addr().String(), &opens
}

func roundTripTunnel(t *testing.T, c net.Conn, data []byte) {
	t.Helper()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write(data); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(data))
	if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, data) {
		t.Fatal("tunnel response", err, len(got))
	}
}

func TestProbeFailoverRecoveryAndDrain(t *testing.T) {
	target, opens := echoTCP(t)
	unavailable := loopbackListener(t)
	failedTarget := unavailable.Addr().String()
	primary := localEgress(t, "direct", "primary", []string{target, failedTarget}, false)
	backup := localEgress(t, "direct", "backup", []string{target, failedTarget}, false)
	unavailable.Close()
	o := &outCfg{
		Proto: "direct", Key: "primary", Addrs: []string{primary.listeners["direct"].Addr().String()}, GroupID: 1,
		Mux: true, MaxFail: 2, Schedule: "smart",
		Fallback: &outCfg{GroupID: 2, Proto: "direct", Key: "backup", Addrs: []string{backup.listeners["direct"].Addr().String()}},
	}
	initRoutes(t, true, ruleCfg{Out: o})
	main, spare := orderedRoutes[0], orderedRoutes[1]
	forceCheck(t, main)
	forceCheck(t, spare)
	if opens.Load() != 0 {
		t.Fatal("probe dialed target")
	}
	for _, bad := range []string{failedTarget, "127.0.0.1:1"} {
		if c, err := dialTunnel(o, tunnelHello{Rule: 1, Target: bad, Net: "tcp"}); err == nil || errors.Is(err, errNoEgress) {
			if c != nil {
				c.Close()
			}
			t.Fatal("target failure treated as tunnel failure", err)
		}
	}
	if m := routeSnapshot(); m[0].ConsecutiveFailures != 0 || m[0].FailurePct != 0 || m[0].Selected != 0 || m[1].Selected != 0 || m[0].Active != 0 {
		t.Fatal("target error leaked into health", m)
	}
	hello := tunnelHello{Rule: 1, Target: target, Net: "tcp"}
	open := func(cfg *outCfg) net.Conn {
		t.Helper()
		c, err := dialTunnel(cfg, hello)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		roundTripTunnel(t, c, []byte("hello"))
		return c
	}
	long := open(o)
	session := main.mux.links[0]
	if session == nil || session.IsClosed() {
		t.Fatal("expected reusable session")
	}
	// 旧连接仍能转发，但端口不再接纳新连接。仅做 TCP 检查会误判。
	primary.selected.Store("")
	forceCheck(t, main)
	if m := routeSnapshot()[0]; m.State != "degraded" || m.FailurePct != 50 {
		t.Fatal("first failure", m)
	}
	forceCheck(t, main)
	if m := routeSnapshot()[0]; m.State != "down" || m.Score != 0 || m.RetryAt == 0 {
		t.Fatal("missing circuit breaker", m)
	}
	open(o).Close()
	if m := routeSnapshot(); m[0].Selected != 1 || m[1].Selected != 1 || m[1].Active != 0 {
		t.Fatal("fallback counts", m)
	}
	roundTripTunnel(t, long, []byte("uninterrupted"))
	primary.selected.Store("direct")
	forceCheck(t, main)
	if m := routeSnapshot()[0]; m.State != "recovering" {
		t.Fatal("missing recovery confirmation", m)
	}
	open(o).Close()
	forceCheck(t, main)
	open(o).Close()
	if m := routeSnapshot(); m[0].State != "healthy" || m[0].Selected != 2 || m[1].Selected != 2 || m[0].Active != 1 {
		t.Fatal("automatic failback failed", m)
	}
	plain := *o
	plain.Mux = false
	watchEgress([]ruleCfg{{Out: &plain}})
	open(&plain).Close()
	if session.IsClosed() {
		t.Fatal("config reload broke live session")
	}
	roundTripTunnel(t, long, []byte("after changing mux"))
	long.Close()
	if !session.IsClosed() {
		t.Fatal("drained session was not released")
	}
	if got := main.state.total.Load(); got != 2*(5+13+5+5+18) {
		t.Fatal("expected duplex payload only", got)
	}
	healthMu.Lock()
	main.state.lastSample = time.Now().Add(-time.Second)
	healthMu.Unlock()
	if m := routeSnapshot()[0]; m.RateBPS <= 0 || m.Active != 0 || m.Selected != 3 || m.Samples != 5 || m.FailurePct != 40 {
		t.Fatal("payload or sample accounting", m)
	}
}

func datagramEcho(t *testing.T) string {
	t.Helper()
	addr, _ := countedDatagramEcho(t)
	return addr
}

func countedDatagramEcho(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	var packets atomic.Int64
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var buf [2048]byte
		for {
			n, peer, err := pc.ReadFrom(buf[:])
			if err != nil {
				return
			}
			packets.Add(1)
			if _, err := pc.WriteTo(buf[:n], peer); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { pc.Close(); <-done })
	return pc.LocalAddr().String(), &packets
}

func openUDPPath(t *testing.T, o *outCfg, target string, wantFramed bool) net.Conn {
	t.Helper()
	c, framed, err := dialUDPGroup(o, tunnelHello{Rule: 1, Target: target, Net: "udp"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if framed != wantFramed {
		t.Fatalf("expected framed=%t, got framed=%t", wantFramed, framed)
	}
	c.SetDeadline(time.Now().Add(time.Second))
	msg := []byte("local udp echo")
	buf := make([]byte, 2048)
	var n int
	if framed {
		if err = writeFrame(c, msg); err == nil {
			n, err = readFrame(c, buf)
		}
	} else {
		if _, err = c.Write(msg); err == nil {
			n, err = c.Read(buf)
		}
	}
	if err != nil || !bytes.Equal(buf[:n], msg) {
		t.Fatal("UDP echo failed", err)
	}
	return c
}

func TestUDPFastSecondHandshake(t *testing.T) {
	silent, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	target := datagramEcho(t)
	node := localEgress(t, "direct", "pair", []string{target}, true)
	o := &outCfg{
		GroupID: 1, NodeIDs: []uint{11, 12}, Key: "pair", Proto: "direct", Schedule: "bandwidth", CapacityMbps: []int{100, 1},
		Addrs:    []string{loopbackListener(t).Addr().String(), node.listeners["direct"].Addr().String()},
		UDPAddrs: []string{silent.LocalAddr().String(), node.udp.Addr().String()},
	}
	initRoutes(t, false, ruleCfg{Out: o, Proto: "udp"})
	start := time.Now()
	c := openUDPPath(t, o, target, false)
	elapsed := time.Since(start)
	c.Close()
	silent.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, _, err := silent.ReadFrom(make([]byte, 2048)); err != nil {
		t.Fatal("silent primary was never attempted", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("a silent primary stalled a healthy sibling for %v", elapsed)
	}
	deadline := time.Now().Add(time.Second)
	for {
		m := routeSnapshot()
		if len(m) != 2 || m[0].Selected != 0 || m[1].Selected != 1 || m[0].ConsecutiveFailures != 0 || m[1].ConsecutiveFailures != 0 {
			t.Fatal("wrong UDP assignment", m)
		}
		if m[0].Active == 0 && m[1].Active == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("losing handshake leaked a reservation", m)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestUDPBackupAndRecovery(t *testing.T) {
	target := datagramEcho(t)
	main := localEgress(t, "direct", "first", []string{target}, true)
	backup := localEgress(t, "direct", "spare", []string{target}, true)
	o := &outCfg{
		Proto: "direct", Key: "first", GroupID: 1, MaxFail: 1,
		Addrs: []string{main.listeners["direct"].Addr().String()}, UDPAddrs: []string{main.udp.Addr().String()},
		Fallback: &outCfg{Proto: "direct", Key: "spare", GroupID: 2, Addrs: []string{backup.listeners["direct"].Addr().String()}, UDPAddrs: []string{backup.udp.Addr().String()}},
	}
	initRoutes(t, true, ruleCfg{Out: o, Proto: "both"})
	for _, job := range pendingChecks(time.Now()) {
		job.run()
	}
	u := orderedRoutes[1]
	if c, _, err := dialUDPGroup(o, tunnelHello{Rule: 1, Target: "127.0.0.1:1", Net: "udp"}); err == nil {
		c.Close()
		t.Fatal("unauthorized target accepted")
	}
	if m := routeSnapshot(); m[1].Selected != 0 || m[1].State != "healthy" || m[1].ConsecutiveFailures != 0 {
		t.Fatal("target denial marked UDP down", m)
	}
	a, ok := reserveRoute(o, nil, true)
	if !ok {
		t.Fatal("missing native route")
	}
	a.finish(nil, false)
	openUDPPath(t, o, target, false).Close()
	if m := routeSnapshot(); m[0].State != "healthy" || m[1].State != "down" || !m[3].Backup || m[3].Selected != 1 {
		t.Fatal("wrong transport health or fallback", m)
	}
	// 混用旧节点时，备用组只支持经 TCP 传输 UDP。
	legacy := *o
	fb := *o.Fallback
	fb.UDPAddrs = nil
	legacy.Fallback = &fb
	watchEgress([]ruleCfg{{Out: &legacy, Proto: "both"}})
	openUDPPath(t, &legacy, target, true).Close()
	if m := routeSnapshot(); len(m) != 3 || m[2].Transport != "tcp" || m[2].Selected != 1 {
		t.Fatal("framed fallback not counted", m)
	}
	forceCheck(t, u)
	if m := routeSnapshot()[1]; m.State != "recovering" {
		t.Fatal(m)
	}
	forceCheck(t, u)
	openUDPPath(t, &legacy, target, false).Close()
	if m := routeSnapshot(); m[1].State != "healthy" || m[1].Selected != 1 || m[1].Active != 0 || m[1].LossSamples != 3*lossBurst {
		t.Fatal("UDP failback or loss sample count", m)
	}
}
