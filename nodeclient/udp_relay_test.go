package main

import (
	"bytes"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
)

// 模拟内核根据路径 MTU 拒绝过长的单个数据报。
type udpMTUConn struct{ net.Conn }

func (c udpMTUConn) Write(p []byte) (int, error) {
	if len(p) > 4 {
		return 0, &net.OpError{Op: "write", Net: "udp", Err: syscall.EMSGSIZE}
	}
	return c.Conn.Write(p)
}

func TestUDPRelayPathMTU(t *testing.T) {
	a, tunnel := net.Pipe()
	up, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	a.SetDeadline(time.Now().Add(time.Second))
	b.SetDeadline(time.Now().Add(time.Second))
	defer restoreTraffic(takeTraffic())
	done := make(chan struct{})
	go func() {
		defer close(done)
		relayUDP(udpMTUConn{tunnel}, udpMTUConn{up}, 1, false)
	}()
	for _, pair := range [][2]net.Conn{{a, b}, {b, a}} {
		for _, p := range []string{"oversize", "next"} {
			if _, err := pair[0].Write([]byte(p)); err != nil {
				t.Fatal(err)
			}
		}
		var buf [32]byte
		if n, err := pair[1].Read(buf[:]); err != nil || string(buf[:n]) != "next" {
			t.Fatal(n, err)
		}
	}
	a.Close()
	<-done
	if got := takeTraffic()[1]; got != 8 {
		t.Fatal("incorrect billing after UDP write error", got)
	}
}

func TestUDPRelayFrames(t *testing.T) {
	var wire bytes.Buffer
	var sent [][]byte
	for _, size := range []int{0, 1, 96, 4094, 4095, udpMaxSize, 0, 1536} {
		p := bytes.Repeat([]byte{byte(size)}, size)
		if err := writeFrame(&wire, p); err != nil {
			t.Fatal(err)
		}
		sent = append(sent, p)
	}
	for _, src := range []io.Reader{
		bytes.NewReader(wire.Bytes()),
		iotest.OneByteReader(bytes.NewReader(wire.Bytes())),
		iotest.DataErrReader(bytes.NewReader(wire.Bytes())),
	} {
		r := newUDPReader(src, true, udpDTLSPayload)
		for _, p := range sent {
			got, err := r.next()
			if err != nil || !bytes.Equal(got, p) {
				t.Fatal("frame boundary", len(p), len(got), err)
			}
		}
		if _, err := r.next(); err != io.EOF {
			t.Fatal("expected EOF", err)
		}
	}
	for _, truncated := range [][]byte{{0}, {0, 2, 1}, {255, 255}, {255, 255, 1}} {
		r := newUDPReader(bytes.NewReader(truncated), true, udpDTLSPayload)
		if p, err := r.next(); err != io.ErrUnexpectedEOF || len(p) != 0 {
			t.Fatal("partial frame", len(p), err)
		}
	}
}

// 模拟复用流的本地 FIN，Close 不会中止仍在等待读取的方向。
type udpHalfClosed struct{ net.Conn }

func (udpHalfClosed) Close() error { return nil }

func TestUDPRelayHalfClose(t *testing.T) {
	for _, side := range []string{"entry", "exit"} {
		t.Run(side, func(t *testing.T) {
			tun, peer := net.Pipe()
			defer tun.Close()
			defer peer.Close()
			done := make(chan struct{})
			if side == "entry" {
				s := newUDPSession(new(atomic.Int64))
				s.attach(udpHalfClosed{tun})
				go func() {
					defer close(done)
					readFrame(tun, make([]byte, 32))
				}()
				s.stop()
			} else {
				up, target := net.Pipe()
				defer up.Close()
				go func() {
					defer close(done)
					relayUDP(udpHalfClosed{tun}, up, 1, true)
				}()
				target.Close()
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("blocked read on a locally closed UDP stream")
			}
		})
	}
}

// 两端共同验证原生数据报的边界。超过接收上限、或转义后超限的单个包
// 不能被截断发送、计入已转发流量，也不能导致下一包换用新的会话。
func TestUDPRelayDTLSBounds(t *testing.T) {
	target, src := listenFlowUDP(t), listenFlowUDP(t)
	dst := target.LocalAddr().String()
	e := localEgress(t, "direct", "bounds", []string{dst}, true)
	out := &outCfg{GroupID: 1, Key: "bounds", Proto: "direct", UDPAddrs: []string{e.udp.Addr().String()}}
	cfg := &ruleCfg{ID: 1, Proto: "udp", Targets: []string{dst}, Out: out}
	initRoutes(t, false, *cfg)
	_, entry := startFlowUDP(t, cfg)
	defer restoreTraffic(takeTraffic())
	target.SetDeadline(time.Now().Add(3 * time.Second))
	src.SetDeadline(time.Now().Add(3 * time.Second))
	send := func(from *net.UDPConn, to net.Addr, msg []byte) {
		t.Helper()
		if _, err := from.WriteTo(msg, to); err != nil {
			t.Fatal(err)
		}
	}
	receive := func(to *net.UDPConn, want []byte) net.Addr {
		t.Helper()
		var buf [udpDTLSPayload + 1]byte
		n, from, err := to.ReadFrom(buf[:])
		if err != nil || !bytes.Equal(buf[:n], want) {
			t.Fatal("wrong datagram", n, len(want), err)
		}
		return from
	}
	maximum := bytes.Repeat([]byte{1}, udpDTLSPayload)
	send(src, entry.LocalAddr(), maximum)
	peer := receive(target, maximum)
	send(target, peer, maximum)
	receive(src, maximum)

	collision := bytes.Repeat([]byte{udpSetupEscape}, udpDTLSPayload)
	copy(collision, udpSetupPrefix)
	small := []byte("next")
	for _, oversized := range [][]byte{make([]byte, udpDTLSPayload+1), collision} {
		send(src, entry.LocalAddr(), oversized)
		send(src, entry.LocalAddr(), small)
		if receive(target, small).String() != peer.String() {
			t.Fatal("unexpected reconnect")
		}
		send(target, peer, oversized)
		send(target, peer, small)
		receive(src, small)
	}
	entry.Close()
	waitUDPDrain(t)
	// 入口和出口在同一进程内，各自记录上下行。
	if got, want := takeTraffic()[cfg.ID], int64(4*(len(maximum)+2*len(small))); got != want {
		t.Fatal("incorrect byte accounting", got, want)
	}
}

// 用内存中的连续帧测量一次中继的读调用和分配，排除网络抖动。
type udpRelaySource struct {
	net.Conn
	src   bytes.Reader
	reads int
}

func (c *udpRelaySource) Read(p []byte) (int, error) {
	c.reads++
	return c.src.Read(p)
}
func (c *udpRelaySource) Close() error                    { return nil }
func (c *udpRelaySource) SetReadDeadline(time.Time) error { return nil }

type udpRelaySink struct {
	net.Conn
	once   sync.Once
	done   chan struct{}
	writes int
}

func (c *udpRelaySink) Write(p []byte) (int, error) {
	c.writes++
	return len(p), nil
}
func (c *udpRelaySink) Read([]byte) (int, error) { <-c.done; return 0, io.EOF }
func (c *udpRelaySink) Close() error             { c.once.Do(func() { close(c.done) }); return nil }

func BenchmarkUDPRelay(b *testing.B) {
	for _, mode := range []string{"stream", "native"} {
		b.Run(mode, func(b *testing.B) {
			const size = 96
			frame := make([]byte, size+2)
			frame[1] = size
			wire := bytes.Repeat(frame, 128)
			packets := 128
			if mode == "native" {
				wire, packets = frame[2:], 1
			}
			b.ReportAllocs()
			b.SetBytes(int64(size * packets))
			var reads int64
			for b.Loop() {
				src := new(udpRelaySource)
				src.src.Reset(wire)
				dst := &udpRelaySink{done: make(chan struct{})}
				relayUDP(src, dst, 1, mode == "stream")
				reads += int64(src.reads)
				if dst.writes != packets {
					b.Fatal("missing datagram")
				}
			}
			b.ReportMetric(float64(reads)/float64(b.N), "reads/op")
		})
	}
}
