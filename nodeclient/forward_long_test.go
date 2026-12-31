package main

import (
	"io"
	"net"
	"os"
	"testing"
	"time"
)

// 在真实 90 秒空闲时限两侧都转发单向 UDP，验证目标观察到的 NAT 源地址保持一致。
func TestLongOneWayUDP(t *testing.T) {
	if os.Getenv("FWDPANEL_LONG_UDP") != "1" {
		t.Skip("set FWDPANEL_LONG_UDP=1 to run the 95 second test")
	}
	listen := func() *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	from, forward, target := listen(), listen(), listen()
	l := &ruleListener{id: 701, conns: map[io.Closer]struct{}{}}
	l.cfg.Store(&ruleCfg{ID: l.id, Proto: "udp", Targets: []string{target.LocalAddr().String()}})
	defer l.close()
	go l.serveUDP(forward)
	var first string
	var b [8]byte
	start := time.Now()
	var changed bool
	for i := 0; i <= 95; i++ {
		time.Sleep(time.Until(start.Add(time.Duration(i) * time.Second)))
		if _, err := from.WriteTo([]byte{byte(i)}, forward.LocalAddr()); err != nil {
			t.Fatal(err)
		}
		target.SetReadDeadline(time.Now().Add(time.Second))
		n, peer, err := target.ReadFrom(b[:])
		if err != nil || n != 1 || b[0] != byte(i) {
			t.Fatal(i, err, n, b)
		}
		if first == "" {
			first = peer.String()
		}
		if first != peer.String() && !changed {
			changed = true
			t.Logf("source changed at packet %d", i)
		}
	}
	if changed {
		t.Fatal("one-way UDP flow was recycled")
	}
	t.Log("96/96 delivered over 95 seconds, same source address")
}
