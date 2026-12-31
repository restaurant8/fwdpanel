package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func awaitForward(t *testing.T, timeout time.Duration, ready func() bool) {
	t.Helper()
	end := time.Now().Add(timeout)
	for !ready() {
		if time.Now().After(end) {
			t.Fatal("timed out waiting for forwarding state")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestUDPBudgetAndHandshakeIsolation(t *testing.T) {
	low := sizeUDP(256<<20, 1024)
	high := sizeUDP(8<<30, 65536)
	if low.node > 512 || high.node <= low.node || high.bytes <= low.bytes || low.rule >= low.user {
		t.Fatal(low, high)
	}
	q := udpQuota{max: udpCapacity{node: 4, user: 3, rule: 2, bytes: 100}}
	if !q.acquire(1, 1) || !q.acquire(1, 1) || q.acquire(1, 1) || !q.acquire(1, 2) || q.acquire(1, 3) || !q.acquire(2, 3) || q.acquire(3, 4) {
		t.Fatal("session budget")
	}
	if !q.reserve(100) || q.reserve(1) || q.pending.Load() != 100 {
		t.Fatal("queue budget")
	}
	q.release(1, 1)
	q.release(1, 1)
	q.release(1, 2)
	q.release(2, 3)
	if q.count != 0 || len(q.users) != 0 || len(q.rules) != 0 {
		t.Fatal("budget leak")
	}
	slots := newHandshakeSlots(64)
	first := netip.MustParseAddr("127.0.0.1")
	other := netip.MustParseAddr("127.0.0.2")
	for range slots.perIP {
		if !slots.acquire(first) {
			t.Fatal("premature quota")
		}
	}
	if slots.acquire(netip.MustParseAddr("::ffff:127.0.0.1")) || !slots.acquire(other) {
		t.Fatal("source accounting")
	}
	for range slots.perIP {
		slots.release(first)
	}
	slots.release(other)
	if slots.total != 0 || len(slots.peers) != 0 {
		t.Fatal("handshake slot leak")
	}
	var d time.Duration
	if !retryListen(syscall.EMFILE, &d) || d <= 0 || retryListen(net.ErrClosed, &d) {
		t.Fatal("listener recovery")
	}
}

func TestUDPAdmissionRelease(t *testing.T) {
	dst := listenFlowUDP(t)
	const id = 1441
	cfg := &ruleCfg{ID: id, UserID: id, Targets: []string{dst.LocalAddr().String()}, ConnLimit: 10, Proto: "udp"}
	l, entry := startFlowUDP(t, cfg)
	for range 100 {
		client := listenFlowUDP(t)
		if _, err := client.WriteTo([]byte{1}, entry.LocalAddr()); err != nil {
			t.Fatal(err)
		}
	}
	awaitForward(t, time.Second, func() bool { return l.active.Load() == 10 })
	udpResources.Lock()
	count := udpResources.rules[id]
	udpResources.Unlock()
	if count > 10 {
		t.Fatal(count)
	}
	entry.Close()
	awaitForward(t, time.Second, func() bool { return l.active.Load() == 0 })
	assertReleased(t, id, id)
}

func assertReleased(t *testing.T, user, rule uint) {
	t.Helper()
	udpResources.Lock()
	total := udpResources.rules[rule] + udpResources.users[user]
	udpResources.Unlock()
	userConnMu.Lock()
	total += userConns[user]
	userConnMu.Unlock()
	ips.mu.Lock()
	_, userLeft := ips.m[user]
	ips.mu.Unlock()
	ruleIPs.mu.Lock()
	_, ruleLeft := ruleIPs.m[rule]
	ruleIPs.mu.Unlock()
	if total != 0 || userLeft || ruleLeft {
		t.Fatal("admission leaked", total, userLeft, ruleLeft)
	}
}

func TestUDPDirectReadBuffer(t *testing.T) {
	srv := listenFlowUDP(t)
	client, err := net.DialUDP("udp4", nil, srv.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.SetDeadline(time.Now().Add(time.Second))
	r := newUDPReader(client, false, udpMaxSize)
	if r.packet == nil || r.buf != nil || r.packet.buf != nil {
		t.Fatal("reserved large idle buffer")
	}
	defer r.release()
	for _, n := range []int{0, 1, 1200, 4097, 8192} {
		want := bytes.Repeat([]byte{byte(n + 1)}, n)
		if _, err := srv.WriteTo(want, client.LocalAddr()); err != nil {
			t.Fatal(err)
		}
		got, err := r.next()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatal(n, len(got), err)
		}
		r.release()
		if r.packet.buf != nil {
			t.Fatal("packet not returned")
		}
	}
}

func TestUDPMultiTargetNoEgress(t *testing.T) {
	ln := loopbackListener(t)
	addr := ln.Addr().String()
	ln.Close()
	o := &outCfg{Proto: "direct", Key: "fixture", GroupID: 1, Addrs: []string{addr}}
	cfg := &ruleCfg{ID: 1488, LB: "failover", Proto: "udp", Out: o, Targets: []string{"one.invalid:1", "two.invalid:2", "three.invalid:3"}}
	initRoutes(t, false, *cfg)
	l := new(ruleListener)
	s := newUDPSession(new(atomic.Int64))
	defer s.stop()
	pc := listenFlowUDP(t)
	l.runUDPSession(pc, pc.LocalAddr(), s, cfg, "127.0.0.1")
	if r := routeSnapshot(); len(r) != 1 || r[0].ConsecutiveFailures != 1 || r[0].Active != 0 {
		t.Fatal(r)
	}
}

func TestUDPChainPayload(t *testing.T) {
	defer restoreTraffic(takeTraffic())
	for _, pp := range []bool{false, true} {
		a, in := net.Pipe()
		out, b := net.Pipe()
		a.SetDeadline(time.Now().Add(2 * time.Second))
		b.SetDeadline(time.Now().Add(2 * time.Second))
		done := make(chan struct{})
		go func() { defer close(done); relayDatagrams(in, out, 581, true, time.Second, pp, true) }()
		var payload int64
		for _, size := range []int{0, 1, 127, 4095, 60000} {
			for _, up := range []bool{false, true} {
				sender, receiver := a, b
				msg := bytes.Repeat([]byte{byte(size)}, size)
				if !up {
					sender, receiver = b, a
				} else if pp {
					msg = append(udpProxyHeader("127.0.0.1:80", "127.0.0.2:90"), msg...)
				}
				errCh := make(chan error, 1)
				go func() { errCh <- writeFrame(sender, msg) }()
				buf := make([]byte, udpMaxSize)
				n, err := readFrame(receiver, buf)
				if err != nil || <-errCh != nil || !bytes.Equal(buf[:n], msg) {
					t.Fatal("changed frame", n, err)
				}
				payload += int64(size)
			}
		}
		a.Close()
		b.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("chain leaked")
		}
		if got := takeTraffic()[581]; got != payload {
			t.Fatal("payload accounting", got, payload)
		}
	}
}

func bucketLength(b *bucket) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.queue.Len()
}

func TestLimiterWakeAndCancel(t *testing.T) {
	for _, disable := range []bool{true, false} {
		var b bucket
		b.setRate(1024)
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() {
				if b.waitUntil(ctx, 32<<10) != disable {
					t.Error("wrong wake reason")
				}
			})
		}
		awaitForward(t, time.Second, func() bool { return bucketLength(&b) == 50 })
		if disable {
			b.setRate(0)
		} else {
			cancel()
		}
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(200 * time.Millisecond):
			t.Fatal("rate wait remained blocked")
		}
		cancel()
		if b.tokens < 0 || bucketLength(&b) != 0 {
			t.Fatal("stale charge")
		}
	}
	var b bucket
	b.setRate(20000)
	start := time.Now()
	b.wait(2000)
	if time.Since(start) < 95*time.Millisecond {
		t.Fatal("exceeded rate")
	}
}

func TestLimiterRuleDeletion(t *testing.T) {
	defer trimLimits(nil)
	cfg := ruleCfg{ID: sniffTestID, UserID: 1438, UserSpeed: 1}
	cfg.limits = bindLimits(&cfg)
	addr, target, l := sniffTestRoute(t, cfg)
	client := sniffClient(t, addr)
	upstream, err := target.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	for _, c := range []net.Conn{client, upstream} {
		if _, err := c.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	lim := cfg.limits[0]
	awaitForward(t, time.Second, func() bool { return bucketLength(&lim.up) == 1 && bucketLength(&lim.down) == 1 })
	l.close()
	awaitForward(t, 200*time.Millisecond, func() bool { return l.active.Load() == 0 })
	assertReleased(t, cfg.UserID, cfg.ID)
}

func TestEgressSelectiveRevocation(t *testing.T) {
	for _, proto := range []string{"direct", "tls"} {
		t.Run(proto, func(t *testing.T) {
			target, _ := echoTCP(t)
			e := localEgress(t, proto, "fixture", []string{target}, false)
			first := localTestRule(t, []string{target})
			second := first
			second.ID = 2
			r := &syncResp{TunnelKey: "fixture", TunnelProto: proto, Rules: []ruleCfg{first, second}}
			if err := e.apply(r); err != nil {
				t.Fatal(err)
			}
			out := &outCfg{GroupID: 2, Proto: proto, Mux: proto == "tls", Key: r.TunnelKey, Addrs: []string{e.listeners[proto].Addr().String()}}
			trustTestEndpoints(t, out)
			initRoutes(t, false, ruleCfg{Out: out})
			dial := func(id uint) net.Conn {
				c, err := dialTunnel(out, tunnelHello{Rule: id, Target: target, Net: "tcp"})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close() })
				roundTripTunnel(t, c, []byte("before"))
				return c
			}
			gone, live := dial(1), dial(2)
			r.Rules = []ruleCfg{second}
			if err := e.apply(r); err != nil {
				t.Fatal(err)
			}
			closed := func(c net.Conn) {
				c.SetReadDeadline(time.Now().Add(time.Second))
				if n, err := c.Read(make([]byte, 1)); n != 0 || err == nil || errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("unauthorized connection remains", n, err)
				}
			}
			closed(gone)
			roundTripTunnel(t, live, []byte("unrelated rule updated"))
			e.stop()
			closed(live)
		})
	}
}

func TestProxyTrustAndSourceValidation(t *testing.T) {
	old := env.trustedProxies
	defer func() { env.trustedProxies = old }()
	env.trustedProxies = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	if trustedProxy("198.51.100.1:5") || !trustedProxy("[::ffff:192.0.2.9]:123") {
		t.Fatal("proxy trust")
	}
	for _, line := range []string{"PROXY TCP6 192.0.2.1 192.0.2.2 1 2\r\n", "PROXY TCP4 192.0.2.1 192.0.2.2 1 bad\r\n"} {
		if _, err := readPP(strings.NewReader(line)); err == nil {
			t.Fatal("invalid v1 accepted")
		}
	}
	for _, line := range [][]byte{[]byte("PROXY TCP6 ::ffff:192.0.2.1 ::1 1 2\r\n"), ppHeader(2, "192.0.2.1:1", "[::1]:2")} {
		if got, err := readPP(bytes.NewReader(line)); err != nil || got != "192.0.2.1:1" {
			t.Fatal(got, err)
		}
	}
	v2 := ppHeader(2, "192.0.2.1:1", "192.0.2.2:2")
	v2[12] = 0x22
	if _, err := readPP(bytes.NewReader(v2)); err == nil {
		t.Fatal("unknown command")
	}
	if _, err := readPP(bytes.NewReader(udpProxyHeader("192.0.2.1:1", "192.0.2.2:2"))); err == nil {
		t.Fatal("UDP header accepted on TCP")
	}
}

func splitHello(payload []byte, split int) []byte {
	record := func(p []byte) []byte {
		b := []byte{22, 3, 3, 0, 0}
		binary.BigEndian.PutUint16(b[3:], uint16(len(p)))
		return append(b, p...)
	}
	return append(record(payload[:split]), record(payload[split:])...)
}

func TestHeaderPolicyBoundaries(t *testing.T) {
	allow := &filterCfg{AllowedHost: []string{"ok.test"}}
	block := &filterCfg{BlockedHost: []string{"denied.test"}}
	if allow.permitsHost("evilok.test") || !allow.permitsHost("Sub.OK.TEST.") || block.permitsHost("denied.test.") {
		t.Fatal("domain boundary")
	}
	hello := []byte(sniffHello(t))[5:]
	for _, position := range []int{1, 3, 4, 50, len(hello) - 3} {
		raw := splitHello(hello, position)
		if tlsSNI(raw) != "denied.test" {
			t.Fatal("missing SNI", position)
		}
		if _, ok := screen(&relayTestConn{src: bytes.NewReader(raw)}, block, false); ok {
			t.Fatal("fragmented SNI accepted", position)
		}
		c, ok := screen(&relayTestConn{src: bytes.NewReader(raw)}, &filterCfg{AllowedHost: []string{"denied.test"}}, false)
		if !ok {
			t.Fatal("valid hello rejected")
		}
		if got, err := io.ReadAll(c); err != nil || !bytes.Equal(got, raw) {
			t.Fatal("modified records", err)
		}
	}
	if _, ok := screen(&relayTestConn{src: strings.NewReader("GET / HTTP/1.1\r\nHost: ok.test\r\nHost: bad.test\r\n\r\n")}, allow, false); ok {
		t.Fatal("ambiguous host")
	}
	response := make([]byte, 42)
	response[0] = 2
	response[3] = 38
	response[4] = 3
	response[5] = 3
	if !rejectHeader(bufio.NewReader(bytes.NewReader(splitHello(response, 4))), []int{1}) {
		t.Fatal("fragmented old ServerHello")
	}
	if !rejectHeader(bufio.NewReader(strings.NewReader("HTTP/1.")), []int{3}) {
		t.Fatal("partial HTTP response")
	}
}

func TestPublicOnlyAndLegacy(t *testing.T) {
	for _, addr := range []string{"127.0.0.1", "::ffff:127.0.0.1", "::1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "fc00::1"} {
		if publicAddress(net.ParseIP(addr)) {
			t.Fatal("nonpublic address")
		}
	}
	l := loopbackListener(t)
	if c, err := dialRuleTarget(context.Background(), "tcp", l.Addr().String(), true); err == nil {
		c.Close()
		t.Fatal("private target")
	}
	c, err := dialRuleTarget(context.Background(), "tcp", l.Addr().String(), false)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

func TestPlaintextHandshakeCompatibility(t *testing.T) {
	key := "fixture"
	ts := time.Now().Unix()
	n := freshNonce()
	modern := fmt.Sprintf("MUX %d %s %s", ts, n, muxNonceSig(key, ts, n))
	legacy := fmt.Sprintf("MUX %d %s", ts, muxSig(key, ts))
	if !verifyMux(modern, key, true) || verifyMux(modern, key, true) || !verifyMux(legacy, key, false) || verifyMux(legacy, key, true) {
		t.Fatal("MUX nonce or compatibility")
	}
	h := tunnelHello{TS: ts, Net: "tcp", Target: "localhost:123", Rule: 1, Nonce: freshNonce()}
	h.Sig = h.sign(key)
	if !h.verify(key) {
		t.Fatal("valid signature rejected")
	}
	h.Nonce = ""
	if h.verify(key) {
		t.Fatal("nonce downgrade")
	}
	for _, mux := range []bool{true, false} {
		target, _ := echoTCP(t)
		e := localEgress(t, "direct", key, []string{target}, false)
		out := &outCfg{Proto: "direct", Mux: mux, Key: key, NonceHello: true, GroupID: 7, Addrs: []string{e.listeners["direct"].Addr().String()}}
		initRoutes(t, false, ruleCfg{Out: out})
		for range 2 {
			c, err := dialTunnel(out, tunnelHello{Rule: 1, Target: target, Net: "tcp"})
			if err != nil {
				t.Fatal(err)
			}
			roundTripTunnel(t, c, []byte("payload"))
			c.Close()
		}
	}
}

// 同进程起真实入口、两跳 MUX 和 UDP 回显。每一跳只计它转发的应用数据。
func TestUDPRealChainAccounting(t *testing.T) {
	defer restoreTraffic(takeTraffic())
	target, seen := countedDatagramEcho(t)
	targets := []string{target}
	last := localEgress(t, "tls", "second", targets, false)
	middle := localEgress(t, "tls", "first", targets, false)
	hop := func(e *egress, group uint, key string) *outCfg {
		out := &outCfg{Proto: "tls", Key: key, Mux: true, GroupID: group, Addrs: []string{e.listeners["tls"].Addr().String()}}
		trustTestEndpoints(t, out)
		return out
	}
	first := hop(middle, 1, "first")
	second := hop(last, 2, "second")
	midRule := localTestRule(t, targets)
	midRule.Next = second
	if err := middle.apply(&syncResp{TunnelProto: "tls", TunnelKey: "first", Rules: []ruleCfg{midRule}}); err != nil {
		t.Fatal(err)
	}
	cfg := ruleCfg{ID: 1, Proto: "udp", Targets: targets, Out: first}
	initRoutes(t, false, cfg, midRule)
	_, entry := startFlowUDP(t, &cfg)
	src := listenFlowUDP(t)
	src.SetDeadline(time.Now().Add(3 * time.Second))
	var total int64
	var b [2048]byte
	for _, size := range []int{0, 1, 96, 1300, 1999} {
		msg := bytes.Repeat([]byte{byte(size)}, size)
		if _, err := src.WriteTo(msg, entry.LocalAddr()); err != nil {
			t.Fatal(err)
		}
		n, _, err := src.ReadFrom(b[:])
		if err != nil || !bytes.Equal(b[:n], msg) {
			t.Fatal("two hop payload", n, err)
		}
		total += int64(size) * 2 * 3
	}
	entry.Close()
	waitUDPDrain(t)
	if got := takeTraffic()[1]; got != total || seen.Load() != 5 {
		t.Fatal("payload billing", got, total, seen.Load())
	}
}

func TestUDPCancelDuringHandshake(t *testing.T) {
	ln := loopbackListener(t)
	out := &outCfg{Proto: "direct", GroupID: 1, Key: "fixture", Addrs: []string{ln.Addr().String()}}
	cfg := ruleCfg{ID: 1542, UserID: 1542, Proto: "udp", Targets: []string{"target.invalid:123"}, Out: out}
	initRoutes(t, false, cfg)
	l, entry := startFlowUDP(t, &cfg)
	client := listenFlowUDP(t)
	client.WriteTo([]byte("held"), entry.LocalAddr())
	ln.(*net.TCPListener).SetDeadline(time.Now().Add(time.Second))
	pending, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Close()
	pending.SetDeadline(time.Now().Add(time.Second))
	if _, err := readLine(pending, 1024); err != nil {
		t.Fatal(err)
	}
	entry.Close()
	awaitForward(t, 200*time.Millisecond, func() bool { return l.active.Load() == 0 })
	assertReleased(t, cfg.UserID, cfg.ID)
	if r := routeSnapshot(); len(r) != 1 || r[0].Active != 0 || r[0].ConsecutiveFailures != 0 {
		t.Fatal("cancel penalized or leaked", r)
	}
}

func TestUDPRevocationAfterDTLS(t *testing.T) {
	target, _ := countedDatagramEcho(t)
	e := localEgress(t, "direct", "fixture", []string{target}, true)
	out := &outCfg{GroupID: 1, Proto: "direct", Key: "fixture", UDPAddrs: []string{e.udp.Addr().String()}}
	initRoutes(t, false, ruleCfg{Proto: "udp", Out: out})
	c := openUDPPath(t, out, target, false)
	defer c.Close()
	if err := e.apply(&syncResp{TunnelProto: "direct", TunnelKey: "fixture", EnableUDP: true}); err != nil {
		t.Fatal(err)
	}
	waitUDPDrain(t)
	awaitForward(t, time.Second, func() bool {
		e.flowMu.Lock()
		defer e.flowMu.Unlock()
		return len(e.flows[1]) == 0
	})
}

func TestLimiterLiveRateChange(t *testing.T) {
	defer trimLimits(nil)
	cfg := ruleCfg{ID: sniffTestID, UserID: 1445, UserSpeed: 1}
	cfg.limits = bindLimits(&cfg)
	addr, target, _ := sniffTestRoute(t, cfg)
	c := sniffClient(t, addr)
	up, err := target.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	payload := bytes.Repeat([]byte("a"), 4096)
	if _, err := c.Write(payload); err != nil {
		t.Fatal(err)
	}
	awaitForward(t, time.Second, func() bool { return bucketLength(&cfg.limits[0].up) == 1 })
	cfg.UserSpeed = 0
	bindLimits(&cfg)
	up.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	got := make([]byte, len(payload))
	if _, err = io.ReadFull(up, got); err != nil || !bytes.Equal(got, payload) {
		t.Fatal("old flow did not resume", err)
	}
}

// 仅在回环由 Pion 自己生成首包，验证共享监听上的独立排队、关闭和代际交接。
func TestNativeQueueAndGeneration(t *testing.T) {
	l, err := listenNative(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		if c, _ := openDatagramContext(ctx, l.Addr().String(), "fixture"); c != nil {
			c.Close()
		}
	}()
	awaitForward(t, time.Second, func() bool { return len(l.pending) > 0 })
	raw, remote, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	p := raw.(*nativePeer)
	defer p.Close()
	cancel()
	<-clientDone
	p.SetReadDeadline(time.Now().Add(time.Second))
	var buf [8192]byte
	n, _, err := p.ReadFrom(buf[:])
	if err != nil || !dtlsStart(buf[:n]) || dtlsStart(buf[:n-1]) {
		t.Fatal("initial record", n, err)
	}
	for range 32 {
		l.dispatch(p.addr, buf[:n])
	}
	if p.queue.Count() != 16 || p.queue.Size() > 32<<10 {
		t.Fatal("setup queue", p.queue.Count(), p.queue.Size())
	}
	if !l.authenticated(remote) || l.authenticated(remote) {
		t.Fatal("invalid handshake state")
	}
	for p.queue.Count() > 0 {
		if _, _, err := p.ReadFrom(buf[:]); err != nil {
			t.Fatal(err)
		}
	}
	full := bytes.Repeat([]byte{1}, 8192)
	for range 256 {
		l.dispatch(p.addr, full)
	}
	if p.queue.Count() == 0 || p.queue.Size() > 128<<10 || p.queue.Count() >= 128 {
		t.Fatal("active byte cap")
	}
	addr := l.Addr().(*net.UDPAddr)
	l.Close()
	if _, _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatal("retired listener accepted", err)
	}
	if n, _, err := p.ReadFrom(buf[:]); err != nil || n != len(full) || !bytes.Equal(buf[:n], full) {
		t.Fatal("existing flow dropped", err)
	}
	p.Close()
	if _, _, err := p.ReadFrom(buf[:]); !errors.Is(err, net.ErrClosed) {
		t.Fatal("closed flow read", err)
	}
	next, err := listenNative(addr)
	if err != nil {
		t.Fatal("listener was not released", err)
	}
	next.Close()
}
