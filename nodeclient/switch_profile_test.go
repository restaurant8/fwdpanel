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

// 接受 TCP 但不给 TLS 响应，或在本机丢弃全部 DTLS 报文。只在握手前制造故障。
func weakSilentTCP(t *testing.T, closeEarly bool) (string, *atomic.Int64) {
	t.Helper()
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
			if closeEarly {
				c.Close()
				continue
			}
			wg.Go(func() { defer c.Close(); c.SetDeadline(time.Now().Add(10 * time.Second)); io.Copy(io.Discard, c) })
		}
	})
	t.Cleanup(func() { ln.Close(); wg.Wait() })
	return ln.Addr().String(), &accepted
}

func weakSilentUDP(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var packets atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		var b [2048]byte
		for {
			if _, _, err := pc.ReadFrom(b[:]); err != nil {
				return
			}
			packets.Add(1)
		}
	}()
	t.Cleanup(func() { pc.Close(); <-done })
	return pc.LocalAddr().String(), &packets
}

// 旧版和新版公用。持有的备用组有独立密钥和节点，确保不会误用主线路的认证或承载。
func weakSwitch(t *testing.T, mode string, bounded bool) {
	t.Helper()
	udp := mode == "dtls" || mode == "framed" || mode == "mixed"
	native := mode == "dtls" || mode == "mixed"
	count := 1
	if mode == "double" || mode == "reset" {
		count = 2
	}
	var target string
	var deliveries *atomic.Int64
	if udp {
		target, deliveries = countedDatagramEcho(t)
	} else {
		target, deliveries = echoTCP(t)
	}
	exit := localEgress(t, "tls", "standby", []string{target}, mode == "dtls")
	backup := &outCfg{Proto: "tls", Mux: mode != "tls", Key: "standby", GroupID: 2, NodeIDs: []uint{27}, Addrs: []string{exit.listeners["tls"].Addr().String()}}
	if mode == "dtls" {
		backup.UDPAddrs = []string{exit.udp.Addr().String()}
	}
	o := &outCfg{Proto: "tls", Mux: mode != "tls", Key: "main", GroupID: 1, Schedule: "latency", Fallback: backup}
	var hits []*atomic.Int64
	for i := 0; i < count; i++ {
		addr, n := weakSilentTCP(t, mode == "reset" && i == 1)
		o.Addrs = append(o.Addrs, addr)
		if native {
			var u string
			u, n = weakSilentUDP(t)
			o.UDPAddrs = append(o.UDPAddrs, u)
		}
		hits = append(hits, n)
	}
	trustTestEndpoints(t, o)
	trustTestEndpoints(t, backup)
	initRoutes(t, false, ruleCfg{Out: o, Proto: "both"})
	for i, r := range orderedRoutes {
		r.state.recordProbe(time.Now(), time.Duration(1+10*i)*time.Millisecond, true)
	}
	start := time.Now()
	if udp {
		openUDPPath(t, o, target, mode != "dtls").Close()
	} else {
		c, err := dialTunnel(o, tunnelHello{Rule: 1, Target: target, Net: "tcp"})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		roundTripTunnel(t, c, []byte("weak link test"))
		c.Close()
	}
	elapsed := time.Since(start)
	for _, n := range hits {
		if n.Load() == 0 {
			t.Fatal("missing initial attempt")
		}
	}
	until := time.Now().Add(time.Second)
	for {
		var active int64
		for _, r := range orderedRoutes {
			active += r.state.active.Load()
		}
		if active == 0 {
			break
		}
		if time.Now().After(until) {
			t.Fatal("route reservations not returned", active)
		}
		time.Sleep(time.Millisecond)
	}
	var selected uint64
	for _, m := range routeSnapshot() {
		if m.Backup {
			selected += m.Selected
		} else if m.Selected != 0 || bounded && m.ConsecutiveFailures != 0 && mode != "reset" {
			t.Fatalf("bad primary stats %+v", m)
		}
	}
	t.Logf("handoff mode=%s elapsed=%v delivered=%d selected=%d", mode, elapsed, deliveries.Load(), selected)
	if selected != 1 || deliveries.Load() != 1 || (bounded && elapsed > 3*time.Second) {
		t.Fatal("slow or duplicate delivery")
	}
}

func TestSwitchProfile(t *testing.T) {
	if os.Getenv("FWDPANEL_TEST_HANDOFF") != "1" {
		t.Skip("set FWDPANEL_TEST_HANDOFF=1 to measure primary/standby handoff")
	}
	for _, mode := range []string{"tls", "mux", "dtls", "framed", "mixed", "double", "reset"} {
		t.Run(mode, func(t *testing.T) { weakSwitch(t, mode, false) })
	}
}
