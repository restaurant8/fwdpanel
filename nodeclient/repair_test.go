package main

import (
	"net"
	"testing"
	"time"
)

func localService(t *testing.T) *control {
	t.Helper()
	t.Setenv("LOCAL_DEMO", "1")
	prev, addresses := ports, env.bindInbound
	ports = nodePorts{multi: true}
	env.bindInbound = []string{"127.0.0.1"}
	t.Cleanup(func() { ports, env.bindInbound = prev, addresses })
	in := newIngress()
	out := &egress{}
	t.Cleanup(func() {
		out.stop()
		in.applyListeners(nil)
		in.mu.Lock()
		if in.rev != nil {
			in.rev.Close()
			in.rev = nil
		}
		in.mu.Unlock()
	})
	c := &control{in: in, service: newService(in, out, false), nudge: make(chan struct{}, 1)}
	c.service.synced()
	return c
}

func waitFaults(t *testing.T, c *control, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for c.reportService().Faults != n {
		if time.Now().After(deadline) {
			t.Fatalf("got %d faults, want %d", c.reportService().Faults, n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestServiceRepairsIngressAndReverse(t *testing.T) {
	c := localService(t)
	in := c.in
	taken, reverse := loopbackListener(t), loopbackListener(t)
	in.revPort = reverse.Addr().(*net.TCPAddr).Port
	in.repairBindings()
	const host = "127.0.0.1"
	cfg := ruleCfg{ID: 8, ListenPort: taken.Addr().(*net.TCPAddr).Port, Proto: "both"}
	in.applyListeners([]ruleCfg{cfg})
	if r := c.reportService(); r.Faults != 2 || in.reversePort() != 0 || in.statuses()[8].OK {
		t.Fatal(r)
	}
	taken.Close()
	reverse.Close()
	c.repairOnce()
	if r := c.reportService(); r.Faults != 0 || in.reversePort() != in.revPort || !in.statuses()[8].OK ||
		r.Generation != 1 || len(c.nudge) != 1 {
		t.Fatal(r)
	}
	in.mu.Lock()
	l := in.ls[8]
	oldTCP, oldUDP, oldRev := l.lns[host], l.pcs[host], in.rev
	in.mu.Unlock()
	oldTCP.Close()
	oldRev.Close()
	waitFaults(t, c, 2)
	c.repairOnce()
	if r := c.reportService(); r.Faults != 0 || !in.statuses()[8].OK || l.lns[host] == oldTCP || l.pcs[host] != oldUDP || in.rev == oldRev {
		t.Fatal(r)
	}
	liveTCP := l.lns[host]
	oldUDP.Close()
	waitFaults(t, c, 1)
	c.repairOnce()
	if r := c.reportService(); r.Faults != 0 || l.pcs[host] == oldUDP || l.lns[host] != liveTCP {
		t.Fatal(r)
	}
	in.applyListeners(nil)
	// 已废弃的监听即使在新配置应用之后才退出，也不能触发旧规则重建。
	l.lostBinding(host, liveTCP, nil)
	c.repairOnce()
	if r := c.reportService(); r.Faults != 0 || len(in.statuses()) != 0 {
		t.Fatal(r)
	}
}

// 修复线程和规则同步可以同时运行。旧 Accept/ReadFrom 回调故意在删除后再到达。
func TestServiceRepairConcurrentRemoval(t *testing.T) {
	c := localService(t)
	opener := loopbackListener(t)
	rule := ruleCfg{ID: 11, ListenPort: opener.Addr().(*net.TCPAddr).Port, Proto: "tcp"}
	opener.Close()
	out := c.service.out
	for range 12 {
		c.in.applyListeners([]ruleCfg{rule})
		if err := out.apply(&syncResp{TunnelKey: "local", TunnelProto: "direct"}); err != nil {
			t.Fatal(err)
		}
		oldIn := c.in.ls[rule.ID]
		tcp := oldIn.lns["127.0.0.1"]
		oldOut := out.listeners["direct"].Listener
		tcp.Close()
		oldOut.Close()
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 3 {
				c.repairOnce()
				c.reportService()
			}
		}()
		c.in.applyListeners(nil)
		out.stop()
		<-done
		oldIn.lostBinding("127.0.0.1", tcp, nil)
		out.lostBinding("direct", oldOut)
		c.repairOnce()
		if len(c.in.statuses()) != 0 || len(out.listeners) != 0 || c.reportService().Faults != 0 {
			t.Fatal("deleted listener reappeared")
		}
	}
}

func TestServiceRepairsEgressWithoutSync(t *testing.T) {
	c := localService(t)
	out := c.service.out
	if err := out.apply(&syncResp{TunnelKey: "local-only", TunnelProto: "direct", EnableUDP: true}); err != nil {
		t.Fatal(err)
	}
	var before, after syncReq
	out.reportPorts(&before)
	out.mu.Lock()
	healthy, ws, tls, udp := out.listeners["direct"], out.listeners["ws"], out.listeners["tls"], out.udp
	out.mu.Unlock()
	ws.Close()
	tls.Close()
	udp.Close()
	waitFaults(t, c, 3)
	if len(c.service.repairs) == 0 {
		t.Fatal("missing repair signal")
	}
	c.repairOnce()
	out.reportPorts(&after)
	if r := c.reportService(); r.Faults != 0 || r.Generation != 1 || len(c.nudge) == 0 ||
		after.DirectPort != before.DirectPort || after.WSPort != before.WSPort || after.TLSPort != before.TLSPort || after.UDPPort != before.UDPPort ||
		out.listeners["direct"] != healthy || out.listeners["ws"] == ws || out.listeners["tls"] == tls || out.udp == udp {
		t.Fatal(r)
	}
	out.stop()
	out.lostBinding("direct", healthy.Listener)
	c.repairOnce()
	if r := c.reportService(); r.Faults != 0 || len(out.listeners) != 0 || out.udp != nil {
		t.Fatal(r)
	}
}
