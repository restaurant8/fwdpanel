package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// 用测试程序自身启动临时节点进程。仅使用回环面板和临时目录，无需已安装的节点。
// FWDPANEL_TEST_RECOVERY=1 go test -race -run '^TestRecoveryProcess$' -count=1
func TestRecoveryProcess(t *testing.T) {
	if panel := os.Getenv("FWDPANEL_RECOVERY_TEST_CHILD"); panel != "" {
		flag.CommandLine = flag.NewFlagSet("nodeclient", flag.ExitOnError)
		os.Args = []string{"nodeclient", "-u", panel, "-t", "fixture", "-rev-port", os.Getenv("TEST_REV_PORT"), "-id-file", "custom_id"}
		main()
		return
	}
	if os.Getenv("FWDPANEL_TEST_RECOVERY") != "1" {
		t.Skip("real recovery process test")
	}
	for _, tc := range []struct {
		name         string
		first, later int
		restores     bool
	}{
		{"expires", 503, 503, true},
		{"revoked_after_recovery", 503, 403, true},
		{"denied_at_startup", 401, 503, false},
		{"malformed_then_offline", 200, 503, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("LOCAL_DEMO", "1")
			oldPorts, oldEnv, oldTunnel := ports, env, localTunnelPort
			t.Cleanup(func() { ports, env, localTunnelPort = oldPorts, oldEnv, oldTunnel })
			ports, localTunnelPort = nodePorts{}, 0
			env.proxy, env.bindInbound = nil, []string{"127.0.0.1"}
			alloc := func() net.Listener {
				ln, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { ln.Close() })
				return ln
			}
			rule, rev := alloc(), alloc()
			revPort := rev.Addr().(*net.TCPAddr).Port
			cert, err := freshNodeIdentity()
			if err != nil {
				t.Fatal(err)
			}
			oldPin := spkiPin(cert.Leaf)
			var code, requests atomic.Int32
			var badRequest, restoredPin atomic.Bool
			code.Store(int32(tc.first))
			panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req syncReq
				if r.URL.Path != "/api/v1/node/sync" || json.NewDecoder(r.Body).Decode(&req) != nil ||
					req.Heartbeat || req.UID != "fixture-node" {
					badRequest.Store(true)
					w.WriteHeader(400)
					return
				}
				if req.TLSSPKI == oldPin && req.RevPort == revPort {
					restoredPin.Store(true)
				}
				w.WriteHeader(int(code.Load()))
				w.Write([]byte("{"))
				requests.Add(1)
			}))
			defer panel.Close()
			id := filepath.Join(dir, "custom_id")
			if err := os.WriteFile(id, []byte("fixture-node"), 0600); err != nil {
				t.Fatal(err)
			}
			store, err := newRecoveryStore(id, panel.URL+"/api/v1/node/sync", "fixture", "fixture-node",
				recoveryScope(false, false, revPort, nil), time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			resp := &syncResp{Type: "in", Rules: []ruleCfg{{ID: 1, ListenPort: rule.Addr().(*net.TCPAddr).Port,
				Targets: []string{"127.0.0.1:1"}, Proto: "tcp"}}}
			if err := store.save(time.Now(), resp, cert, nil); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			cmd := exec.Command(os.Args[0], "-test.run=^TestRecoveryProcess$")
			cmd.Dir, cmd.Stderr, cmd.Stdout = dir, &logs, &logs
			cmd.Env = []string{"FWDPANEL_RECOVERY_TEST_CHILD=" + panel.URL, "TEST_REV_PORT=" + strconv.Itoa(revPort),
				"LOCAL_DEMO=1", "BIND_INBOUND=127.0.0.1", "HEALTH_CHECK=0", "DISABLE_EXECUTE=1", "NODE_RECOVERY_TTL=4s"}
			rule.Close()
			rev.Close()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				cmd.Process.Kill()
				cmd.Wait()
				if bytes.Contains(logs.Bytes(), []byte("DATA RACE")) {
					t.Error("child race")
				}
				if t.Failed() {
					t.Log(logs.String())
				}
			}()
			wait := func(label string, condition func() bool) {
				t.Helper()
				deadline := time.Now().Add(7 * time.Second)
				for !condition() {
					if time.Now().After(deadline) {
						t.Fatal(label)
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			open := func(ln net.Listener) bool {
				conn, err := net.DialTimeout("tcp4", ln.Addr().String(), 100*time.Millisecond)
				if err != nil {
					return false
				}
				conn.Close()
				return true
			}
			wait("first sync", func() bool { return requests.Load() >= 1 })
			if tc.restores {
				wait("recovered identity and both listeners", func() bool { return restoredPin.Load() && open(rule) && open(rev) })
			}
			code.Store(int32(tc.later))
			if tc.first != 200 {
				wait("stale file removed and listeners withdrawn", func() bool {
					_, err := os.Stat(store.path)
					return os.IsNotExist(err) && !open(rule) && !open(rev)
				})
			}
			wait("continued sync retries", func() bool { return requests.Load() >= 2 })
			if badRequest.Load() || open(rule) || open(rev) || (!tc.restores && restoredPin.Load()) {
				t.Fatal("unauthorized control connection, heartbeat or listener")
			}
		})
	}
}
