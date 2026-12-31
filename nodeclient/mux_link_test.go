package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/yamux"
)

func awaitMux(t *testing.T, why string, ready func() bool) {
	t.Helper()
	until := time.Now().Add(2 * time.Second)
	for !ready() {
		if time.Now().After(until) {
			t.Fatal(why)
		}
		time.Sleep(time.Millisecond)
	}
}

func muxFixture(t *testing.T) (*outCfg, tunnelHello, *muxEntry, *egress) {
	t.Helper()
	target, _ := echoTCP(t)
	e := localEgress(t, "tls", "spill", []string{target}, false)
	o := &outCfg{Proto: "tls", Key: "spill", GroupID: 1, NodeIDs: []uint{1}, Mux: true, Addrs: []string{e.listeners["tls"].Addr().String()}}
	trustTestEndpoints(t, o)
	initRoutes(t, true, ruleCfg{Out: o, Proto: "tcp"})
	return o, tunnelHello{Net: "tcp", Rule: 1, Target: target}, orderedRoutes[0].mux, e
}

func openMuxTest(t *testing.T, o *outCfg, h tunnelHello) (net.Conn, *yamux.Session) {
	t.Helper()
	c, err := dialTunnel(o, h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, c.(*tunnelConn).Conn.(*yamux.Stream).Session()
}

func checkMuxIdleNow(t *testing.T, e *muxEntry) {
	t.Helper()
	e.mu.Lock()
	active := e.trim != nil && e.trim.Stop()
	e.mu.Unlock()
	if !active {
		t.Fatal("missing idle check")
	}
	e.trimIdle()
}

func TestMuxSharedSpillDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, peer := net.Pipe()
		defer peer.Close()
		link, err := newMuxLink(client)
		if err != nil {
			t.Fatal(err)
		}
		defer link.Close()
		// 模拟一条活跃大流，补充拨号仍未完成。
		link.opening.Store(1)
		link.wire.record(&link.wire.out, 256<<10)
		dial := &muxDial{started: time.Now(), done: make(chan struct{})}
		entry := &muxEntry{links: []*muxLink{link}, dial: dial}
		waiting := func() int {
			entry.mu.Lock()
			defer entry.mu.Unlock()
			return dial.waiting
		}
		const count = 16
		result := make(chan *muxLink, count)
		join := func() {
			s, err := entry.session(t.Context(), nil, routeKey{})
			if err != nil {
				t.Error(err)
			}
			result <- s
		}
		go join()
		synctest.Wait()
		time.Sleep(muxSpillWait / 2)
		for range count - 1 {
			go join()
		}
		synctest.Wait()
		if len(result) != 0 || waiting() != count {
			t.Fatal("spill waiters did not share the dial")
		}
		time.Sleep(muxSpillWait / 2)
		synctest.Wait()
		if len(result) != count || waiting() != 0 {
			t.Fatal("late callers extended the shared spill wait")
		}
		for range count {
			if <-result != link {
				t.Fatal("lost the original connection")
			}
		}
		start := time.Now()
		join()
		if <-result != link || !time.Now().Equal(start) {
			t.Fatal("spent an additional spill wait")
		}
	})
}

func TestMuxBulkIsolationAndIdle(t *testing.T) {
	o, h, entry, _ := muxFixture(t)
	long, first := openMuxTest(t, o, h)
	small, same := openMuxTest(t, o, h)
	if first != same || !entry.ready() {
		t.Fatal("light traffic must share one session")
	}
	small.Close()
	roundTripTunnel(t, long, bytes.Repeat([]byte("bulk"), 128<<10))
	if entry.ready() {
		t.Fatal("active large transfer marked available for immediate use")
	}
	short, other := openMuxTest(t, o, h)
	if first == other {
		// 慢机上 80ms 之内建连可能来不及，不让测试依赖 TLS 握手速度。
		short.Close()
		awaitMux(t, "extra connection", func() bool {
			entry.mu.Lock()
			defer entry.mu.Unlock()
			return len(entry.links) >= 2
		})
		short, other = openMuxTest(t, o, h)
	}
	if first == other {
		t.Fatal("short traffic still shares congested transport")
	}
	roundTripTunnel(t, short, []byte("light"))
	checkMuxIdleNow(t, entry)
	checkMuxIdleNow(t, entry)
	if other.IsClosed() || first.IsClosed() {
		t.Fatal("active connections retired")
	}
	short.Close()
	awaitMux(t, "extra stream did not drain", func() bool { return other.NumStreams() == 0 })
	checkMuxIdleNow(t, entry)
	if other.IsClosed() {
		t.Fatal("retired on the first idle observation")
	}
	checkMuxIdleNow(t, entry)
	if !other.IsClosed() || first.IsClosed() {
		t.Fatal("idle retirement")
	}
	roundTripTunnel(t, long, []byte("still live"))
}

func TestMuxConcurrentBoundAndConfigDrain(t *testing.T) {
	o, h, entry, _ := muxFixture(t)
	var held []net.Conn
	for range muxPressure + 1 {
		c, _ := openMuxTest(t, o, h)
		held = append(held, c)
	}
	awaitMux(t, "concurrency did not activate second session", func() bool {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		return len(entry.links) >= 2
	})
	first, second := entry.links[0].Session, entry.links[1].Session
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			c, err := dialTunnel(o, h)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			s := c.(*tunnelConn).Conn.(*yamux.Stream).Session()
			if s != first && s != second {
				t.Error("third physical connection")
			}
			roundTripTunnel(t, c, []byte("parallel"))
		})
	}
	wg.Wait()
	// yamux.Close 先发送半关闭，等对端 FIN 返回才能确认第二条物理连接空闲。
	awaitMux(t, "secondary streams did not drain", func() bool { return second.NumStreams() == 0 })
	survivor, alt := openMuxTest(t, o, h)
	if alt != second {
		t.Fatal("overloaded primary chosen over idle secondary")
	}
	off := *o
	off.Mux = false
	watchEgress([]ruleCfg{{Out: &off, Proto: "tcp"}})
	roundTripTunnel(t, held[0], []byte("drain primary"))
	for _, c := range held {
		c.Close()
	}
	roundTripTunnel(t, survivor, []byte("drain secondary"))
	survivor.Close()
	if !first.IsClosed() || !second.IsClosed() || entry.refs.Load() != 0 {
		t.Fatal("leaked retired pool")
	}
}

func TestMuxSpillFailureIsLocal(t *testing.T) {
	o, h, entry, e := muxFixture(t)
	c, _ := openMuxTest(t, o, h)
	roundTripTunnel(t, c, bytes.Repeat([]byte("busy"), 128<<10))
	// 原有连接仍工作，出口暂时不能接受新的物理连接。
	e.selected.Store("")
	next, _ := openMuxTest(t, o, h)
	roundTripTunnel(t, next, []byte("fallback"))
	awaitMux(t, "failed expansion lacks cooldown", func() bool {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		return entry.dial == nil && entry.backoff > 0 && entry.retryAt.After(time.Now())
	})
	if m := routeSnapshot()[0]; m.ConsecutiveFailures != 0 || m.Selected != 2 {
		t.Fatal("expansion degraded route", m)
	}
	roundTripTunnel(t, c, []byte("still active"))
}

func TestMuxCancelBlockedSYN(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	wire := &muxWire{Conn: client}
	wire.live.received()
	session, err := yamux.Client(wire, muxConfig())
	if err != nil {
		t.Fatal(err)
	}
	link := &muxLink{Session: session, wire: wire, openSlots: make(chan struct{}, muxMaxOpening)}
	e := &muxEntry{links: []*muxLink{link}}
	e.refs.Store(1)
	defer e.release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		c, err := e.openStream(ctx, nil, routeKey{})
		if c != nil {
			c.Close()
		}
		result <- err
	}()
	awaitMux(t, "SYN did not block", func() bool { return wire.writing.Load() != 0 })
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled open still blocked")
	}
	// 允许 SYN 抵达，验证被取消的流自动关闭且没有目标握手数据。
	peer, err := yamux.Server(server, muxConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	limit, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	st, err := peer.AcceptStreamWithContext(limit)
	if err != nil {
		t.Fatal(err)
	}
	st.SetReadDeadline(time.Now().Add(time.Second))
	if n, err := st.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatal("orphan stream", n, err)
	}
	st.Close()
	awaitMux(t, "pending opens leaked", func() bool { return link.opening.Load() == 0 && len(link.openSlots) == 0 && session.NumStreams() == 0 })
	if session.IsClosed() {
		t.Fatal("canceled stream closed the physical connection")
	}
}

func TestMuxWarmBeforeNextSmallStream(t *testing.T) {
	out, h, entry, _ := muxFixture(t)
	c, s := openMuxTest(t, out, h)
	defer c.Close()
	payload := bytes.Repeat([]byte("bulk"), 128<<10)
	for range 6 {
		roundTripTunnel(t, c, payload)
	}
	awaitMux(t, "prewarmed transport", func() bool {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		return len(entry.links) >= 2
	})
	next, other := openMuxTest(t, out, h)
	defer next.Close()
	if s == other {
		t.Fatal("first short stream sent down busy path")
	}
	roundTripTunnel(t, next, []byte("small"))
}

func TestMuxBothBusyIsolationAndBound(t *testing.T) {
	out, h, entry, _ := muxFixture(t)
	count := func() int { entry.mu.Lock(); defer entry.mu.Unlock(); return len(entry.links) }
	// 将检测窗口与本机的实际拷贝速度分离，保证慢速竞态检测下也覆盖相同分支。
	markHeavy := func(n int) {
		entry.mu.Lock()
		wire := entry.links[n].wire
		entry.mu.Unlock()
		var window muxWindow
		wire.record(&window, 2<<20)
	}
	a, first := openMuxTest(t, out, h)
	markHeavy(0)
	awaitMux(t, "missing spare", func() bool { return count() == 2 })
	b, second := openMuxTest(t, out, h)
	if first == second {
		t.Fatal("busy primary selected")
	}
	markHeavy(0)
	markHeavy(1)
	awaitMux(t, "no spare for two busy transports", func() bool { return count() == 3 })
	small, third := openMuxTest(t, out, h)
	if first == third || second == third {
		t.Fatal("short request assigned to a busy session")
	}
	roundTripTunnel(t, small, []byte("third"))
	markHeavy(2)
	for range 12 {
		c, s := openMuxTest(t, out, h)
		if s != first && s != second && s != third {
			t.Fatal("unexpected fourth transport")
		}
		c.Close()
	}
	small.Close()
	b.Close()
	awaitMux(t, "streams didn't drain", func() bool { return second.NumStreams() == 0 && third.NumStreams() == 0 })
	checkMuxIdleNow(t, entry)
	if count() != 3 {
		t.Fatal("early retirement")
	}
	checkMuxIdleNow(t, entry)
	if count() != 1 || !second.IsClosed() || !third.IsClosed() {
		t.Fatal("idle transports leaked")
	}
	roundTripTunnel(t, a, []byte("active"))
}
