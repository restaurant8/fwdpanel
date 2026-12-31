package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"flag"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func startRecoveryProcess(t *testing.T, dir, panel string, revPort int) func() {
	t.Helper()
	var logs bytes.Buffer
	cmd := exec.Command(os.Args[0], "-test.run=^TestRecoveryProcess$")
	cmd.Dir, cmd.Stderr, cmd.Stdout = dir, &logs, &logs
	cmd.Env = []string{"FWDPANEL_RECOVERY_TEST_CHILD=" + panel, "TEST_REV_PORT=" + strconv.Itoa(revPort),
		"LOCAL_DEMO=1", "BIND_INBOUND=127.0.0.1", "HEALTH_CHECK=0", "DISABLE_EXECUTE=1", "NODE_RECOVERY_TTL=4s"}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() {
		cmd.Process.Kill()
		cmd.Wait()
		if bytes.Contains(logs.Bytes(), []byte("DATA RACE")) {
			t.Error("child race")
		}
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	t.Cleanup(stop)
	return stop
}

func waitRecovery(t *testing.T, label string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(7 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal(label)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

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
	t.Run("mutual_tls", testRecoveryTLSProcess)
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
			rule, rev := loopbackListener(t), loopbackListener(t)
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
			t.Cleanup(panel.Close)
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
			rule.Close()
			rev.Close()
			startRecoveryProcess(t, dir, panel.URL, revPort)
			open := func(ln net.Listener) bool {
				conn, err := net.DialTimeout("tcp4", ln.Addr().String(), 100*time.Millisecond)
				if err != nil {
					return false
				}
				conn.Close()
				return true
			}
			waitRecovery(t, "first sync", func() bool { return requests.Load() >= 1 })
			if tc.restores {
				waitRecovery(t, "recovered identity and both listeners", func() bool { return restoredPin.Load() && open(rule) && open(rev) })
			}
			code.Store(int32(tc.later))
			if tc.first != 200 {
				waitRecovery(t, "stale file removed and listeners withdrawn", func() bool {
					_, err := os.Stat(store.path)
					return os.IsNotExist(err) && !open(rule) && !open(rev)
				})
			}
			waitRecovery(t, "continued sync retries", func() bool { return requests.Load() >= 2 })
			if badRequest.Load() || open(rule) || open(rev) || (!tc.restores && restoredPin.Load()) {
				t.Fatal("unauthorized control connection, heartbeat or listener")
			}
		})
	}
}

// 两个真实进程使用不同的 TLS 身份。先在线重启出口，再让入口、出口
// 同时失联冷启，最后复联一次，验证此后失联不再受冷启动期限限制。
func testRecoveryTLSProcess(t *testing.T) {
	t.Setenv("LOCAL_DEMO", "1")
	oldPorts, oldEnv, oldTunnel := ports, env, localTunnelPort
	t.Cleanup(func() { ports, env, localTunnelPort = oldPorts, oldEnv, oldTunnel })
	ports, localTunnelPort = nodePorts{}, 0
	env.proxy, env.bindInbound = nil, []string{"127.0.0.1"}
	target, opens := echoTCP(t)
	rule := loopbackListener(t)
	inCert, err := freshNodeIdentity()
	if err != nil {
		t.Fatal(err)
	}
	inPin := spkiPin(inCert.Leaf)
	out := &syncResp{Type: "out", TunnelProto: "tls", TunnelKey: "fixture", Interval: 1,
		TLSPeers: map[uint]map[uint]string{10: {1: inPin}},
		Rules:    []ruleCfg{{ID: 1, TLSFromGroup: 10, Targets: []string{target}}}}
	var in *syncResp
	var online, syncedIn, syncedOut atomic.Bool
	online.Store(true)
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req syncReq
		if r.URL.Path != syncPath || !online.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.UID {
		case "out":
			json.NewEncoder(w).Encode(out)
			syncedOut.Store(true)
		case "in":
			json.NewEncoder(w).Encode(in)
			syncedIn.Store(true)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	t.Cleanup(panel.Close)
	setup := func(uid string) (string, *recoveryStore) {
		dir := t.TempDir()
		id := filepath.Join(dir, "custom_id")
		if err := os.WriteFile(id, []byte(uid), 0600); err != nil {
			t.Fatal(err)
		}
		store, err := newRecoveryStore(id, panel.URL+syncPath, "fixture", uid, recoveryScope(false, false, 0, nil), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return dir, store
	}
	outDir, outStore := setup("out")
	bootOut := func(oldPin string) *recoveredNode {
		stop := startRecoveryProcess(t, outDir, panel.URL, 0)
		var saved *recoveredNode
		waitRecovery(t, "fresh online TLS identity and dynamic port", func() bool {
			saved, err = outStore.load(time.Now())
			return err == nil && saved != nil && saved.ports["tls"] > 0 && spkiPin(saved.identity.Leaf) != oldPin
		})
		stop()
		return saved
	}
	first := bootOut("")
	current := bootOut(spkiPin(first.identity.Leaf))
	if first.ports["tls"] != current.ports["tls"] {
		t.Fatal("online restart dropped available dynamic port")
	}
	online.Store(false)
	syncedOut.Store(false)
	inDir, inStore := setup("in")
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(current.ports["tls"]))
	in = &syncResp{Type: "in", Interval: 1, TLSPeers: map[uint]map[uint]string{20: {2: spkiPin(current.identity.Leaf)}},
		Rules: []ruleCfg{{ID: 1, ListenPort: rule.Addr().(*net.TCPAddr).Port, Targets: []string{target}, Proto: "tcp",
			Out: &outCfg{GroupID: 20, NodeIDs: []uint{2}, Key: "fixture", Proto: "tls", Addrs: []string{addr}}}}}
	if err := inStore.save(time.Now(), in, inCert, nil); err != nil {
		t.Fatal(err)
	}
	// 父进程持有正确的隧道密钥，但其证书未登记，离线期间也必须被拒绝。
	unknown, err := nodeClientTLS(spkiPin(current.identity.Leaf), nil)
	if err != nil {
		t.Fatal(err)
	}
	startRecoveryProcess(t, outDir, panel.URL, 0)
	waitRecovery(t, "offline egress", func() bool {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return false
		}
		defer conn.Close()
		if muxHandshake(tls.Client(conn, unknown), out.TunnelKey, time.Now().Add(time.Second)) == nil {
			t.Fatal("offline TLS accepted an unregistered peer")
		}
		return true
	})
	rule.Close()
	startRecoveryProcess(t, inDir, panel.URL, 0)
	var live net.Conn
	waitRecovery(t, "offline ingress", func() bool {
		live, err = net.DialTimeout("tcp", rule.Addr().String(), 100*time.Millisecond)
		return err == nil
	})
	defer live.Close()
	roundTripTunnel(t, live, []byte("offline"))
	online.Store(true)
	waitRecovery(t, "both nodes resynced", func() bool { return syncedIn.Load() && syncedOut.Load() })
	online.Store(false)
	time.Sleep(4200 * time.Millisecond) // 超过两个子进程的 4 秒恢复期限
	roundTripTunnel(t, live, []byte("still connected"))
	next, err := net.DialTimeout("tcp", rule.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	roundTripTunnel(t, next, []byte("new connection"))
	if opens.Load() != 2 {
		t.Fatal("unexpected target connections")
	}
}
