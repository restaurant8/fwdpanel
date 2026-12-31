package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/pion/dtls/v3"
)

// 无需等待完整超时即可检查重发次数、停止条件和重复确认。
type setupScript struct {
	net.Conn
	sent, pending [][]byte
}

func (*setupScript) SetDeadline(time.Time) error     { return nil }
func (*setupScript) SetReadDeadline(time.Time) error { return nil }
func (c *setupScript) Write(b []byte) (int, error) {
	c.sent = append(c.sent, bytes.Clone(b))
	return len(b), nil
}
func (c *setupScript) Read(b []byte) (int, error) {
	if len(c.pending) == 0 {
		return 0, context.DeadlineExceeded
	}
	packet := c.pending[0]
	c.pending = c.pending[1:]
	if len(b) < len(packet) {
		return 0, io.ErrShortBuffer
	}
	return copy(b, packet), nil
}

func TestDatagramRetryBudget(t *testing.T) {
	for _, tc := range []struct {
		retry bool
		reply string
		sent  int
		err   error
	}{
		{false, "", 1, context.DeadlineExceeded},
		{true, "", udpSetupAttempts, context.DeadlineExceeded},
		{true, "DENY", 1, errDatagramTarget},
		{true, "ERR", 1, errDatagramTarget},
		{true, udpSetupOK, 1, nil},
		{false, "OK", 1, nil},
	} {
		raw := new(setupScript)
		if tc.reply != "" {
			raw.pending = [][]byte{[]byte(tc.reply)}
		}
		if err := sendDatagramSetup(raw, []byte("request"), tc.retry); !errors.Is(err, tc.err) || len(raw.sent) != tc.sent {
			t.Fatal(tc, err, len(raw.sent))
		}
	}
}

func TestDatagramControlSeparation(t *testing.T) {
	req := []byte(udpSetupStart + "request")
	raw := new(setupScript)
	exit := &datagramSession{Conn: raw, request: req}
	for range udpSetupAttempts + 2 {
		raw.pending = append(raw.pending, req)
	}
	raw.pending = append(raw.pending, []byte("ping"))
	var b [4]byte
	if n, err := exit.Read(b[:]); err != nil || string(b[:n]) != "ping" || len(raw.sent) != udpSetupAttempts-1 {
		t.Fatal("unexpected duplicate request handling", n, err, len(raw.sent))
	}
	for _, response := range raw.sent {
		if string(response) != udpSetupOK {
			t.Fatal("bad confirmation")
		}
	}
	raw.pending = [][]byte{[]byte(udpSetupStart + "other")}
	if _, err := exit.Read(b[:]); err == nil || len(raw.sent) != udpSetupAttempts-1 {
		t.Fatal("unexpected target change")
	}

	for _, p := range [][]byte{nil, {0}, []byte(udpSetupOK), req, []byte(udpSetupPrefix), []byte(udpSetupData), bytes.Repeat([]byte{0x42}, udpMaxSize)} {
		raw := new(setupScript)
		conn := &datagramSession{Conn: raw}
		if n, err := conn.Write(p); err != nil || n != len(p) {
			t.Fatal("write", len(p), n, err)
		}
		if !bytes.HasPrefix(p, []byte(udpSetupPrefix)) && !bytes.Equal(raw.sent[0], p) {
			t.Fatal("unexpected payload overhead")
		}
		raw.pending = [][]byte{[]byte(udpSetupOK), raw.sent[0]}
		got := make([]byte, len(p))
		if n, err := conn.Read(got); err != nil || n != len(p) || !bytes.Equal(got, p) {
			t.Fatal("read", len(p), n, err)
		}
	}
}

func assertSetupEcho(t *testing.T, c net.Conn, msg []byte) {
	t.Helper()
	if err := c.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Write(msg); err != nil || n != len(msg) {
		t.Fatalf("write %d got %d %v", len(msg), n, err)
	}
	buf := make([]byte, udpMaxSize)
	if n, err := c.Read(buf); err != nil || !bytes.Equal(buf[:n], msg) {
		t.Fatalf("read %d got %d %v", len(msg), n, err)
	}
}

func TestDTLSSetupLossAndReordering(t *testing.T) {
	const key = "setup-loss-local"
	for _, scenario := range []dtlsImpairment{
		{name: "lost-request-and-confirmation", dropSetup: 1, dropReply: 1},
		{name: "late-confirmation", lateReply: 500 * time.Millisecond},
		{name: "late-request", lateSetup: 500 * time.Millisecond},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			target, packets := countedDatagramEcho(t)
			e := localEgress(t, "direct", key, []string{target}, true)
			path, cancel, err := dtlsLossPath(e.udp.Addr().String(), scenario)
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			raw, err := openDatagram(path, key, time.Now().Add(2*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			defer waitUDPDrain(t)
			defer raw.Close()
			c, err := requestDatagram(raw, tunnelHello{Rule: 1, Net: "udp", Target: target})
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := c.(*datagramSession); !ok {
				t.Fatal("missing setup negotiation")
			}
			if scenario.lateReply != 0 || scenario.lateSetup != 0 {
				time.Sleep(300 * time.Millisecond)
			}
			// 故意发送与控制帧完全相同的有效业务包。
			body, _ := json.Marshal(udpHello{Rule: 1, Target: target})
			payloads := [][]byte{nil, {1}, []byte("OK"), []byte(udpSetupOK), append([]byte(udpSetupStart), body...), []byte(udpSetupData), []byte("finished")}
			for _, payload := range payloads {
				assertSetupEcho(t, c, payload)
			}
			if packets.Load() != int64(len(payloads)) {
				t.Fatalf("received %d datagrams for %d sent", packets.Load(), len(payloads))
			}
		})
	}
}

func TestDTLSSetupLegacyClient(t *testing.T) {
	const key = "legacy-client"
	target, packets := countedDatagramEcho(t)
	e := localEgress(t, "direct", key, []string{target}, true)
	c, err := dtls.DialWithOptions("udp4", e.udp.Addr().(*net.UDPAddr),
		dtls.WithPSK(datagramKey(key)), dtls.WithPSKIdentityHint([]byte("fwdpanel")),
		dtls.WithCipherSuites(dtls.TLS_PSK_WITH_AES_128_GCM_SHA256))
	if err != nil {
		t.Fatal(err)
	}
	defer waitUDPDrain(t)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.HandshakeContext(ctx); err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(2 * time.Second))
	body, _ := json.Marshal(udpHello{Rule: 1, Target: target})
	if _, err = c.Write(body); err != nil {
		t.Fatal(err)
	}
	var reply [32]byte
	if n, err := c.Read(reply[:]); err != nil || string(reply[:n]) != "OK" {
		t.Fatal("legacy reply", n, err)
	}
	for _, p := range [][]byte{[]byte(udpSetupStart), []byte(udpSetupOK), body} {
		assertSetupEcho(t, c, p)
	}
	if packets.Load() != 3 {
		t.Fatal(packets.Load())
	}
}

func TestDTLSSetupLegacyServer(t *testing.T) {
	const key, target = "legacy-server", "127.0.0.1:12345"
	ln, err := dtls.ListenWithOptions("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)},
		dtls.WithPSK(datagramKey(key)), dtls.WithPSKIdentityHint([]byte("fwdpanel")),
		dtls.WithCipherSuites(dtls.TLS_PSK_WITH_AES_128_GCM_SHA256))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	serve := func() error {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		defer c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := c.(*dtls.Conn).HandshakeContext(ctx); err != nil {
			return err
		}
		c.SetDeadline(time.Now().Add(2 * time.Second))
		var packet [2048]byte
		expected, _ := json.Marshal(udpHello{Rule: 1, Target: target})
		n, err := c.Read(packet[:])
		if err != nil || !bytes.Equal(packet[:n], expected) {
			return fmt.Errorf("legacy request %d %v", n, err)
		}
		time.Sleep(udpSetupInterval + 50*time.Millisecond)
		if _, err = c.Write([]byte("OK")); err != nil {
			return err
		}
		n, err = c.Read(packet[:])
		if err != nil || string(packet[:n]) != udpSetupOK {
			return fmt.Errorf("unexpected extra setup or changed payload, %d %v", n, err)
		}
		_, err = c.Write(packet[:n])
		return err
	}
	result := make(chan error, 1)
	go func() { result <- serve() }()
	raw, err := openDatagram(ln.Addr().String(), key, time.Now().Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	c, err := requestDatagram(raw, tunnelHello{Rule: 1, Net: "udp", Target: target})
	if err != nil {
		t.Fatal(err)
	}
	if c != raw {
		t.Fatal("enabled retries with legacy exit")
	}
	assertSetupEcho(t, c, []byte(udpSetupOK))
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

// 验证控制上界、转义链和 Pion 实际接收极限。普通大包即使具有控制前缀也保留原长度。
func TestDatagramCodecBoundaries(t *testing.T) {
	for _, n := range []int{udpControlLimit - 1, udpControlLimit, udpControlLimit + 1, udpControlLimit + 2, udpControlLimit + 3, udpDTLSPayload - 1, udpDTLSPayload} {
		for _, prefix := range []string{udpSetupPrefix, udpSetupStart, udpSetupOK, udpSetupData, udpSetupData + "E"} {
			p := make([]byte, n)
			copy(p, prefix)
			raw := new(setupScript)
			session := &datagramSession{Conn: raw}
			if written, err := session.Write(p); err != nil || written != n {
				t.Fatal(n, err)
			}
			if n == udpDTLSPayload && len(raw.sent[0]) != n {
				t.Fatal("expanded max-size datagram")
			}
			raw.pending = raw.sent
			got := make([]byte, n)
			if received, err := session.Read(got); err != nil || received != n || !bytes.Equal(got, p) {
				t.Fatal("incorrect escaping", n, prefix, received, err)
			}
		}
	}
	collision := bytes.Repeat([]byte{udpSetupEscape}, udpDTLSPayload)
	copy(collision, udpSetupPrefix)
	raw := new(setupScript)
	session := &datagramSession{Conn: raw}
	if n, err := session.Write(collision); err == nil || n != 0 || len(raw.sent) != 0 {
		t.Fatal("oversize escaped control frame sent")
	}
	if _, err := session.Write(collision[:udpDTLSPayload-1]); err != nil {
		t.Fatal(err)
	}
	raw.pending = raw.sent
	got := make([]byte, udpDTLSPayload-1)
	if n, err := session.Read(got); err != nil || n != len(got) || !bytes.Equal(got, collision[:len(got)]) {
		t.Fatal("full escape chain", n, err)
	}
}
