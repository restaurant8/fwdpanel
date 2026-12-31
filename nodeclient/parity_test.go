package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNodeConfig(t *testing.T) {
	f := flag.NewFlagSet("test", flag.ContinueOnError)
	var p nodePorts
	p.register(f)
	name := f.String("base-url", "", "")
	token := f.String("token", "", "")
	isOut := f.Bool("is-outbound", false, "")
	path := filepath.Join(t.TempDir(), "config.yml")
	os.WriteFile(path, []byte("base-url: http://localhost\ntoken: 'a # b'\nis-outbound: true\nws-port: 4567\nconnect-ws-port: 8000\n"), 0600)
	if err := loadNodeConfig(f, path); err != nil || *name != "http://localhost" || *token != "a # b" || !*isOut || p.local("ws", 0) != 4567 || p.publicWS != 8000 {
		t.Fatal(err, *name, *token, *isOut, p)
	}
}
func TestHealthAndFallback(t *testing.T) {
	a := "127.0.0.1:2001"
	b := "127.0.0.1:2002"
	watchEgress([]ruleCfg{{Targets: []string{a, b}, LB: "failover"}})
	if !slices.Equal(*healthAddrs.Load(), []string{a, b}) {
		t.Fatal(healthAddrs.Load())
	}
	egressFail(a, 1, time.Minute)
	defer egressOK(a)
	if !egressDown(a) || egressDown(b) {
		t.Fatal("unhealthy primary selected")
	}
}
func TestResponseHeaders(t *testing.T) {
	for _, tc := range []struct {
		header string
		shape  int
		reject bool
	}{
		{"HTTP/1.1 101 Switching Protocols", 4, true}, {"HTTP/1.1 101 Switching Protocols", 3, false}, {"HTTP/1.1 403 Forbidden", 3, true}, {"SSH-2.0", 3, false}, {"\x16\x03\x03\x00\x04", 2, true},
	} {
		if rejectHeader(bufio.NewReader(strings.NewReader(tc.header)), []int{tc.shape}) != tc.reject {
			t.Fatal(tc)
		}
	}
	h := make([]byte, 42)
	h[0] = 2
	h[4] = 3
	h[5] = 3
	if !oldServerHello(h) || oldServerHello(append(h, 0, 6, 0, 43, 0, 2, 3, 4)) {
		t.Fatal("TLS version")
	}
}
func TestRejectUntrustedOrigin(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer s.Close()
	c, err := net.Dial("tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = originTLS(c, s.Listener.Addr().String(), "example.test"); err == nil {
		t.Fatal("untrusted origin accepted")
	}
}
func TestTransport(t *testing.T) {
	t.Setenv("LOCAL_DEMO", "1")
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("forwarded")) }))
	defer target.Close()
	dst := target.Listener.Addr().String()
	for _, proto := range []string{"direct", "http", "ws", "tls"} {
		t.Run(proto, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := ln.Addr().String()
			port := ln.Addr().(*net.TCPAddr).Port
			ln.Close()
			e := &egress{}
			defer e.stop()
			e.apply(&syncResp{TunnelPort: port, TunnelKey: "testkey", TunnelProto: proto, TunnelALPN: []string{"test"}, Rules: []ruleCfg{localTestRule(t, []string{dst})}})
			o := &outCfg{Addrs: []string{addr}, Proto: proto, Key: "testkey", WSPath: "/custom", TLS: &tunnelOptions{SNI: "example.test", ALPN: []string{"test"}}}
			trustTestEndpoints(t, o)
			c, err := dialTunnel(o, tunnelHello{Rule: 1, Target: dst, Net: "tcp"})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(3 * time.Second))
			if proto == "tls" && c.(*tunnelConn).Conn.(*tls.Conn).ConnectionState().NegotiatedProtocol != "test" {
				t.Fatal("ALPN")
			}
			io.WriteString(c, "GET / HTTP/1.0\r\nHost: example.test\r\n\r\n")
			b, err := io.ReadAll(c)
			if !bytes.Contains(b, []byte("forwarded")) {
				t.Fatal(err, string(b))
			}
		})
	}
}
func TestDatagrams(t *testing.T) {
	t.Setenv("LOCAL_DEMO", "1")
	target, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, a, err := target.ReadFrom(buf)
			if err != nil {
				return
			}
			target.WriteTo(buf[:n], a)
		}
	}()
	dst := target.LocalAddr().String()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	addr := ln.Addr().String()
	ln.Close()
	e := &egress{}
	defer e.stop()
	e.apply(&syncResp{TunnelPort: port, TunnelKey: "testkey", TunnelProto: "tls", EnableUDP: true, Rules: []ruleCfg{localTestRule(t, []string{dst})}})
	for _, native := range []bool{true, false} {
		o := &outCfg{Addrs: []string{addr}, Proto: "tls", Key: "testkey"}
		trustTestEndpoints(t, o)
		if native {
			o.UDPAddrs = []string{addr}
		}
		c, frame, err := dialUDPGroup(o, tunnelHello{Net: "udp", Target: dst, Rule: 1})
		if err != nil || frame == native {
			t.Fatal(frame, err)
		}
		c.SetDeadline(time.Now().Add(3 * time.Second))
		for _, msg := range []string{"hello", strings.Repeat("x", 1200)} {
			b := make([]byte, 65535)
			var n int
			if frame {
				err = writeFrame(c, []byte(msg))
				if err == nil {
					n, err = readFrame(c, b)
				}
			} else {
				_, err = c.Write([]byte(msg))
				if err == nil {
					n, err = c.Read(b)
				}
			}
			if err != nil || string(b[:n]) != msg {
				t.Fatal(native, n, err)
			}
		}
		c.Close()
	}
}
