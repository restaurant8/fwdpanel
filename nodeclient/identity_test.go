package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

// 单进程回环夹具的两端使用同一节点证书。多进程的独立身份由 test-node-identity.py 验证。
func localTestPin(t *testing.T) string {
	t.Helper()
	cert, err := localIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return spkiPin(cert.Leaf)
}

func localTestRule(t *testing.T, targets []string) ruleCfg {
	return ruleCfg{ID: 1, Targets: targets, TLSFromGroup: 10, fromPeers: compilePins(map[uint]string{1: localTestPin(t)})}
}

func trustTestEndpoints(t *testing.T, o *outCfg) {
	t.Helper()
	if o.Proto != "tls" {
		return
	}
	if len(o.NodeIDs) == 0 {
		for i := range o.Addrs {
			o.NodeIDs = append(o.NodeIDs, uint(i+1))
		}
	}
	pins := make(map[uint]string)
	for _, id := range o.NodeIDs {
		pins[id] = localTestPin(t)
	}
	o.peers = compilePins(pins)
}

func otherPin(t *testing.T) string {
	t.Helper()
	cert, err := issueCert(x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth)
	if err != nil {
		t.Fatal(err)
	}
	return spkiPin(cert.Leaf)
}

func TestNodeTLSChecks(t *testing.T) {
	cert, err := localIdentity()
	if err != nil {
		t.Fatal(err)
	}
	pin := localTestPin(t)
	if _, err := nodeClientTLS("", nil); !errors.Is(err, errMissingPin) {
		t.Fatal(err)
	}
	cfg, err := nodeClientTLS(pin, &tunnelOptions{SNI: "site.test", ALPN: []string{"custom"}})
	if err != nil || cfg.MinVersion != tls.VersionTLS13 || cfg.VerifyConnection == nil || cfg.ServerName != "site.test" || cfg.NextProtos[0] != "custom" {
		t.Fatal("client verification config", err)
	}
	state := tls.ConnectionState{Version: tls.VersionTLS13, PeerCertificates: []*x509.Certificate{cert.Leaf}}
	if err := cfg.VerifyConnection(state); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*x509.Certificate){
		func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) },
		func(c *x509.Certificate) { c.NotBefore = time.Now().Add(time.Hour) },
		func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} },
		func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageCertSign },
		func(c *x509.Certificate) { c.RawSubjectPublicKeyInfo = nil },
		func(c *x509.Certificate) { c.IsCA = true },
	} {
		leaf := *cert.Leaf
		edit(&leaf)
		state.PeerCertificates = []*x509.Certificate{&leaf}
		if !errors.Is(cfg.VerifyConnection(state), errPeerIdentity) {
			t.Fatal("untrusted certificate accepted")
		}
	}
	state.PeerCertificates = nil
	if !errors.Is(cfg.VerifyConnection(state), errPeerIdentity) {
		t.Fatal("missing certificate accepted")
	}
	if !trustedPanelURL("http://[::1]:8080") || !trustedPanelURL("https://panel.test") || trustedPanelURL("http://panel.test") || trustedPanelURL("http://127.0.0.1@panel.test/") {
		t.Fatal("unsafe trust origin")
	}
}

func TestTLSDynamicAndStatic(t *testing.T) {
	target, opens := echoTCP(t)
	e := localEgress(t, "tls", "test", []string{target}, false)
	addr := e.listeners["tls"].Addr().String()
	other := otherPin(t)
	s := syncResp{TLSPeers: map[uint]map[uint]string{9: {3: other, 4: localTestPin(t)}}, Rules: []ruleCfg{{Out: &outCfg{GroupID: 9, Proto: "tls", Key: "test", Addrs: []string{addr}, NodeIDs: []uint{3}}}}}
	s.bindTLS()
	o := s.Rules[0].Out
	hello := tunnelHello{Rule: 1, Target: target, Net: "tcp"}
	for _, id := range []uint{3, 5} {
		x := *o
		x.NodeIDs = []uint{id}
		c, err := dialTransportBefore(&x, endpointKey(&x, addr, 0, false), time.Now().Add(time.Second))
		want := errPeerIdentity
		if id == 5 {
			want = errMissingPin
		}
		if c != nil || !errors.Is(err, want) {
			t.Fatalf("node %d mismatch: %v", id, err)
		}
	}
	if opens.Load() != 0 {
		t.Fatal("business target reached during handshake")
	}
	for _, id := range []uint{4, 0} {
		x := *o
		x.NodeIDs = []uint{id}
		initRoutes(t, true, ruleCfg{Out: &x})
		c, err := dialTunnel(&x, hello)
		if err != nil {
			t.Fatal(err)
		}
		roundTripTunnel(t, c, []byte("bound"))
		c.Close()
	}
	if opens.Load() != 2 {
		t.Fatal(opens.Load())
	}
}

func TestMTLSRejectsUnregisteredClient(t *testing.T) {
	target, opens := echoTCP(t)
	e := localEgress(t, "tls", "fixture", []string{target}, false)
	addr := e.listeners["tls"].Addr().String()
	unknown, err := issueCert(x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth)
	if err != nil {
		t.Fatal(err)
	}
	for _, certs := range [][]tls.Certificate{nil, {*unknown}} {
		cfg, err := nodeClientTLS(localTestPin(t), nil)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Certificates = certs
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, cfg)
		// TLS 1.3 下客户端可能在下一次读到服务端拒绝。
		if err == nil {
			err = muxHandshake(c, "fixture", time.Now().Add(time.Second))
			c.Close()
		}
		if err == nil || opens.Load() != 0 {
			t.Fatal("unregistered client accepted")
		}
	}
}

func TestTLSRejectMalformedPins(t *testing.T) {
	for _, p := range []string{strings.Repeat("0", 64), strings.Repeat("a", 62), strings.Repeat("A", 64), "", localTestPin(t) + "," + otherPin(t)} {
		peers := compilePins(map[uint]string{1: p})
		if peers.static != "" || peers.accepts(p) {
			t.Fatal("accepted malformed pin")
		}
	}
}

func TestTLSFailoverRequiresIdentity(t *testing.T) {
	secure := &outCfg{Proto: "tls"}
	main := &outCfg{Proto: "tls", Fallback: secure}
	for _, datagram := range []bool{false, true} {
		if got := slices.Collect(dialGroups(main, datagram)); len(got) != 2 || got[1] != secure {
			t.Fatal("TLS backup omitted")
		}
		for _, proto := range []string{"direct", "ws", "http"} {
			clear := &outCfg{Proto: proto}
			for _, p := range []*outCfg{{Proto: "tls", Fallback: clear}, {Proto: "ws", Reverse: true, Fallback: clear}} {
				if got := slices.Collect(dialGroups(p, datagram)); len(got) != 1 || got[0] != p {
					t.Fatal("cleartext fallback allowed", proto)
				}
			}
		}
	}
}

func TestTLSRotationAndStreamAuthorization(t *testing.T) {
	target, opens := echoTCP(t)
	e := localEgress(t, "tls", "update", []string{target}, false)
	o := &outCfg{GroupID: 9, NodeIDs: []uint{11}, Addrs: []string{e.listeners["tls"].Addr().String()}, Key: "update", Mux: true, Proto: "tls"}
	trustTestEndpoints(t, o)
	initRoutes(t, true, ruleCfg{Out: o})
	hello := tunnelHello{Rule: 1, Target: target, Net: "tcp"}
	live, err := dialTunnel(o, hello)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	original := orderedRoutes[0].mux
	fresh := *o
	trustTestEndpoints(t, &fresh)
	watchEgress([]ruleCfg{{Out: &fresh}})
	if orderedRoutes[0].mux != original {
		t.Fatal("identical pins discarded live MUX")
	}
	// 入口仍可使用此出口的其他规则，此规则单独收回授权。
	cfg := *e.cfg.Load()
	restricted := *cfg.rules[1]
	restricted.fromPeers = compilePins(map[uint]string{12: otherPin(t)})
	cfg.rules = map[uint]*egressRule{1: &restricted}
	e.cfg.Store(&cfg)
	if c, err := dialTunnel(&fresh, hello); err == nil {
		c.Close()
		t.Fatal("new stream kept revoked authorization")
	}
	roundTripTunnel(t, live, []byte("established"))
	revoked := fresh
	revoked.peers = compilePins(map[uint]string{11: otherPin(t)})
	watchEgress([]ruleCfg{{Out: &revoked}})
	if orderedRoutes[0].mux == original {
		t.Fatal("rotated identity kept old MUX")
	}
	if c, err := dialTunnel(&revoked, hello); err == nil {
		c.Close()
		t.Fatal("wrong server identity accepted")
	}
	roundTripTunnel(t, live, []byte("still alive"))
	if opens.Load() != 1 {
		t.Fatal("unexpected dials", opens.Load())
	}
}

func TestTLSRejectPreviouslyPlainMUX(t *testing.T) {
	target, opens := echoTCP(t)
	e := localEgress(t, "direct", "upgrade", []string{target}, false)
	o := &outCfg{GroupID: 8, NodeIDs: []uint{1}, Addrs: []string{e.listeners["direct"].Addr().String()}, Key: "upgrade", Mux: true, Proto: "direct"}
	initRoutes(t, true, ruleCfg{Out: o})
	h := tunnelHello{Rule: 1, Target: target, Net: "tcp"}
	live, err := dialTunnel(o, h)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	// 配置升级到 TLS 后，不能再经原有明文复用会话开新流。
	updated := *e.cfg.Load()
	updated.requireTLS = true
	e.cfg.Store(&updated)
	if c, err := dialTunnel(o, h); err == nil {
		c.Close()
		t.Fatal("old plain session still opened streams")
	}
	roundTripTunnel(t, live, []byte("drain"))
	if opens.Load() != 1 {
		t.Fatal("old session reached target")
	}
}

func TestTLSReverseGroupBinding(t *testing.T) {
	ctl := localService(t)
	ln := loopbackListener(t)
	addr := ln.Addr().String()
	ctl.in.revPort = ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	ctl.in.repairBindings()
	if ctl.in.reversePort() == 0 {
		t.Fatal("cannot listen")
	}
	own := localTestPin(t)
	a := &outCfg{GroupID: 1, Reverse: true, Key: "one", peers: compilePins(map[uint]string{1: own})}
	b := &outCfg{GroupID: 2, Reverse: true, Key: "two", peers: compilePins(map[uint]string{2: otherPin(t)})}
	watchReverse([]ruleCfg{{Out: a}, {Out: b}})
	defer watchReverse(nil)
	// 反向拨号同样验证具体的入口节点。
	err := ctl.service.out.runReverse(reverseTarget{addr: addr, pin: otherPin(t), key: "one", gid: 1}, make(chan struct{}))
	if !errors.Is(err, errPeerIdentity) {
		t.Fatalf("reverse server pin: %v", err)
	}
	for _, out := range []*outCfg{b, a} {
		c, err := dialTransportBefore(&outCfg{Proto: "tls"}, routeKey{addr: addr, pins: own}, time.Now().Add(2*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(2 * time.Second))
		ts := time.Now().Unix()
		if _, err := fmt.Fprintf(c, "REV %d %d %s\n", out.GroupID, ts, revSig(out.Key, out.GroupID, ts)); err != nil {
			t.Fatal(err)
		}
		reply, err := readTunnelReply(c, 256)
		if err != nil || (out == a && reply != "OK") || (out == b && !strings.HasPrefix(reply, "DENY")) {
			t.Fatal("wrong reverse authorization", err, reply)
		}
		c.Close()
	}
}
