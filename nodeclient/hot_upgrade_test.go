package main

import (
	"net"
	"testing"
	"time"
)

func privateChannel(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	sender, fd, err := localPair()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sender.Close() })
	receiver, err := unixChannel(fd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { receiver.Close() })
	sender.SetDeadline(time.Now().Add(5 * time.Second))
	receiver.SetDeadline(time.Now().Add(5 * time.Second))
	return sender, receiver
}

func TestHotTLSMuxHandoff(t *testing.T) {
	out, h, entry, old := muxFixture(t)
	first, primary := openMuxTest(t, out, h)
	roundTripTunnel(t, first, []byte("before"))
	cert, err := localIdentity()
	if err != nil {
		t.Fatal(err)
	}
	saved := startupIdentity
	startupIdentity = cert
	t.Cleanup(func() { startupIdentity = saved })
	in := newIngress()
	s := newService(in, old, false)
	ch, receiver := privateChannel(t)
	trial := &upgradeTrial{ID: "trial", UID: "test-node", Config: "config"}
	c := &control{in: in, service: s, url: "http://127.0.0.1", uid: trial.UID}
	results := make(chan error, 1)
	go func() { results <- c.exportListeners(ch, trial) }()
	g, identity, err := readInherited(receiver, trial, c.panelURL())
	if err != nil {
		t.Fatal(err)
	}
	if err = <-results; err != nil {
		t.Fatal(err)
	}
	if spkiPin(cert.Leaf) != spkiPin(identity.Leaf) || g.ports.TLSPort != old.listeners["tls"].Addr().(*net.TCPAddr).Port {
		t.Fatal("changed TLS pin or port")
	}
	next := &egress{previous: g}
	t.Cleanup(next.stop)
	next.cfg.Store(old.cfg.Load())
	next.mu.Lock()
	err = next.listen(old.wanted)
	next.mu.Unlock()
	if err != nil || g.remaining() != 0 {
		t.Fatal("incomplete handoff", err)
	}
	roundTripTunnel(t, first, []byte("verifying"))
	// 模拟已选中旧通道但尚未发出 SYN 的请求。
	pending, err := entry.session(t.Context(), out, routeKey{})
	if err != nil {
		t.Fatal(err)
	}
	close(g.gate)
	c.retireListeners()
	awaitMux(t, "retiring link still eligible", func() bool {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		return len(entry.links) == 0
	})
	inflight, err := pending.open(t.Context())
	if err != nil {
		t.Fatal("inflight request lost", err)
	}
	inflight.Close()
	second, alt := openMuxTest(t, out, h)
	if alt == primary {
		t.Fatal("draining transport reused")
	}
	roundTripTunnel(t, first, []byte("still here"))
	roundTripTunnel(t, second, []byte("new generation"))
	first.Close()
	awaitMux(t, "old worker still busy after stream closed", func() bool { return old.handling.Load() == 0 })
	roundTripTunnel(t, second, []byte("old generation gone"))
}

func TestHotEligibility(t *testing.T) {
	ch, _ := privateChannel(t)
	in := newIngress()
	s := newService(in, new(egress), false)
	s.worker = &upgradeWorker{link: ch}
	s.upgradeEnabled = true
	c := &control{in: in, service: s}
	l := &ruleListener{lns: map[string]net.Listener{"": loopbackListener(t)}}
	in.ls[1] = l
	l.cfg.Store(&ruleCfg{})
	if !c.hotEligible() {
		t.Fatal("eligible listener")
	}
	in.udpLive.Add(1)
	if c.hotEligible() {
		t.Fatal("pending UDP setup")
	}
	in.udpLive.Add(-1)
	for _, cfg := range []*ruleCfg{{ConnLimit: 1}, {UserConns: 1}, {IPLimit: 1}, {RuleIPs: 1}, {RuleSpeed: 1}, {UserSpeed: 1}, {Out: &outCfg{Reverse: true}}} {
		l.cfg.Store(cfg)
		if c.hotEligible() {
			t.Fatal("unsafe overlapping generations")
		}
	}
	l.cfg.Store(&ruleCfg{})
	s.previous.Store(&oldGeneration{})
	if c.hotEligible() {
		t.Fatal("overlapping upgrades")
	}
	s.previous.Store(nil)
	s.out.wanted = &syncResp{EnableUDP: true}
	if c.hotEligible() {
		t.Fatal("DTLS state cannot be split")
	}
}
