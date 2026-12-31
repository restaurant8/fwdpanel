package main

import (
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 在已有业务流的 TLS 连接上暂停入口到出口方向的读取，TCP 仍接受本地写入。
// 旧版本的 OpenStream 也会立即成功，直到业务握手才发现线路无响应。
func idleHandoff(t *testing.T, quiet func(*muxEntry), enforce bool) {
	t.Helper()
	target := loopbackListener(t)
	var opens atomic.Int64
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			peer, err := target.Accept()
			if err != nil {
				return
			}
			opens.Add(1)
			wg.Go(func() { defer peer.Close(); peer.SetDeadline(time.Now().Add(50 * time.Second)); io.Copy(peer, peer) })
		}
	})
	address := target.Addr().String()
	out := localEgress(t, "tls", "first", []string{address}, false)
	alt := localEgress(t, "tls", "second", []string{address}, false)
	proxy := loopbackListener(t)
	var stalled atomic.Bool
	gate := make(chan struct{})
	resume := sync.OnceFunc(func() { close(gate) })
	touched := make(chan struct{}, 1)
	wg.Go(func() {
		for {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer c.Close()
				up, err := net.DialTimeout("tcp", out.listeners["tls"].Addr().String(), time.Second)
				if err != nil {
					return
				}
				defer up.Close()
				c.SetDeadline(time.Now().Add(45 * time.Second))
				up.SetDeadline(time.Now().Add(45 * time.Second))
				wg.Go(func() { io.Copy(c, up); c.Close() })
				buf := make([]byte, 32768)
				for {
					n, err := c.Read(buf)
					if err != nil {
						return
					}
					if stalled.Load() {
						select {
						case touched <- struct{}{}:
						default:
						}
						<-gate
					}
					if _, err = up.Write(buf[:n]); err != nil {
						return
					}
				}
			})
		}
	})
	t.Cleanup(func() {
		resume()
		proxy.Close()
		target.Close()
		wg.Wait()
	})
	primary := &outCfg{GroupID: 1, Proto: "tls", Key: "first", Mux: true, Addrs: []string{proxy.Addr().String()}, Fallback: &outCfg{GroupID: 2, Proto: "tls", Key: "second", Mux: true, Addrs: []string{alt.listeners["tls"].Addr().String()}}}
	trustTestEndpoints(t, primary)
	trustTestEndpoints(t, primary.Fallback)
	initRoutes(t, true, ruleCfg{Out: primary, Proto: "tcp"})
	hello := tunnelHello{Rule: 1, Target: address, Net: "tcp"}
	existing, err := dialTunnel(primary, hello)
	if err != nil {
		t.Fatal(err)
	}
	defer existing.Close()
	roundTripTunnel(t, existing, []byte("long connection"))
	stalled.Store(true)
	quiet(orderedRoutes[0].mux)
	start := time.Now()
	next, err := dialTunnel(primary, hello)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	roundTripTunnel(t, next, []byte("new connection"))
	elapsed := time.Since(start)
	select {
	case <-touched:
	default:
		t.Fatal("primary was not attempted")
	}
	rows := routeSnapshot()
	t.Logf("idle handoff elapsed=%v dials=%d primary=%d standby=%d", elapsed, opens.Load(), rows[0].Selected, rows[1].Selected)
	if rows[0].Selected != 1 || rows[1].Selected != 1 || opens.Load() != 2 {
		t.Fatal(rows)
	}
	stalled.Store(false)
	resume()
	roundTripTunnel(t, existing, []byte("long connection survived"))
	if enforce && (elapsed > 3*time.Second || opens.Load() != 2 || rows[0].ConsecutiveFailures != 0) {
		t.Fatalf("late handoff, repeated target request or false failure: elapsed=%v opens=%v stats=%+v", elapsed, opens.Load(), rows)
	}
	t.Logf("idle resumed, dials=%d", opens.Load())
}

func TestIdleHandoffProfile(t *testing.T) {
	if os.Getenv("FWDPANEL_TEST_HANDOFF") != "1" {
		t.Skip("set FWDPANEL_TEST_HANDOFF=1 to measure idle MUX handoff")
	}
	idleHandoff(t, func(*muxEntry) { time.Sleep(10500 * time.Millisecond) }, false)
}
