package main

import (
	"fmt"
	"net"
	"testing"
	"time"
)

// 先让一台已认证的反向出口在 REV 确认后停止回应，随后第二台正常连入。
// 备用组与反向组密钥不同。撤销反向授权后，只能接受合规的正向备用线路。
func TestReverseSilentPeerAndRevocation(t *testing.T) {
	startTCP, startUDP := tcpConns.Load(), udpConns.Load()
	t.Cleanup(func() {
		before := time.Now()
		for tcpConns.Load() != startTCP || udpConns.Load() != startUDP {
			if time.Since(before) > 2*time.Second {
				t.Fatalf("leaking sessions tcp=%d->%d udp=%d->%d", startTCP, tcpConns.Load(), startUDP, udpConns.Load())
			}
			time.Sleep(time.Millisecond)
		}
		t.Log("relay drain", startTCP, startUDP, time.Since(before))
	})
	ctl := localService(t)
	target, opens := echoTCP(t)
	u, packets := countedDatagramEcho(t)
	targets := []string{target, u}
	main := localEgress(t, "tls", "behind", targets, false)
	spare := localEgress(t, "tls", "standby", targets, false)
	ln := loopbackListener(t)
	addr := ln.Addr().String()
	ctl.in.revPort = ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	ctl.in.repairBindings()
	if ctl.in.reversePort() == 0 {
		t.Fatal("no reverse listener")
	}
	own := localTestPin(t)
	backup := &outCfg{GroupID: 87, Proto: "tls", Key: "standby", Addrs: []string{spare.listeners["tls"].Addr().String()}}
	trustTestEndpoints(t, backup)
	o := &outCfg{GroupID: 86, Proto: "tls", Reverse: true, Key: "behind", Fallback: backup, peers: compilePins(map[uint]string{1: own})}
	rules := []ruleCfg{{Out: o, Proto: "both"}}
	initRoutes(t, true, rules...)
	watchReverse(rules)
	defer watchReverse(nil)
	c, err := dialTransportBefore(&outCfg{Proto: "tls"}, routeKey{addr: addr, pins: own}, time.Now().Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ts := time.Now().Unix()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := fmt.Fprintf(c, "REV %d %d %s\n", o.GroupID, ts, revSig(o.Key, o.GroupID, ts)); err != nil {
		t.Fatal(err)
	}
	if reply, err := readTunnelReply(c, 256); err != nil || reply != "OK" {
		t.Fatal(reply, err)
	}
	c.SetDeadline(time.Time{})
	wait := func(n int) []*reverseSession {
		t.Helper()
		limit := time.Now().Add(2 * time.Second)
		for {
			sessions := reverseChoices(o)
			if len(sessions) == n {
				return sessions
			}
			if time.Now().After(limit) {
				t.Fatalf("want %d sessions, have %d", n, len(sessions))
			}
			time.Sleep(time.Millisecond)
		}
	}
	blocked := wait(1)[0]
	blocked.wire.live.last.Store(-int64(muxIdleVerify))
	open := func(reverse bool) net.Conn {
		t.Helper()
		conn, err := dialTunnel(o, tunnelHello{Rule: 1, Net: "tcp", Target: target})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if (conn.(*tunnelConn).counter == &reverseActive) != reverse {
			t.Fatal("wrong winner", reverse)
		}
		roundTripTunnel(t, conn, []byte("echo"))
		return conn
	}
	start := time.Now()
	standby := open(false)
	defer standby.Close()
	if time.Since(start) > 3*time.Second {
		t.Fatal("stuck waiting for silent reverse session")
	}
	main.setReverse(&syncResp{Reverse: []string{addr}, ReversePins: map[string]string{addr: own}, TunnelKey: o.Key, GroupID: o.GroupID})
	defer main.setReverse(&syncResp{})
	wait(2)
	live := open(true)
	openUDPPath(t, o, u, true).Close()
	roundTripTunnel(t, standby, []byte("existing fallback stream"))
	roundTripTunnel(t, live, []byte("live after UDP"))
	live.Close()
	watchReverse(nil)
	wait(0)
	open(false).Close()
	if opens.Load() != 3 || packets.Load() != 1 || routeSnapshot()[0].Selected != 2 {
		t.Fatal("wrong totals", opens.Load(), packets.Load(), routeSnapshot())
	}
}

func TestMuxTrafficWindowAfterQuiet(t *testing.T) {
	var w muxWire
	slot := muxWindow{start: time.Now().Add(-2 * time.Second), bytes: 128 << 10}
	w.record(&slot, 128<<10)
	if w.busy(time.Now()) {
		t.Fatal("counted old traffic")
	}
	w.record(&slot, 128<<10)
	if !w.busy(time.Now()) {
		t.Fatal("missed fresh pressure")
	}
}
