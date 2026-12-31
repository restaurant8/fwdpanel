package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestStalledTransportHandoff(t *testing.T) {
	for _, tc := range []struct {
		name  string
		proto string
		mux   bool
	}{
		{"direct-mux", "direct", true}, {"tls", "tls", false}, {"tls-mux", "tls", true}, {"ws", "ws", false}, {"http", "http", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, h, attempts, target := stalledRoute(t, tc.proto, tc.mux)
			start := time.Now()
			c, err := dialTunnel(out, h)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			roundTripTunnel(t, c, []byte("first"))
			if time.Since(start) > 3*time.Second || attempts.Load() != 1 || target.Load() != 1 {
				t.Fatalf("stalled %v attempts=%d target=%d", time.Since(start), attempts.Load(), target.Load())
			}
			second, err := dialTunnel(out, h)
			if err != nil {
				t.Fatal(err)
			}
			roundTripTunnel(t, second, []byte("second"))
			second.Close()
			roundTripTunnel(t, c, []byte("still open"))
			c.Close()
			until := time.Now().Add(time.Second)
			for orderedRoutes[0].state.active.Load() != 0 && time.Now().Before(until) {
				time.Sleep(time.Millisecond)
			}
			m := routeSnapshot()
			if attempts.Load() != 1 || target.Load() != 2 || m[0].Active != 0 || m[0].Selected != 0 || m[0].ConsecutiveFailures != 0 || m[1].Active != 0 || m[1].Selected != 2 {
				t.Fatalf("unexpected retry or counters: %d %d %+v", attempts.Load(), target.Load(), m)
			}
		})
	}
}

// 一条复用拨号由两个请求共享。第一个请求放弃后，第二个仍能正常开流。
func TestSharedMuxCancel(t *testing.T) {
	ln := loopbackListener(t)
	e := localEgress(t, "direct", "shared", nil, false)
	addr := ln.Addr().String()
	out := &outCfg{Proto: "direct", Key: "shared", Mux: true, Addrs: []string{addr}}
	entry := &muxEntry{}
	entry.refs.Store(1)
	defer entry.release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 2)
	dial := func(ctx context.Context) {
		c, err := entry.openStream(ctx, out, routeKey{addr: addr})
		if c != nil {
			c.Close()
		}
		result <- err
	}
	go dial(ctx)
	ln.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
	peer, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	go dial(context.Background())
	limit := time.Now().Add(2 * time.Second)
	for {
		entry.mu.Lock()
		joined := entry.dial != nil && entry.dial.waiting == 2
		entry.mu.Unlock()
		if joined {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("did not join shared dial")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	go e.handle(peer)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestHeaderReadAheadAndReply(t *testing.T) {
	for _, msg := range []string{"header", string(bytes.Repeat([]byte("a"), 1023))} {
		c, other := net.Pipe()
		go func() { defer other.Close(); io.WriteString(other, msg+"\nnext\n") }()
		line, conn, err := readTunnelHeader(c)
		if err != nil || line != msg {
			t.Fatal(err, len(line))
		}
		b, err := io.ReadAll(conn)
		conn.Close()
		if err != nil || string(b) != "next\n" {
			t.Fatal(err, string(b))
		}
	}
	c, other := net.Pipe()
	go func() { defer other.Close(); other.Write(bytes.Repeat([]byte("a"), 1024)) }()
	_, _, err := readTunnelHeader(c)
	c.Close()
	if !errors.Is(err, errLineTooLong) {
		t.Fatal(err)
	}
	c, other = net.Pipe()
	go func() {
		defer other.Close()
		io.WriteString(other, "O")
		io.WriteString(other, "K\nserver first")
	}()
	reply, err := readTunnelReply(c, 512)
	if err != nil || reply != "OK" {
		t.Fatal(reply, err)
	}
	b, err := io.ReadAll(c)
	if err != nil || string(b) != "server first" {
		t.Fatal(err, string(b))
	}
	c.Close()
}

func TestRelayTCPHalfClose(t *testing.T) {
	pair := func() (*net.TCPConn, *net.TCPConn) {
		ln := loopbackListener(t)
		a, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		b, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []net.Conn{a, b} {
			c.SetDeadline(time.Now().Add(3 * time.Second))
			t.Cleanup(func() { c.Close() })
		}
		return a.(*net.TCPConn), b.(*net.TCPConn)
	}
	user, client := pair()
	upstream, server := pair()
	done := make(chan struct{})
	var active atomic.Int64
	go func() { relayCounted(client, upstream, 73, nil, &active); close(done) }()
	io.WriteString(user, "request")
	user.CloseWrite()
	b, err := io.ReadAll(server)
	if err != nil || string(b) != "request" {
		t.Fatal("request", err, string(b))
	}
	if _, err := io.WriteString(server, "response after end"); err != nil {
		t.Fatal(err)
	}
	server.CloseWrite()
	b, err = io.ReadAll(user)
	if err != nil || string(b) != "response after end" {
		t.Fatal("response", err, string(b))
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("half close leak")
	}
	if active.Load() != 0 {
		t.Fatal("active counter")
	}
}

type brokenForward struct{ net.Conn }

func (brokenForward) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func (brokenForward) CloseWrite() error         { return nil }

func TestRelayHardErrorUnblocksPeer(t *testing.T) {
	user, client := net.Pipe()
	up, server := net.Pipe()
	defer user.Close()
	defer server.Close()
	done := make(chan struct{})
	go func() { relay(client, brokenForward{up}, 74, nil); close(done) }()
	user.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := user.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("opposite reader stuck after failed write")
	}
}

func TestUDPFlowIdle(t *testing.T) {
	var wg sync.WaitGroup
	for _, down := range []bool{false, true} {
		for _, framed := range []bool{false, true} {
			wg.Go(func() {
				a, tunnel := net.Pipe()
				upstream, b := net.Pipe()
				defer a.Close()
				defer b.Close()
				a.SetDeadline(time.Now().Add(3 * time.Second))
				b.SetDeadline(time.Now().Add(3 * time.Second))
				expired := make(chan struct{})
				go func() { relayUDPWithIdle(tunnel, upstream, 75, framed, 180*time.Millisecond); close(expired) }()
				for i := 0; i < 12; i++ {
					src, dst := a, b
					if down {
						src, dst = b, a
					}
					data := []byte{byte(i)}
					var err error
					if framed && !down {
						err = writeFrame(src, data)
					} else {
						_, err = src.Write(data)
					}
					if err != nil {
						t.Error("premature idle", i, err)
						return
					}
					var received [1]byte
					if framed && down {
						_, err = readFrame(dst, received[:])
					} else {
						_, err = io.ReadFull(dst, received[:])
					}
					if err != nil || received[0] != data[0] {
						t.Error(i, err, received)
						return
					}
					time.Sleep(30 * time.Millisecond)
				}
				select {
				case <-expired:
				case <-time.After(time.Second):
					t.Error("idle cleanup did not run")
				}
			})
		}
	}
	wg.Wait()
}

func TestPacketOwnershipAndFraming(t *testing.T) {
	for _, size := range []int{0, 1, 1536, 1537, 65507} {
		src := bytes.Repeat([]byte{42}, size)
		pkt := queuePacket(src)
		clear(src)
		var b bytes.Buffer
		if err := sendPacket(&b, pkt.data[udpHeadroom-2:], true); err != nil {
			t.Fatal(err)
		}
		pkt.release()
		buf := make([]byte, size)
		n, err := readFrame(bufio.NewReader(&b), buf)
		if n != size || err != nil || !bytes.Equal(buf, bytes.Repeat([]byte{42}, size)) {
			t.Fatal(size, n, err)
		}
	}
}
