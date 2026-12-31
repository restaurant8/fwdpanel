package main

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func sniffClient(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	c, err := net.DialTimeout("tcp4", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(3 * time.Second))
	return c.(*net.TCPConn)
}

func sniffWelcome(t *testing.T, f *filterCfg) (*net.TCPConn, *net.TCPConn, *ruleListener) {
	t.Helper()
	addr, target, l := sniffTestRoute(t, ruleCfg{Filter: f})
	start := time.Now()
	client := sniffClient(t, addr)
	target.(*net.TCPListener).SetDeadline(time.Now().Add(time.Second))
	peer, err := target.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close() })
	peer.SetDeadline(time.Now().Add(3 * time.Second))
	const banner = "220 Ready\r\n"
	if _, err := io.WriteString(peer, banner); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, len(banner))
	if _, err := io.ReadFull(client, b); err != nil || string(b) != banner {
		t.Fatal("welcome", string(b), err)
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatal("unexpected initial wait", elapsed)
	}
	return client, peer.(*net.TCPConn), l
}

// 用本地管道取得完整 ClientHello，以便分两次送至入口。
func sniffHello(t *testing.T) string {
	t.Helper()
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	server.SetDeadline(time.Now().Add(time.Second))
	go tls.Client(client, &tls.Config{ServerName: "denied.test", CurvePreferences: []tls.CurveID{tls.CurveP256}}).Handshake()
	var head [5]byte
	if _, err := io.ReadFull(server, head[:]); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, binary.BigEndian.Uint16(head[3:]))
	if _, err := io.ReadFull(server, payload); err != nil {
		t.Fatal(err)
	}
	return string(head[:]) + string(payload)
}

func TestSniffDeferredDenial(t *testing.T) {
	hello := sniffHello(t)
	host := filterCfg{BlockedHost: []string{"denied.test"}}
	for _, tc := range []struct {
		name        string
		filter      filterCfg
		first, rest string
		delay       time.Duration
	}{
		{"slow-host", host, "GET / HTTP/1.1\r\nHo", "st: denied.test:8443\r\n\r\n", 450 * time.Millisecond},
		{"path", filterCfg{BlockedPath: []string{"/private"}}, "GE", "T /private?q=1 HTTP/1.1\r\nHost: ok.test\r\n\r\n", 0},
		{"http", filterCfg{BlockedProtocol: []string{"http"}}, "PO", "ST / HTTP/1.1\r\n\r\n", 0},
		{"socks5", filterCfg{BlockedProtocol: []string{"socks"}}, "\x05", "\x01\x00\x05", 0},
		{"socks4", filterCfg{BlockedProtocol: []string{"socks"}}, "\x04\x01", "\x00\x00\x00\x00\x00\x00", 0},
		{"sni", host, hello[:10], hello[10:], 0},
		{"tls", filterCfg{BlockedProtocol: []string{"tls"}}, hello[:3], hello[3:], 0},
		{"partial-timeout", host, "GET / HTTP/1.1\r\nHost: den", "", 0},
		{"oversized", host, "GET / HTTP/1.1\r\nX: ", strings.Repeat("x", 4096), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, up, _ := sniffWelcome(t, &tc.filter)
			time.Sleep(tc.delay)
			if _, err := io.WriteString(c, tc.first); err != nil {
				t.Fatal(err)
			}
			if tc.rest != "" {
				time.Sleep(10 * time.Millisecond)
				if _, err := io.WriteString(c, tc.rest); err != nil {
					t.Fatal(err)
				}
			}
			if n, err := up.Read(make([]byte, 1024)); n != 0 || err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("expected rejection and upstream close before first payload byte, n=%d err=%v", n, err)
			}
		})
	}
}

func TestSniffAllowlistAndPPBeforeDial(t *testing.T) {
	allow := &filterCfg{AllowedHost: []string{"ok.test"}}
	for _, tc := range []struct {
		name   string
		filter *filterCfg
		sendPP int
		msg    string
	}{
		{"silent", allow, 0, ""},
		{"unknown", allow, 0, "ping"},
		{"wrong-host", allow, 0, "GET / HTTP/1.1\r\nHost: denied.test\r\n\r\n"},
		{"body-is-not-host", allow, 0, "POST / HTTP/1.0\r\n\r\nHost: ok.test\r\n"},
		{"proxy-header", &filterCfg{BlockedProtocol: []string{"http"}}, 2, "GET / HTTP/1.1\r\n\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, target, _ := sniffTestRoute(t, ruleCfg{Filter: tc.filter, SendPP: tc.sendPP})
			c := sniffClient(t, addr)
			if tc.msg != "" {
				time.Sleep(3 * sniffGrace)
				if _, err := io.WriteString(c, tc.msg); err != nil {
					t.Fatal(err)
				}
			}
			c.SetReadDeadline(time.Now().Add(time.Second))
			if n, err := c.Read(make([]byte, 1)); n != 0 || err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal(n, err)
			}
			target.(*net.TCPListener).SetDeadline(time.Now().Add(30 * time.Millisecond))
			if peer, err := target.Accept(); err == nil {
				peer.Close()
				t.Fatal("policy checked after dialing target")
			}
		})
	}
}

func TestSniffDeferredAllow(t *testing.T) {
	trafficMu.Lock()
	before := traffic[sniffTestID]
	trafficMu.Unlock()
	c, up, l := sniffWelcome(t, &filterCfg{BlockedHost: []string{"denied.test"}})
	const first = "GET / HTTP/1.1\r\nHo"
	const second = "st: ok.test\r\n\r\nfollow-up"
	if _, err := io.WriteString(c, first); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if _, err := io.WriteString(c, second); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(up)
	if err != nil || string(b) != first+second {
		t.Fatal("lost or duplicated data", err, len(b))
	}
	const reply = "ack"
	if _, err := io.WriteString(up, reply); err != nil {
		t.Fatal(err)
	}
	if err := up.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	b, err = io.ReadAll(c)
	if err != nil || string(b) != reply {
		t.Fatal("half-close failed", err, len(b))
	}
	end := time.Now().Add(time.Second)
	for l.active.Load() > 0 && time.Now().Before(end) {
		time.Sleep(time.Millisecond)
	}
	trafficMu.Lock()
	delta := traffic[l.id] - before
	trafficMu.Unlock()
	if l.active.Load() != 0 || delta != int64(len("220 Ready\r\n"+first+second+reply)) {
		t.Fatal("accounting", l.active.Load(), delta)
	}
}

func TestSniffPendingIdle(t *testing.T) {
	for _, active := range []bool{false, true} {
		client, srv := net.Pipe()
		defer client.Close()
		defer srv.Close()
		client.SetDeadline(time.Now().Add(2 * time.Second))
		p := &pendingScreen{peekConn: &peekConn{srv, bufio.NewReader(srv)}, filter: &filterCfg{BlockedProtocol: []string{"http"}}, start: time.Now(), idle: 150 * time.Millisecond}
		result := make(chan error, 1)
		go func() {
			data := make([]byte, 4)
			_, err := io.ReadFull(p, data)
			if err == nil && string(data) != "ping" {
				err = errors.New("incorrect payload")
			}
			result <- err
		}()
		if !active {
			select {
			case err := <-result:
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatal("idle", err)
				}
			case <-time.After(time.Second):
				t.Fatal("idle flow leak")
			}
			continue
		}
		go func() { io.Copy(io.Discard, client) }()
		for range 6 {
			time.Sleep(40 * time.Millisecond)
			if _, err := io.WriteString(p, "tick"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := io.WriteString(client, "ping"); err != nil {
			t.Fatal(err)
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		time.Sleep(180 * time.Millisecond)
		go io.WriteString(client, "later")
		if _, err := io.ReadFull(p, make([]byte, 5)); err != nil {
			t.Fatal("stale deadline", err)
		}
	}
}

// 模拟过滤发生在入口 TLS 握手之后。客户端只信任测试证书，先等服务端欢迎语。
func TestSniffAfterTLS(t *testing.T) {
	source := httptest.NewTLSServer(nil)
	defer source.Close()
	cert := source.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	cfg := ruleCfg{
		TLS: &tlsCfg{Mode: 1, SNIs: []string{"example.com"},
			Cert: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})),
			Key:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})),
		},
		Filter: &filterCfg{BlockedPath: []string{"/private"}},
	}
	trust := x509.NewCertPool()
	trust.AddCert(source.Certificate())
	for _, path := range []string{"/ok", "/private"} {
		t.Run(path, func(t *testing.T) {
			addr, target, _ := sniffTestRoute(t, cfg)
			c := tls.Client(sniffClient(t, addr), &tls.Config{RootCAs: trust, ServerName: "example.com"})
			if err := c.Handshake(); err != nil {
				t.Fatal(err)
			}
			target.(*net.TCPListener).SetDeadline(time.Now().Add(300 * time.Millisecond))
			peer, err := target.Accept()
			if err != nil {
				t.Fatal("origin greeting blocked after TLS handshake", err)
			}
			defer peer.Close()
			peer.SetDeadline(time.Now().Add(3 * time.Second))
			if _, err = peer.Write([]byte{1}); err != nil {
				t.Fatal(err)
			}
			var greeting [1]byte
			if _, err = io.ReadFull(c, greeting[:]); err != nil || greeting[0] != 1 {
				t.Fatal("missing greeting", err)
			}
			msg := "GET " + path + " HTTP/1.1\r\nHost: example.com\r\n\r\n"
			if _, err = io.WriteString(c, msg); err != nil {
				t.Fatal(err)
			}
			if path == "/private" {
				if n, err := peer.Read(greeting[:]); n != 0 || err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatal("inner filter missed request", n, err)
				}
				return
			}
			buf := make([]byte, len(msg))
			if _, err = io.ReadFull(peer, buf); err != nil || string(buf) != msg {
				t.Fatal("inner payload lost", err)
			}
		})
	}
}
