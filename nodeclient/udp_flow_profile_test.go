package main

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"os"
	"slices"
	"testing"
	"time"
)

func listenFlowUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func startFlowUDP(t *testing.T, cfg *ruleCfg) (*ruleListener, *net.UDPConn) {
	t.Helper()
	pc := listenFlowUDP(t)
	l := &ruleListener{id: cfg.ID, conns: map[io.Closer]struct{}{}, pcs: map[string]net.PacketConn{"": pc}}
	l.cfg.Store(cfg)
	finished := make(chan struct{})
	go func() { defer close(finished); l.serveUDP(pc) }()
	t.Cleanup(func() {
		l.close()
		<-finished
		end := time.Now().Add(time.Second)
		for l.active.Load() != 0 {
			if time.Now().After(end) {
				t.Error("UDP session was not released")
				break
			}
			time.Sleep(time.Millisecond)
		}
	})
	return l, pc
}

// 在真正的 UDP 入口与回显目标之间推迟隧道 TLS 握手。期间每 0.5 毫秒
// 发送一个有编号的小包，测量实际收到的包数和恢复后的稳态延迟。
func TestUDPFlowBurstProfile(t *testing.T) {
	if os.Getenv("FWDPANEL_TEST_UDP_BURST") != "1" {
		t.Skip("set FWDPANEL_TEST_UDP_BURST=1 to measure UDP setup burst")
	}
	const count, steady = 256, 100
	const gate = 200 * time.Millisecond
	target, seen := countedDatagramEcho(t)
	ln := loopbackListener(t)
	e := localEgress(t, "tls", "burst", []string{target}, false)
	server, err := nodeServerTLS(nil, func(pin string) bool { return e.cfg.Load().tlsClients[pin] })
	if err != nil {
		t.Fatal(err)
	}
	o := &outCfg{GroupID: 1, Proto: "tls", Key: "burst", Mux: true, Addrs: []string{ln.Addr().String()}}
	trustTestEndpoints(t, o)
	cfg := ruleCfg{ID: 1, Proto: "udp", Targets: []string{target}, Out: o}
	initRoutes(t, false, cfg)
	_, entry := startFlowUDP(t, &cfg)
	src := listenFlowUDP(t)
	send := func(i int) {
		var msg [96]byte
		binary.BigEndian.PutUint32(msg[:], uint32(i))
		if _, err := src.WriteTo(msg[:], entry.LocalAddr()); err != nil {
			t.Fatal(err)
		}
	}
	read := func() (int, error) {
		var p [128]byte
		n, _, err := src.ReadFrom(p[:])
		if err != nil {
			return 0, err
		}
		if n != 96 || !bytes.Equal(p[4:n], make([]byte, 92)) {
			t.Fatalf("invalid reply length %d or content", n)
		}
		return int(binary.BigEndian.Uint32(p[:4])), nil
	}
	send(0)
	ln.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Now()
	for i := 1; i < count; i++ {
		time.Sleep(time.Until(start.Add(time.Duration(i) * 500 * time.Microsecond)))
		send(i)
	}
	time.Sleep(time.Until(start.Add(gate)))
	resumed := time.Now()
	go e.handle(tls.Server(c, server))
	src.SetReadDeadline(resumed.Add(time.Second))
	var first, last time.Duration
	received := 0
	for received < count {
		id, err := read()
		if err != nil {
			if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
				break
			}
			t.Fatal(err)
		}
		if id != received {
			t.Fatalf("got id=%d want=%d", id, received)
		}
		received++
		last = time.Since(resumed)
		if received == 1 {
			first = last
		}
	}
	var timing [steady]time.Duration
	src.SetReadDeadline(time.Now().Add(4 * time.Second))
	for i := range steady {
		now := time.Now()
		send(count + i)
		got, err := read()
		if err != nil || got != count+i {
			t.Fatal("steady reply", got, err)
		}
		timing[i] = time.Since(now)
	}
	slices.Sort(timing[:])
	t.Logf("gate=%v burst=%d/%d target=%d first_after_gate=%v last_after_gate=%v steady=%d p50=%v p95=%v p99=%v", resumed.Sub(start), received, count, seen.Load()-steady, first, last, steady, timing[49], timing[94], timing[98])
	if received != count || seen.Load() != count+steady {
		t.Fatal("UDP burst lost or duplicated")
	}
}

// 使用同一接收缓冲区从字节流读取短帧，单独测量分帧的分配和耗时。
func BenchmarkUDPFlowFrame(b *testing.B) {
	var data [98]byte
	data[1] = 96
	buf := make([]byte, udpMaxSize)
	var in bytes.Reader
	b.ReportAllocs()
	for b.Loop() {
		in.Reset(data[:])
		n, err := readFrame(&in, buf)
		if n != 96 || err != nil {
			b.Fatal(n, err)
		}
	}
}
