package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 第一个出口接受 TCP 后保持静默，另一个出口完整连到本机回显服务。
// 先前探测值固定为 1/30 ms，保证先选中已突然失效的一路。
func stalledRoute(t *testing.T, proto string, mux bool) (*outCfg, tunnelHello, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	target, opens := echoTCP(t)
	e := localEgress(t, proto, "local-only", []string{target}, false)
	ln := loopbackListener(t)
	var accepted atomic.Int64
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			wg.Go(func() { defer c.Close(); c.SetDeadline(time.Now().Add(12 * time.Second)); io.Copy(io.Discard, c) })
		}
	})
	t.Cleanup(func() { ln.Close(); wg.Wait() })
	kind := proto
	if proto == "http" {
		kind = "ws"
	}
	out := &outCfg{GroupID: 1, NodeIDs: []uint{1, 2}, Addrs: []string{ln.Addr().String(), e.listeners[kind].Addr().String()}, Key: "local-only", Proto: proto, Mux: mux, Schedule: "latency"}
	trustTestEndpoints(t, out)
	initRoutes(t, true, ruleCfg{Out: out})
	for i, r := range orderedRoutes {
		r.state.recordProbe(time.Now(), []time.Duration{time.Millisecond, 30 * time.Millisecond}[i], true)
	}
	return out, tunnelHello{Rule: 1, Target: target, Net: "tcp"}, &accepted, opens
}

// 可复现的同机对比，仅在显式要求时运行。耗时含选路、握手、目标连接和首包往返。
func TestForwardProfile(t *testing.T) {
	if os.Getenv("FWDPANEL_TEST_FORWARD") != "1" {
		t.Skip("set FWDPANEL_TEST_FORWARD=1 to measure local paths")
	}
	for _, mux := range []bool{true, false} {
		t.Run(fmt.Sprintf("stall_mux_%t", mux), func(t *testing.T) {
			out, h, accepted, opens := stalledRoute(t, "tls", mux)
			start := time.Now()
			c, err := dialTunnel(out, h)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			roundTripTunnel(t, c, []byte("echo"))
			t.Logf("stall mux=%t first_echo=%v stalled=%d target=%d", mux, time.Since(start), accepted.Load(), opens.Load())
			if accepted.Load() != 1 || opens.Load() != 1 {
				t.Fatal("unexpected dial count")
			}
		})
	}
	for _, path := range []struct {
		proto string
		mux   bool
	}{{"direct", false}, {"tls", false}, {"tls", true}, {"ws", true}, {"http", true}} {
		t.Run(fmt.Sprintf("steady_%s_%t", path.proto, path.mux), func(t *testing.T) {
			target, opens := echoTCP(t)
			e := localEgress(t, path.proto, "bench", []string{target}, false)
			kind := path.proto
			if kind == "http" {
				kind = "ws"
			}
			out := &outCfg{GroupID: 1, NodeIDs: []uint{1}, Addrs: []string{e.listeners[kind].Addr().String()}, Key: "bench", Proto: path.proto, Mux: path.mux}
			trustTestEndpoints(t, out)
			initRoutes(t, true, ruleCfg{Out: out})
			h := tunnelHello{Rule: 1, Target: target, Net: "tcp"}
			const count = 300
			sample := make([]time.Duration, count)
			for j := -10; j < count; j++ {
				start := time.Now()
				c, err := dialTunnel(out, h)
				if err != nil {
					t.Fatal(err)
				}
				roundTripTunnel(t, c, []byte("echo"))
				if j >= 0 {
					sample[j] = time.Since(start)
				}
				c.Close()
			}
			slices.Sort(sample)
			t.Logf("steady proto=%s mux=%t samples=%d p50=%v p95=%v p99=%v", path.proto, path.mux, count, sample[count/2-1], sample[count*95/100-1], sample[count*99/100-1])
			if opens.Load() != count+10 {
				t.Fatal("unexpected target dials", opens.Load())
			}
		})
	}
}

// 在内存连接上同时跑完两个方向，单独比较短流中继的堆分配。
type perfConn struct {
	net.Conn
	sent bool
}

func (c *perfConn) Read(b []byte) (int, error) {
	if c.sent {
		return 0, io.EOF
	}
	c.sent = true
	return copy(b, "payload"), nil
}
func (c *perfConn) Write(b []byte) (int, error) { return len(b), nil }
func (c *perfConn) Close() error                { return nil }
func (c *perfConn) CloseWrite() error           { return nil }

func BenchmarkForwardShort(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		relay(&perfConn{}, &perfConn{}, 1, nil)
	}
}
