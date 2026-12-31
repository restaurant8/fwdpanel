package main

import (
	"net"
	"testing"
	"time"
)

func TestMuxFailureCountedOnce(t *testing.T) {
	o := &outCfg{Addrs: []string{"127.0.0.1:1"}, Mux: true, Key: "fixture", MaxFail: 2}
	watchEgress([]ruleCfg{{Out: o}})
	defer watchEgress(nil)
	r := routes[endpointKey(o, o.Addrs[0], 0, false)]
	r.result(time.Now(), false)
	// 模拟多个请求已经排队，底层只有同一次建连失败。
	r.mux.failedAt = time.Now().Add(time.Minute)
	r.mux.lastErr = net.ErrClosed
	for range 8 {
		if _, err := dialGroup(o, tunnelHello{}, false); err != errNoEgress {
			t.Fatal(err)
		}
	}
	if r.state.active.Load() != 0 || r.state.failures != 1 || r.mux.refs.Load() != 1 || !r.state.retryAt.IsZero() {
		t.Fatal("duplicates counted")
	}
}

func TestExplicitCooldown(t *testing.T) {
	now := time.Now()
	r := &route{state: new(routeState), out: &outCfg{MaxFail: 1, FailTimeout: 90}}
	r.result(now, false)
	if r.state.retryAt.Sub(now) != 90*time.Second {
		t.Fatal(r.state.retryAt)
	}
}

func TestPortConflictPreservesRemainingListeners(t *testing.T) {
	t.Setenv("LOCAL_DEMO", "1")
	orig := ports
	defer func() { ports = orig }()
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	e := new(egress)
	defer e.stop()
	ports = nodePorts{multi: true, ws: blocker.Addr().(*net.TCPAddr).Port, udp: udp.LocalAddr().(*net.UDPAddr).Port}
	resp := &syncResp{TunnelKey: "testing", TunnelProto: "tls", EnableUDP: true}
	if err := e.apply(resp); err == nil {
		t.Fatal("missing conflict")
	}
	var partial, ready syncReq
	e.reportPorts(&partial)
	if partial.DirectPort == 0 || partial.TLSPort == 0 || partial.WSPort != 0 || partial.UDPPort != 0 {
		t.Fatal(partial)
	}
	blocker.Close()
	udp.Close()
	if err := e.apply(resp); err != nil {
		t.Fatal(err)
	}
	e.reportPorts(&ready)
	if ready.TLSPort != partial.TLSPort || ready.DirectPort != partial.DirectPort || ready.WSPort != ports.ws || ready.UDPPort != ports.udp {
		t.Fatal(ready)
	}
}
