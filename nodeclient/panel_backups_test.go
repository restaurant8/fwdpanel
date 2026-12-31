package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const firstSpare = "https://spare.example"
const secondSpare = "https://second.example"

func provisionBackup(t *testing.T) *panelAddress {
	t.Helper()
	id := filepath.Join(t.TempDir(), "custom-id")
	a, err := loadPanelAddress(moveSource, id, moveToken, "device", false, false)
	if err != nil || a.backup == nil {
		t.Fatal(err)
	}
	a.backup.update(&panelBackups{URLs: []string{firstSpare, secondSpare}, Revision: 23, Key: strings.Repeat("f", 64)}, "in")
	return a
}

func TestBackupStoreAndIsolation(t *testing.T) {
	a := provisionBackup(t)
	b := a.backup
	b.Active = secondSpare
	b.persist()
	raw, err := readPrivateNodeFile(b.path, 8192)
	if err != nil || bytes.Contains(raw, []byte("example")) || bytes.Contains(raw, []byte(b.Key)) || b.saveError {
		t.Fatal("unsafe record", err)
	}
	load := func(base, token, uid string, manual, ech bool) *panelAddress {
		next, err := loadPanelAddress(base, strings.TrimSuffix(a.path, ".panel"), token, uid, manual, ech)
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	next := load(moveSource, moveToken, "device", false, false)
	if next.origin != secondSpare || next.home() != moveSource || next.backup.Revision != 23 {
		t.Fatal("incorrect restored route")
	}
	for _, other := range []*panelAddress{load(moveSource, "other", "device", false, false), load(moveSource, moveToken, "other", false, false), load("https://different.example", moveToken, "device", false, false), load(moveSource, moveToken, "device", true, false), load(moveSource, moveToken, "device", false, true), load("http://localhost", moveToken, "device", false, false)} {
		if other.backup.enabled() || other.origin == secondSpare {
			t.Fatal("record crossed a local trust boundary")
		}
	}
	raw[len(raw)-1] ^= 1
	if err := os.WriteFile(b.path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if load(moveSource, moveToken, "device", false, false).backup.enabled() {
		t.Fatal("tampered record used")
	}
	b.update(&panelBackups{URLs: []string{firstSpare}, Revision: 24, Key: b.Key}, "in")
	next = load(moveSource, moveToken, "device", false, false)
	if next.origin != moveSource || !slices.Equal(next.backup.URLs, []string{firstSpare}) {
		t.Fatal("removed standby reused on cold start")
	}
	b.update(&panelBackups{Revision: 25}, "in")
	if _, err := os.Stat(b.path); !os.IsNotExist(err) {
		t.Fatal("cleared policy left a cached address")
	}
	if err := os.Mkdir(b.path, 0700); err != nil {
		t.Fatal(err)
	}
	b.update(&panelBackups{URLs: []string{firstSpare}, Revision: 26, Key: strings.Repeat("f", 64)}, "in")
	if !b.report().SaveError || !b.enabled() {
		t.Fatal("failed persistence not reported or in-memory backup missing")
	}
}

func TestBackupSwitchCriteria(t *testing.T) {
	b := provisionBackup(t).backup
	now := time.Now()
	failure := errors.New("unavailable")
	check := func(at time.Time, first, ws bool, err error, want []string, returning bool) {
		t.Helper()
		got, back := b.choices(at, first, true, ws, err)
		if !slices.Equal(got, want) || returning != back {
			t.Fatalf("%v %v, want %v %v", got, back, want, returning)
		}
	}
	check(now, false, true, failure, nil, false)
	check(now, false, true, nil, nil, false)
	check(now, false, false, nil, nil, false)
	check(now.Add(11*time.Second), false, false, nil, nil, false)
	check(now.Add(12*time.Second), false, false, nil, b.URLs, false)
	check(now, false, true, nil, nil, false)
	check(now, false, true, failure, nil, false)
	check(now, false, true, failure, b.URLs, false)
	check(now, false, true, nil, nil, false)
	check(now, true, false, failure, b.URLs, false)
	b.Active = firstSpare
	b.nextReturn = now.Add(30 * time.Second)
	check(now.Add(15*time.Second), false, true, nil, nil, false)
	check(now.Add(30*time.Second), false, true, nil, []string{moveSource}, true)
	check(now, false, false, failure, nil, false)
	check(now, false, false, failure, []string{moveSource, secondSpare}, false)
	for _, code := range []int{400, 401, 403, 410} {
		b = provisionBackup(t).backup
		check(now, true, false, syncStatus(code), nil, false)
		if b.enabled() {
			t.Fatal("authorization rejection must not trigger failover")
		}
		if _, err := os.Stat(b.path); !os.IsNotExist(err) {
			t.Fatal("revoked plan still on disk")
		}
	}
}

func TestBackupInvalidList(t *testing.T) {
	key := strings.Repeat("a", 64)
	for _, urls := range [][]string{{"http://spare.test"}, {"https://bad.test/a"}, {"https://u:p@test"}, {"https://X.test"}, {"https://0x1"}, {"https://a.test:443"}, {firstSpare, firstSpare}, {"https://1.test", "https://2.test", "https://3.test", "https://4.test", "https://5.test", "https://6.test"}} {
		if validBackupList(panelBackups{URLs: urls, Key: key}) {
			t.Fatal("accepted invalid backup list")
		}
	}
	if validBackupList(panelBackups{URLs: []string{secondSpare}, Key: "123"}) {
		t.Fatal("invalid proof key")
	}
}

func TestBackupProofAndTrial(t *testing.T) {
	saved := env.proxy
	env.proxy = nil
	t.Cleanup(func() { env.proxy = saved })
	for _, tc := range []string{"success", "wrong origin", "wrong role", "replay", "redirect", "wrong panel", "bad control", "withdrawn", "role mismatch", "bad sync", "maintenance"} {
		t.Run(tc, func(t *testing.T) {
			pub, priv, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			var controls, syncs atomic.Int32
			var offer panelBackups
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/node/check-backup":
					if r.Header.Get("Authorization") != "" || r.Header.Get("X-Node-UID") != "" || r.URL.RawQuery != "" {
						t.Error("credential in probe")
					}
					var check struct {
						Challenge string
						Home      bool
					}
					if json.NewDecoder(r.Body).Decode(&check) != nil || len(check.Challenge) != 64 || check.Home {
						t.Error("bad probe")
					}
					u := "https://" + r.Host
					mode := "standby"
					switch tc {
					case "wrong origin":
						u = moveSource
					case "wrong role":
						mode = "home"
					case "replay":
						check.Challenge = strings.Repeat("a", 64)
					case "redirect":
						http.Redirect(w, r, "/forbidden", 307)
						return
					case "wrong panel":
						w.WriteHeader(403)
						return
					}
					sig := ed25519.Sign(priv, []byte("fwdpanel/backup/v1\x00"+mode+"\x00"+u+"\x00"+check.Challenge))
					json.NewEncoder(w).Encode(map[string]string{"signature": hex.EncodeToString(sig)})
				case "/api/v1/node/ws":
					controls.Add(1)
					if r.Header.Get("Authorization") != "Bearer "+moveToken || r.Header.Get("X-Node-UID") != "" || r.Header.Get("X-Node-Check-UID") != "device" || r.Header.Get("X-Node-Check-Mode") != "standby" {
						t.Error("wrong preflight headers")
					}
					if tc == "bad control" {
						w.WriteHeader(403)
						return
					}
					var up websocket.Upgrader
					ws, err := up.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer ws.Close()
					ws.WriteJSON(ctlMsg{T: "origin_ready"})
				case syncPath:
					syncs.Add(1)
					var trial syncReq
					if json.NewDecoder(r.Body).Decode(&trial) != nil || trial.Traffic != nil || trial.TrafficID != "" || trial.UID != "device" || r.Header.Get("Authorization") != "Bearer "+moveToken {
						t.Error("invalid trial sync")
					}
					cfg := syncResp{Type: "in", PanelBackups: &offer}
					switch tc {
					case "withdrawn":
						cfg.PanelBackups = &panelBackups{}
					case "bad sync":
						http.Redirect(w, r, "/forbidden", 307)
						return
					case "role mismatch":
						cfg.Type = "out"
					}
					json.NewEncoder(w).Encode(cfg)
				default:
					t.Error("unexpected redirect")
				}
			}))
			defer server.Close()
			a := provisionBackup(t)
			offer = panelBackups{URLs: []string{server.URL}, Revision: 24, Key: hex.EncodeToString(pub)}
			a.backup.update(&offer, "in")
			c := &control{url: moveSource, token: moveToken, uid: "device"}
			if tc == "success" {
				c = handoffFixture(t, "success")
				c.token, c.uid = moveToken, "device"
			}
			req := &syncReq{UID: "device", Traffic: map[uint]int64{1: 12}, TrafficID: "keep-this-batch", PanelURL: moveSource, PanelBackup: a.backup.report()}
			if tc == "maintenance" {
				c.maintenance.Lock()
				defer c.maintenance.Unlock()
			}
			res := a.tryBackups(c, server.Client(), req, time.Now(), time.Time{}, true, false, errors.New("offline"))
			if req.Traffic[1] != 12 || req.TrafficID != "keep-this-batch" {
				t.Fatal("trial consumed traffic")
			}
			if tc == "success" {
				if res == nil || c.panelURL() != server.URL || a.home() != moveSource || a.origin != server.URL || controls.Load() != 1 || syncs.Load() != 1 {
					t.Fatal("switch failed")
				}
				if !c.verifyReconnect(context.Background(), server.URL+"/api/v1/node/ws") {
					t.Fatal("valid re-connect blocked")
				}
			} else if res != nil || a.origin != moveSource || c.panelURL() != moveSource {
				t.Fatal("failure replaced live route")
			}
			switch tc {
			case "wrong origin", "wrong role", "replay", "redirect", "wrong panel", "maintenance":
				if controls.Load() != 0 || syncs.Load() != 0 {
					t.Fatal("credential sent before proof")
				}
			case "bad control":
				if syncs.Load() != 0 {
					t.Fatal("invalid WSS should stop trial")
				}
			}
		})
	}
}

func TestBackupProofTemporaryStatus(t *testing.T) {
	for _, code := range []int{408, 429, 503, 403, 404} {
		s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				t.Error("unexpected credential")
			}
			w.WriteHeader(code)
		}))
		err := provePanel(t.Context(), s.Client(), s.URL, strings.Repeat("a", 64), false)
		s.Close()
		temporary := code == 408 || code == 429 || code == 503
		if temporarySyncFailure(err) != temporary || errors.Is(err, errBackupIdentity) == temporary {
			t.Fatalf("%d: %v", code, err)
		}
	}
}
