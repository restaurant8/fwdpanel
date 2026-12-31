package main

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

func TestStalledPrimarySwitch(t *testing.T) {
	for _, mode := range []string{"tls", "mux", "dtls", "framed", "mixed", "double", "reset"} {
		t.Run(mode, func(t *testing.T) { weakSwitch(t, mode, true) })
	}
}

func TestIdleMuxHandoff(t *testing.T) {
	idleHandoff(t, func(e *muxEntry) {
		// 等待原来那条连接的流控帧读完，再模拟一段静默。
		time.Sleep(20 * time.Millisecond)
		e.mu.Lock()
		defer e.mu.Unlock()
		e.links[0].wire.live.last.Store(int64(time.Since(muxLiveClock) - muxIdleVerify - time.Second))
	}, true)
}

// 多个请求在同一静默会话上只发一次 Ping。一个等待者超时不影响其他等待者。
func TestSharedIdleCheck(t *testing.T) {
	raw, server := net.Pipe()
	defer server.Close()
	counted := &muxPingCounter{Conn: raw}
	session, err := yamux.Client(counted, muxConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	var life muxLiveness
	life.last.Store(-int64(muxIdleVerify))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	first, abandon := context.WithCancel(ctx)
	defer abandon()
	result := make(chan error, 1)
	go func() { result <- life.verify(first, session) }()
	limit := time.Now().Add(time.Second)
	for counted.writes.Load() == 0 {
		if time.Now().After(limit) {
			t.Fatal("missing ping")
		}
		time.Sleep(time.Millisecond)
	}
	var wait sync.WaitGroup
	for range 16 {
		wait.Go(func() {
			if err := life.verify(ctx, session); err != nil {
				t.Error(err)
			}
		})
	}
	abandon()
	if !errors.Is(<-result, context.Canceled) {
		t.Fatal("canceled caller still waiting")
	}
	other, err := yamux.Server(server, muxConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	wait.Wait()
	if err := life.verify(ctx, session); err != nil || life.stale(time.Now()) || counted.writes.Load() != 1 {
		t.Fatal("unexpected repeated Ping", err, counted.writes.Load())
	}
}

type muxPingCounter struct {
	net.Conn
	writes atomic.Int64
}

func (c *muxPingCounter) Write(p []byte) (int, error) { c.writes.Add(1); return c.Conn.Write(p) }

// 主线路已接受目标请求后，即使响应很慢，也不能让备用线路并发请求相同目标。
func TestNoHedgeAfterRequest(t *testing.T) {
	target, opens := echoTCP(t)
	alt := localEgress(t, "direct", "second", []string{target}, false)
	ln := loopbackListener(t)
	done := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(3 * time.Second))
		line, err := readLine(c, 1024)
		if err != nil || !strings.Contains(line, target) {
			done <- errors.New("missing target")
			return
		}
		time.Sleep(465 * time.Millisecond)
		_, err = io.WriteString(c, "ERR local refusal\n")
		done <- err
	}()
	main := &outCfg{Proto: "direct", Key: "primary", GroupID: 1, Addrs: []string{ln.Addr().String()}, Fallback: &outCfg{Proto: "direct", Key: "second", GroupID: 2, Addrs: []string{alt.listeners["direct"].Addr().String()}}}
	initRoutes(t, false, ruleCfg{Out: main})
	c, err := dialTunnel(main, tunnelHello{Rule: 1, Net: "tcp", Target: target})
	if c != nil {
		c.Close()
	}
	if serverErr := <-done; serverErr != nil {
		t.Fatal(serverErr)
	}
	if err == nil || errors.Is(err, errNoEgress) || opens.Load() != 0 {
		t.Fatal("target denial retried", err, opens.Load())
	}
	for _, row := range routeSnapshot() {
		if row.Selected != 0 || row.ConsecutiveFailures != 0 || row.Active != 0 {
			t.Fatal(row)
		}
	}
}

func TestHandoffDelayFollowsTransport(t *testing.T) {
	o := sampleOut()
	initRoutes(t, true, ruleCfg{Out: o, Proto: "both"})
	for _, udp := range []bool{false, true} {
		for _, tc := range []struct {
			lat, jit float64
			ms       int
		}{{0, 0, 350}, {10, 1, 200}, {90, 50, 380}, {350, 80, 750}} {
			for _, r := range orderedRoutes {
				if r.id.udp != udp {
					continue
				}
				r.state.latency, r.state.jitter = tc.lat, tc.jit
				r.state.lastDelay = time.Now()
			}
			a, ok := reserveRoute(o, nil, udp)
			if !ok {
				t.Fatal("missing route")
			}
			a.discard()
			if a.secondDelay != time.Duration(tc.ms)*time.Millisecond {
				t.Fatal("unexpected handoff", udp, tc, a.secondDelay)
			}
		}
	}
}
