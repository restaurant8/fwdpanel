package main

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"
)

func TestControlBackoff(t *testing.T) {
	var retry retryBackoff
	for i := 0; i < 300; i++ {
		delay := retry.next()
		bound := time.Second << min(i, 4)
		if delay < bound*3/4 || delay >= bound {
			t.Fatal(i, delay)
		}
	}
}

func TestLossWindow(t *testing.T) {
	w := lossWindow{}
	now := time.Now()
	w.recordLoss(now, 0)
	if _, n := w.lossStats(now); n != 0 {
		t.Fatal("unsupported peer counted as loss")
	}
	w.recordLoss(now, 0b1011)
	w.recordLoss(now, 0)
	if pct, n := w.lossStats(now); pct != 62.5 || n != 8 {
		t.Fatal(pct, n)
	}
	for i := 0; i < 5; i++ {
		w.recordLoss(now, 0b1111)
	}
	if pct, n := w.lossStats(now); pct != 0 || n != 20 {
		t.Fatal(pct, n)
	}
	if _, n := w.lossStats(now.Add(46 * time.Second)); n != 0 {
		t.Fatal("expired loss sample")
	}
	if handleLossProbe(nil, []byte("request")) || handleLossProbe(nil, []byte(lossTag+"\x05")) {
		t.Fatal("bad input accepted")
	}
}

// 用真实的 DTLS 连接，仅在测试的接收端丢掉一份已解密的回包。
type lossTestConn struct {
	net.Conn
	index int
	reads int
}

func (c *lossTestConn) Read(p []byte) (int, error) {
	for c.reads < lossBurst {
		n, err := c.Conn.Read(p)
		if err != nil {
			return n, err
		}
		c.reads++
		if lossIndex(p[:n]) != c.index {
			return n, nil
		}
	}
	return 0, context.DeadlineExceeded
}

func TestLossOnDTLS(t *testing.T) {
	t.Setenv("LOCAL_DEMO", "1")
	const key = "loopback-probe"
	e := &egress{}
	e.cfg.Store(&egressCfg{key: key})
	e.setUDP(-1, key)
	if e.udpPort == 0 {
		t.Fatal("no UDP listener")
	}
	defer e.setUDP(0, "")
	for _, drop := range []int{-1, 1} {
		deadline := time.Now().Add(3 * time.Second)
		c, err := openDatagram(fmt.Sprintf("127.0.0.1:%d", e.udpPort), key, deadline)
		if err != nil {
			t.Fatal(err)
		}
		s := new(routeState)
		wrapped := &lossTestConn{Conn: c, index: drop}
		measureLoss(wrapped, s, deadline)
		c.Close()
		expected := 0.0
		if drop >= 0 {
			expected = 25
		}
		if pct, n := s.lossStats(time.Now()); n != 4 || pct != expected || wrapped.reads != 4 {
			t.Fatal(drop, pct, n, wrapped.reads)
		}
	}
}
