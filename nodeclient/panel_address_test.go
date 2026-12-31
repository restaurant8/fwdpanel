package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const moveSource = "https://old.example"
const moveToken = "move-only-test-token"

func testMove(target string) *panelMove {
	return &panelMove{URL: target, Challenge: strings.Repeat("a", 64), Proof: strings.Repeat("b", 64)}
}

func TestPanelAddressSources(t *testing.T) {
	for _, raw := range []string{"", "http://localhost", "https://user@node.test", "https://node.test?a", "https://node.test#", "https://node.test/path", "https://node.test//", "https://node\n.test", "https://bad_.test", "https://node.test:0", "https://node.test:65536", "https://node.test:", "https://[node.test]", "https://[127.0.0.1]", "https://0x7f000001", "https://127.1", "https://0127.0.0.1", "https://bad.123", "https://bad.0xff", "https://node.test:01", "https://节点.test", "/"} {
		t.Setenv("NODE_PANEL_URL", raw)
		if _, err := panelOverride(); err == nil {
			t.Errorf("unexpected manual override %q", raw)
		}
	}
	t.Setenv("NODE_PANEL_URL", "https://Manual.Test:443/")
	if u, err := panelOverride(); err != nil || u != "https://manual.test" {
		t.Fatal("override", u, err)
	}
	if origin := panelOrigin("https://[::1]:2443/some/private/path", false); origin != "https://[::1]:2443" {
		t.Fatal("origin", origin)
	}
	if origin := panelOrigin("https://user:test@node.example", false); origin != "" {
		t.Fatal("userinfo reported")
	}
	id := filepath.Join(t.TempDir(), "id")
	old := env.proxy
	t.Cleanup(func() { env.proxy = old })
	env.proxy = nil
	proxy, _ := url.Parse("http://127.0.0.1:7777")
	for _, tc := range []struct {
		src                           string
		manual, ech, proxied, allowed bool
	}{
		{moveSource, false, false, false, true}, {moveSource, false, false, true, true},
		{"http://127.0.0.1", false, false, false, true}, {"http://localhost", false, false, true, false},
		{"http://remote.example", false, false, false, false}, {moveSource, true, false, false, false}, {moveSource, false, true, false, false},
	} {
		env.proxy = nil
		if tc.proxied {
			env.proxy = http.ProxyURL(proxy)
		}
		a, err := loadPanelAddress(tc.src, id, moveToken, "node", tc.manual, tc.ech)
		if err != nil || (a.status != "manual") != tc.allowed {
			t.Errorf("unexpected source policy %+v: %v", tc, err)
		}
	}
}

func checkControlProbe(t *testing.T, w http.ResponseWriter, r *http.Request, uid, reply string) {
	t.Helper()
	if r.Method != "GET" || r.Header.Get("X-Node-UID") != "" || r.Header.Get("X-Node-Check-UID") != uid || r.Header.Get("Authorization") != "Bearer "+moveToken {
		t.Error("invalid control check headers")
	}
	if reply == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	ws, err := new(websocket.Upgrader).Upgrade(w, r, nil)
	if err != nil {
		t.Error(err)
		return
	}
	defer ws.Close()
	if err := ws.WriteJSON(map[string]string{"t": reply}); err != nil {
		t.Error(err)
	}
}

func TestPanelMoveProxyPersistence(t *testing.T) {
	move := testMove("https://example.com")
	var probes, syncs, controls, relays atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" && r.URL.Path != "/api/v1/node/ws" || r.Header.Get("Proxy-Authorization") != "" {
			t.Error("unexpected headers or method")
		}
		switch r.URL.Path {
		case "/api/v1/node/check-origin":
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != fmt.Sprintf(`{"challenge":"%s"}`, move.Challenge) || r.Header.Get("Authorization") != "" {
				t.Error("the challenge included additional data")
			}
			probes.Add(1)
			fmt.Fprintf(w, `{"proof":"%s"}`, move.Proof)
		case syncPath:
			var trial syncReq
			if json.NewDecoder(r.Body).Decode(&trial) != nil || trial.UID != "node-A" || trial.Traffic != nil || trial.TrafficID != "" || trial.PanelURL != moveSource || trial.PanelMoveStatus != "pending" || r.Header.Get("Authorization") != "Bearer "+moveToken || probes.Load() != 1 {
				t.Error("trial sync was not separate from the billed sync")
			}
			syncs.Add(1)
			json.NewEncoder(w).Encode(syncResp{Type: "in", PanelMove: move})
		case "/api/v1/node/ws":
			if syncs.Load() != 1 {
				t.Error("premature control probe")
			}
			controls.Add(1)
			checkControlProbe(t, w, r, "node-A", "origin_ready")
		default:
			t.Error("unexpected address", r.URL.Path)
		}
	}))
	defer server.Close()
	raw := socksPanelFixture(t, 0, 0, func(c net.Conn) { relayPanelFixture(c, server.Listener.Addr().String(), &relays) })
	proxy, err := url.Parse(strings.Replace(raw, "://", "://user:secret@", 1))
	if err != nil {
		t.Fatal(err)
	}
	old := env.proxy
	t.Cleanup(func() { env.proxy = old })
	env.proxy = http.ProxyURL(proxy)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client := &http.Client{Transport: (panelRoute{proxy: proxy, tlsConfig: &tls.Config{RootCAs: roots}}).transport(false)}
	defer client.CloseIdleConnections()
	id := filepath.Join(t.TempDir(), "custom-id")
	a, err := loadPanelAddress(moveSource+"/", id, moveToken, "node-A", false, false)
	if err != nil {
		t.Fatal(err)
	}
	// 永久迁移不必等待旧工作进程排空。
	c := handoffFixture(t, "success")
	c.token = moveToken
	ctx, _ := c.controlAttempt()
	req := syncReq{UID: "node-A", PanelURL: a.origin, Traffic: map[uint]int64{4: 15}, TrafficID: "must-not-leak"}
	resp := syncResp{Type: "in", PanelMove: move}
	next := a.migrate(c, client, &req, &resp)
	if next == nil || next.PanelMove != nil || resp.PanelMove != nil || a.status != "moved" || c.panelURL() != move.URL || ctx.Err() == nil || req.Traffic[4] != 15 || probes.Load() != 1 || syncs.Load() != 1 || controls.Load() != 1 || relays.Load() < 2 {
		t.Fatal("move not committed correctly")
	}
	_, ws := c.controlAttempt()
	if ws != move.URL+"/api/v1/node/ws" {
		t.Fatal("old WS endpoint", ws)
	}
	data, err := readPrivateNodeFile(id+".panel", 1024)
	if err != nil || bytes.Contains(data, []byte(move.URL)) || bytes.Contains(data, []byte(moveToken)) {
		t.Fatal("invalid private address file", err)
	}
	restart, err := loadPanelAddress(moveSource, id, moveToken, "node-A", false, false)
	if err != nil || restart.base != move.URL || restart.status != "moved" {
		t.Fatal("startup did not use saved address", err)
	}
	for _, args := range [][3]string{{moveSource, moveToken, "node-B"}, {moveSource, "new-token", "node-A"}, {"https://changed.test", moveToken, "node-A"}} {
		if _, err := loadPanelAddress(args[0], id, args[1], args[2], false, false); err == nil {
			t.Fatal("accepted mismatched migration")
		}
	}
	data[0] ^= 1
	if err := os.WriteFile(id+".panel", data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPanelAddress(moveSource, id, moveToken, "node-A", false, false); err == nil {
		t.Fatal("tamper caused fallback to old address")
	}
	manual, err := loadPanelAddress("https://restore.test", id, moveToken, "node-A", true, false)
	if err != nil || manual.base != "https://restore.test" || manual.status != "manual" {
		t.Fatal("manual recovery failed", err)
	}
}

func TestPanelMoveFailure(t *testing.T) {
	for _, tc := range []string{"wrong proof", "redirect", "sync redirect", "oversize", "role", "unauthorized", "WSS disabled", "unexpected control message", "storage", "invalid challenge", "invalid proof", "TLS"} {
		t.Run(tc, func(t *testing.T) {
			var probes, syncs, controls atomic.Int32
			move := testMove("")
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/node/check-origin":
					probes.Add(1)
					switch tc {
					case "wrong proof":
						io.WriteString(w, `{"proof":"incorrect"}`)
					case "redirect":
						http.Redirect(w, r, "/forbidden", 307)
					case "oversize":
						fmt.Fprintf(w, `{"proof":"%s"}%s`, move.Proof, strings.Repeat(" ", 2048))
					default:
						fmt.Fprintf(w, `{"proof":"%s"}`, move.Proof)
					}
				case syncPath:
					syncs.Add(1)
					switch tc {
					case "role":
						io.WriteString(w, `{"type":"out"}`)
					case "unauthorized":
						w.WriteHeader(401)
					case "sync redirect":
						http.Redirect(w, r, "/forbidden", 307)
					case "storage", "WSS disabled", "unexpected control message":
						io.WriteString(w, `{"type":"in"}`)
					default:
						t.Error("unverified target received credentials")
					}
				case "/api/v1/node/ws":
					controls.Add(1)
					checkControlProbe(t, w, r, "uid", map[string]string{"storage": "origin_ready", "unexpected control message": "sync"}[tc])
				default:
					t.Error("redirect followed")
				}
			}))
			defer server.Close()
			client := server.Client()
			if tc == "TLS" {
				client = &http.Client{Transport: &http.Transport{}}
				defer client.CloseIdleConnections()
			}
			move.URL = server.URL
			if tc == "invalid challenge" {
				move.Challenge = "bad"
			}
			if tc == "invalid proof" {
				move.Proof = strings.Repeat("X", 64)
			}
			id := filepath.Join(t.TempDir(), "node_id")
			a, err := loadPanelAddress(moveSource, id, moveToken, "uid", false, false)
			if err != nil {
				t.Fatal(err)
			}
			if tc == "storage" {
				if err := os.Mkdir(a.path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			c := &control{url: moveSource, token: moveToken}
			ctx, _ := c.controlAttempt()
			attempt := func() *syncResp {
				return a.migrate(c, client, &syncReq{UID: "uid"}, &syncResp{Type: "in", PanelMove: move})
			}
			c.maintenance.Lock()
			if attempt() != nil || a.status != "pending" || probes.Load() != 0 {
				t.Fatal("operation overlap")
			}
			c.maintenance.Unlock()
			if attempt() != nil || attempt() != nil || a.base != moveSource || c.panelURL() != moveSource || ctx.Err() != nil || a.status != "failed" || time.Until(a.retry) <= 0 {
				t.Fatal("failed verification changed the old connection")
			}
			want := int32(1)
			if tc == "TLS" || strings.HasPrefix(tc, "invalid") {
				want = 0
			}
			if probes.Load() != want || syncs.Load() > 1 {
				t.Fatal("cooldown/verification", probes.Load(), syncs.Load())
			}
			if (tc == "storage" || tc == "WSS disabled" || tc == "unexpected control message") != (controls.Load() == 1) {
				t.Fatal("unexpected probe count", controls.Load())
			}
			if tc != "storage" {
				if _, err := os.Stat(a.path); !os.IsNotExist(err) {
					t.Fatal("failed move persisted")
				}
			}
		})
	}
}
