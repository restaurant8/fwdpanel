package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPanelProxyEnvironment(t *testing.T) {
	for _, key := range []string{"NYA_PROXY", "http_proxy", "https_proxy", "no_proxy", "REQUEST_METHOD"} {
		t.Setenv(key, "")
	}
	t.Setenv("HTTP_PROXY", "http://user:secret@invalid:port")
	t.Setenv("HTTPS_PROXY", "127.0.0.1:3128")
	t.Setenv("NO_PROXY", "private.example")
	check := func(raw, want string, fail bool) {
		t.Helper()
		choose, err := panelProxyFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		p, err := choose(httptest.NewRequest("GET", raw, nil))
		if (err != nil) != fail || err != nil && strings.Contains(err.Error(), "secret") {
			t.Fatalf("%s: proxy selection error %v", raw, err)
		}
		if (want == "") != (p == nil) || p != nil && p.String() != want {
			t.Fatalf("%s: selected wrong proxy", raw)
		}
	}
	check("http://outside.example", "", true)
	check("http://127.0.0.1", "", false)
	check("https://outside.example", "http://127.0.0.1:3128", false)
	check("https://private.example", "", false)
	t.Setenv("HTTPS_PROXY", "unknown://user:secret@example.com")
	check("https://outside.example", "", true)
	t.Setenv("NYA_PROXY", "socks5://127.0.0.1")
	check("https://127.0.0.1", "socks5://127.0.0.1:1080", false)
	check("https://private.example", "socks5://127.0.0.1:1080", false)
	for _, bad := range []string{"http://user:secret@:3128", "https://user:secret@proxy:70000", "socks5://host:0", "http://host:", "ss://bad", "trojan://", "tuic://bad@proxy"} {
		t.Setenv("NYA_PROXY", bad)
		if _, err := panelProxyFromEnv(); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatal("invalid NYA_PROXY was accepted or exposed")
		}
	}
}

// All test proxies are bound to loopback and only relay to this test's TLS panel.
func relayPanelFixture(c net.Conn, address string, hits *atomic.Int32) {
	defer c.Close()
	origin, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		return
	}
	defer origin.Close()
	hits.Add(1)
	go io.Copy(origin, c)
	io.Copy(c, origin)
}

func socksPanelFixture(t *testing.T, auth, reply byte, relay func(net.Conn)) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(5 * time.Second))
				read := func(want string) bool {
					payload := make([]byte, len(want))
					_, err := io.ReadFull(c, payload)
					return err == nil && string(payload) == want
				}
				if !read("\x05\x02\x00\x02") {
					return
				}
				c.Write([]byte{5, 2})
				if !read("\x01\x04user\x06secret") {
					return
				}
				c.Write([]byte{1, auth})
				if auth != 0 {
					return
				}
				// Domain target proves that the proxy, not the node, resolves the panel.
				if !read("\x05\x01\x00\x03\x0bexample.com\x01\xbb") {
					return
				}
				c.Write([]byte{5, reply, 0, 1, 127, 0, 0, 1, 0, 0})
				if reply == 0 {
					relay(c)
				}
			}()
		}
	}()
	return "socks5://" + listener.Addr().String()
}

func TestPanelProxySOCKS5Failures(t *testing.T) {
	for _, tc := range []struct {
		auth, reply byte
		recoverable bool
	}{
		{1, 0, false},                // authentication failure
		{0, 1, false}, {0, 2, false}, // unspecified failure or policy denial
		{0, 3, true}, {0, 4, true}, {0, 5, true}, {0, 6, true},
		{0, 7, false}, {0, 8, false}, {0, 99, false},
	} {
		t.Run(fmt.Sprintf("auth%d_reply%d", tc.auth, tc.reply), func(t *testing.T) {
			raw := socksPanelFixture(t, tc.auth, tc.reply, nil)
			p, _ := url.Parse(raw)
			p.User = url.UserPassword("user", "secret")
			client := &http.Client{Transport: panelTransport(http.ProxyURL(p), ""), Timeout: 3 * time.Second}
			defer client.CloseIdleConnections()
			_, err := client.Get("https://example.com")
			if err == nil || strings.Contains(err.Error(), "secret") ||
				errors.Is(err, errPanelProxyUnavailable) != tc.recoverable || temporarySyncFailure(err) != tc.recoverable {
				t.Fatalf("wrong or unsafe SOCKS5 error: %v", err)
			}
		})
	}
}

func TestPanelProxyHTTPSAndWSS(t *testing.T) {
	const endpoint = "https://example.com"
	var panelHits atomic.Int32
	panel := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("credentials crossed panel and proxy boundary")
			w.WriteHeader(401)
			return
		}
		if r.URL.Path == "/api/v1/node/ws" {
			ws, err := new(websocket.Upgrader).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()
			panelHits.Add(1)
			ws.WriteMessage(websocket.TextMessage, []byte("ok"))
			return
		}
		panelHits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer panel.Close()
	addr := panel.Listener.Addr().String()
	for _, scheme := range []string{"http", "https", "socks5"} {
		t.Run(scheme, func(t *testing.T) {
			var hits atomic.Int32
			roots := x509.NewCertPool()
			roots.AddCert(panel.Certificate())
			var raw string
			if scheme == "socks5" {
				raw = socksPanelFixture(t, 0, 0, func(c net.Conn) { relayPanelFixture(c, addr, &hits) })
			} else {
				s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:secret"))
					if r.Method != http.MethodConnect || r.Host != "example.com:443" || r.Header.Get("Proxy-Authorization") != auth || r.Header.Get("Authorization") != "" {
						t.Error("unexpected proxy request")
						w.WriteHeader(407)
						return
					}
					c, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						return
					}
					io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
					relayPanelFixture(c, addr, &hits)
				}))
				if scheme == "https" {
					s.StartTLS()
					roots.AddCert(s.Certificate())
				} else {
					s.Start()
				}
				defer s.Close()
				raw = s.URL
			}
			t.Setenv("NYA_PROXY", strings.Replace(raw, "://", "://user:secret@", 1))
			choose, err := panelProxyFromEnv()
			if err != nil {
				t.Fatal(err)
			}
			req, _ := http.NewRequest(http.MethodPost, endpoint+"/api/v1/node/sync", nil)
			req.Header.Set("Authorization", "Bearer test")
			p, err := choose(req)
			if err != nil || p == nil {
				t.Fatal("proxy selection failed", err)
			}
			cfg := &tls.Config{RootCAs: roots}
			tr := (panelRoute{proxy: p, tlsConfig: cfg}).transport(false)
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr, Timeout: 4 * time.Second}
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != 204 {
				t.Fatalf("sync returned %d", res.StatusCode)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			ws, err := dialPanelWebSocket(ctx, endpoint+"/api/v1/node/ws", req.Header, choose, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			ws.SetReadDeadline(time.Now().Add(time.Second))
			_, msg, err := ws.ReadMessage()
			if err != nil || string(msg) != "ok" || hits.Load() != 2 {
				t.Fatalf("did not complete HTTPS and WSS via proxy, hits=%d err=%v", hits.Load(), err)
			}
		})
	}
	if panelHits.Load() != 6 {
		t.Fatalf("panel received %d requests", panelHits.Load())
	}
}

func TestPanelProxyFailClosed(t *testing.T) {
	var direct atomic.Int32
	panel := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { direct.Add(1) }))
	defer panel.Close()
	refused := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		io.WriteString(c, "HTTP/1.1 407 secret\r\nContent-Length: 0\r\n\r\n")
	}))
	defer refused.Close()
	untrusted := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unverified TLS proxy got a request") }))
	defer untrusted.Close()
	for _, test := range []struct{ address, want string }{{refused.URL, "407"}, {untrusted.URL, "证书"}} {
		t.Setenv("NYA_PROXY", strings.Replace(test.address, "://", "://user:secret@", 1))
		choose, err := panelProxyFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Transport: panelTransport(choose, ""), Timeout: 3 * time.Second}
		_, httpErr := client.Get(panel.URL)
		client.CloseIdleConnections()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, wsErr := dialPanelWebSocket(ctx, panel.URL, nil, choose, nil)
		cancel()
		for _, e := range []error{httpErr, wsErr} {
			if e == nil || errors.Is(e, errPanelProxyUnavailable) || !strings.Contains(e.Error(), test.want) || strings.Contains(e.Error(), "secret") {
				t.Fatalf("unexpected or unsafe proxy error: %v", e)
			}
		}
	}
	if direct.Load() != 0 {
		t.Fatal("proxy failure triggered direct connection")
	}
}

func TestPanelProxyNetworkUnavailable(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer s.Close()
	p, _ := url.Parse(s.URL)
	client := &http.Client{Transport: panelTransport(http.ProxyURL(p), ""), Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	for _, state := range []string{"gateway unreachable", "proxy offline"} {
		if state == "proxy offline" {
			s.Close()
		}
		_, err := client.Get("https://panel.invalid")
		if !errors.Is(err, errPanelProxyUnavailable) {
			t.Fatalf("%s: expected retryable proxy failure, got %v", state, err)
		}
	}
}

func TestPanelProxyConnectCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	}))
	defer s.Close()
	defer close(release)
	p, _ := url.Parse(s.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := (panelRoute{proxy: p}).dialContext(ctx, "tcp", "panel.invalid:443")
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("no CONNECT received")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("proxy did not stop on cancellation")
	}
}

func TestPanelProxyPlainAndUninstall(t *testing.T) {
	var hits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.IsAbs() || r.Host != "panel.invalid" || r.Method != http.MethodPost || r.URL.Path != "/api/v1/node/uninstall_result" {
			t.Error("proxy did not get expected absolute request URI")
		}
		hits.Add(1)
	}))
	defer s.Close()
	p, _ := url.Parse(s.URL)
	if err := reportUninstall("http://panel.invalid", fmt.Sprintf("%064x", 1), nil, http.ProxyURL(p)); err != nil || hits.Load() != 1 {
		t.Fatalf("uninstall did not use proxy: %v", err)
	}
}
