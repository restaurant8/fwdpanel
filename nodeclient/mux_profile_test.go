package main

import (
	"bytes"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 在每条物理连接的下行链路上对大块数据限速并注入确定性抖动。
// 代理只搬运 TLS 密文，不查看流 ID 或目标。两版用同一场景测量。
func TestMuxWeakProfile(t *testing.T) {
	if os.Getenv("FWDPANEL_TEST_MUX") != "1" {
		t.Skip("set FWDPANEL_TEST_MUX=1 to measure short streams under bulk transfer")
	}
	target, opens := echoTCP(t)
	e := localEgress(t, "tls", "shared", []string{target}, false)
	proxy := loopbackListener(t)
	dest := e.listeners["tls"].Addr().String()
	var dials atomic.Int64
	var wg sync.WaitGroup
	bulkStarted := make(chan struct{}, 1)
	wg.Go(func() {
		for {
			client, err := proxy.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			wg.Go(func() {
				defer client.Close()
				server, err := net.DialTimeout("tcp", dest, 2*time.Second)
				if err != nil {
					return
				}
				defer server.Close()
				wg.Go(func() {
					io.Copy(server, client)
					server.Close()
				})
				var buf [8192]byte
				tick := 0
				for {
					n, err := server.Read(buf[:])
					if n >= 1024 {
						select {
						case bulkStarted <- struct{}{}:
						default:
						}
						time.Sleep(time.Duration(1+tick%3) * time.Millisecond)
						tick++
					}
					if n > 0 {
						if _, writeErr := client.Write(buf[:n]); writeErr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			})
		}
	})
	t.Cleanup(func() { proxy.Close(); wg.Wait() })
	out := &outCfg{Proto: "tls", GroupID: 1, NodeIDs: []uint{1}, Key: "shared", Mux: true, Addrs: []string{proxy.Addr().String()}}
	trustTestEndpoints(t, out)
	initRoutes(t, true, ruleCfg{Out: out, Proto: "tcp"})
	h := tunnelHello{Rule: 1, Net: "tcp", Target: target}
	stream, err := dialTunnel(out, h)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	payload := bytes.Repeat([]byte("long"), 64<<10)
	roundTripTunnel(t, stream, payload)
	roundTripTunnel(t, stream, payload)
	const count = 30
	durations := make([]time.Duration, count)
	got := make([]byte, len(payload))
	for i := range count {
		select {
		case <-bulkStarted:
		default:
		}
		stream.SetDeadline(time.Now().Add(4 * time.Second))
		if n, err := stream.Write(payload); n != len(payload) || err != nil {
			t.Fatal("bulk write", n, err)
		}
		select {
		case <-bulkStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("no competing transfer")
		}
		start := time.Now()
		c, err := dialTunnel(out, h)
		if err != nil {
			t.Fatal(err)
		}
		roundTripTunnel(t, c, []byte("hello"))
		durations[i] = time.Since(start)
		c.Close()
		if _, err := io.ReadFull(stream, got); err != nil || !bytes.Equal(payload, got) {
			t.Fatal("bulk mismatch", i, err)
		}
	}
	slices.Sort(durations)
	if dials.Load() > 2 || opens.Load() != count+1 {
		t.Fatalf("unexpected dials=%d targets=%d", dials.Load(), opens.Load())
	}
	t.Logf("short samples=%d p50=%v p95=%v p99=%v bulk_bytes=%d physical=%d target=%d", count, durations[14], durations[28], durations[29], len(payload)*(count+2), dials.Load(), opens.Load())
}
