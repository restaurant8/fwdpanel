package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestUDPFlowQueue(t *testing.T) {
	var total atomic.Int64
	s := newUDPSession(&total)
	defer s.stop()
	var pkt [4]byte
	for i := range udpSetupPackets {
		binary.BigEndian.PutUint32(pkt[:], uint32(i))
		if !s.enqueue(pkt[:]) {
			t.Fatal("setup packet dropped", i)
		}
	}
	if s.enqueue(nil) || total.Load() != udpSetupPackets*udpSmall {
		t.Fatal("unbounded setup", total.Load())
	}
	up, other := net.Pipe()
	defer other.Close()
	if !s.attach(up) {
		t.Fatal("attach")
	}
	for i := range udpSetupPackets {
		p := s.dequeue()
		if binary.BigEndian.Uint32(p.data[udpHeadroom:]) != uint32(i) {
			t.Fatal("packet replaced or reordered", i)
		}
		p.release()
	}
	for i := range udpActivePackets {
		if !s.enqueue(nil) {
			t.Fatal("empty packet dropped", i)
		}
	}
	if s.enqueue(nil) || total.Load() != udpActivePackets*udpSmall {
		t.Fatal("unbounded steady queue", total.Load())
	}
	s.stop()
	if total.Load() != 0 || s.enqueue(nil) || s.dequeue() != nil || s.attach(other) {
		t.Fatal("closed queue still active", total.Load())
	}
}

func TestUDPFlowBudgets(t *testing.T) {
	var total atomic.Int64
	a, b := newUDPSession(&total), newUDPSession(&total)
	defer a.stop()
	defer b.stop()
	packet := make([]byte, 65507)
	n := udpSessionBytes / (udpHeadroom + len(packet))
	for i := range n {
		if !a.enqueue(packet) {
			t.Fatal(i)
		}
	}
	if a.enqueue(packet) || total.Load() > udpSessionBytes {
		t.Fatal("session budget exceeded", total.Load())
	}
	// 模拟同一套接字的其余会话占满待发额度。一个会话释放后其他会话能立刻接收。
	reserved := udpSocketBytes - total.Load()
	total.Add(reserved)
	if b.enqueue(nil) {
		t.Fatal("socket budget exceeded")
	}
	a.stop()
	if !b.enqueue(nil) {
		t.Fatal("socket budget not released")
	}
	b.stop()
	if total.Add(-reserved) != 0 {
		t.Fatal("socket accounting leaked", total.Load())
	}
}

func TestUDPFlowConcurrentClose(t *testing.T) {
	var total atomic.Int64
	for range 32 {
		s := newUDPSession(&total)
		var wg sync.WaitGroup
		wg.Go(func() {
			for range 512 {
				s.enqueue(nil)
			}
		})
		wg.Go(func() {
			for {
				p := s.dequeue()
				if p == nil {
					return
				}
				p.release()
			}
		})
		wg.Go(s.stop)
		s.stop()
		wg.Wait()
		if total.Load() != 0 {
			t.Fatal("unreleased packet memory", total.Load())
		}
	}
}

func TestUDPFlowSocketCleanup(t *testing.T) {
	for _, pp := range []int{0, 3} {
		target, from := listenFlowUDP(t), listenFlowUDP(t)
		id := uint(881 + pp)
		l, entry := startFlowUDP(t, &ruleCfg{ID: id, Proto: "udp", Targets: []string{target.LocalAddr().String()}, SendPP: pp, ConnLimit: 1})
		var header []byte
		if pp == 3 {
			header = udpProxyHeader(from.LocalAddr().String(), entry.LocalAddr().String())
		}
		target.SetDeadline(time.Now().Add(2 * time.Second))
		from.SetDeadline(time.Now().Add(2 * time.Second))
		used := func() int64 { trafficMu.Lock(); defer trafficMu.Unlock(); return traffic[id] }
		before := used()
		var sizeSum int64
		var buf [2048]byte
		for _, size := range []int{0, 1, 256, 257, 1536, 1537} {
			payload := bytes.Repeat([]byte{byte(size)}, size)
			if _, err := from.WriteTo(payload, entry.LocalAddr()); err != nil {
				t.Fatal(err)
			}
			n, remote, err := target.ReadFrom(buf[:])
			if err != nil || !bytes.Equal(buf[:n], append(bytes.Clone(header), payload...)) {
				t.Fatal(pp, size, n, err)
			}
			if _, err := target.WriteTo(payload, remote); err != nil {
				t.Fatal(err)
			}
			n, _, err = from.ReadFrom(buf[:])
			if err != nil || !bytes.Equal(buf[:n], payload) {
				t.Fatal(pp, size, n, err)
			}
			sizeSum += 2 * int64(size)
		}
		if l.active.Load() != 1 {
			t.Fatal("expected one UDP session")
		}
		// 仅关闭监听套接字，模拟智能绑定调整，规则本身仍然存在。
		entry.Close()
		until := time.Now().Add(time.Second)
		for l.active.Load() != 0 && time.Now().Before(until) {
			time.Sleep(time.Millisecond)
		}
		if l.active.Load() != 0 || used()-before != sizeSum {
			t.Fatal("stale admission or incorrect payload accounting", l.active.Load(), used()-before, sizeSum)
		}
	}
}

func TestUDPFlowFrameBounds(t *testing.T) {
	for _, n := range []int{0, 1, udpMaxSize + 3} {
		if err := sendPacket(io.Discard, make([]byte, n), true); !errors.Is(err, io.ErrShortBuffer) {
			t.Fatal(n, err)
		}
	}
	if _, err := readFrame(bytes.NewReader([]byte{0, 3, 1}), make([]byte, 3)); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
}

// 实际 UDP 入口经原生 DTLS 或复用 TLS 隧道回显空数据报、短包和普通 MTU 包。
func TestUDPFlowTunnel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		native bool
	}{{"native", true}, {"framed", false}} {
		t.Run(tc.name, func(t *testing.T) {
			target, seen := countedDatagramEcho(t)
			e := localEgress(t, "tls", "payload", []string{target}, true)
			o := &outCfg{GroupID: 1, Proto: "tls", Key: "payload", Mux: true, Addrs: []string{e.listeners["tls"].Addr().String()}}
			trustTestEndpoints(t, o)
			if tc.native {
				o.UDPAddrs = []string{e.udp.Addr().String()}
			}
			cfg := ruleCfg{ID: 1, Proto: "udp", Targets: []string{target}, Out: o}
			initRoutes(t, false, cfg)
			var total int64
			for _, pp := range []int{0, 3} {
				src := listenFlowUDP(t)
				rule := cfg
				rule.SendPP = pp
				_, entry := startFlowUDP(t, &rule)
				var header []byte
				if pp != 0 {
					header = udpProxyHeader(src.LocalAddr().String(), entry.LocalAddr().String())
				}
				sent := [][]byte{nil, {1}, bytes.Repeat([]byte{9}, 256), bytes.Repeat([]byte{10}, 257), bytes.Repeat([]byte{11}, 1200)}
				var buf [2048]byte
				src.SetDeadline(time.Now().Add(3 * time.Second))
				for i, p := range sent {
					if _, err := src.WriteTo(p, entry.LocalAddr()); err != nil {
						t.Fatal(pp, i, err)
					}
					n, _, err := src.ReadFrom(buf[:])
					if err != nil || !bytes.Equal(buf[:n], append(bytes.Clone(header), p...)) {
						t.Fatal(pp, i, n, err)
					}
					total++
				}
				if seen.Load() != total {
					t.Fatal(seen.Load(), total)
				}
			}
		})
	}
}
