package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// 测试用独立目录内的真实节点进程及回环控制通道，不读写已安装的节点。
// FWDPANEL_TEST_ROLLOUT=1 go test -run TestUpgradeProcess -count=1
func TestUpgradeProcess(t *testing.T) {
	if os.Getenv("FWDPANEL_TEST_ROLLOUT") != "1" {
		t.Skip("real process test")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	build := func(name, v string) []byte {
		path := filepath.Join(dir, name)
		cmd := exec.Command("go", "build", "-ldflags", "-s -w -X main.version="+v, "-o", path, ".")
		cmd.Env = append(os.Environ(), "GOPROXY=off")
		if data, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v", data, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	old := build("nodeclient", "0.15.9-dev")
	newer := build("release", "0.16.0-dev")
	latest := build("latest", "0.17.0-dev")
	exe := filepath.Join(dir, "nodeclient")
	if err := os.Chmod(exe, 0700); err != nil {
		t.Fatal(err)
	}
	var artifact atomic.Value
	var offline, fault, lost atomic.Bool
	type update struct {
		ws     *websocket.Conn
		report *serviceReport
	}
	updates := make(chan update, 100)
	occupied, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/download/nodeclient_" + buildArch:
			w.Write(artifact.Load().([]byte))
		case "/api/v1/node/sync":
			var req syncReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			if req.UID != "test-uid" || r.Header.Get("Authorization") != "Bearer secret" {
				t.Errorf("wrong identity %q", req.UID)
			}
			if req.Version == "0.15.9-dev" {
				lost.Store(false)
			}
			resp := syncResp{Type: "in", Interval: 1}
			if fault.Load() && req.Version == "0.16.0-dev" {
				resp.Rules = []ruleCfg{{ID: 1, Proto: "tcp", ListenPort: occupied.Addr().(*net.TCPAddr).Port, Targets: []string{"127.0.0.1:1"}}}
			}
			json.NewEncoder(w).Encode(resp)
		case "/api/v1/node/ws":
			if lost.Load() {
				w.WriteHeader(503)
				return
			}
			u := websocket.Upgrader{}
			ws, err := u.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()
			for {
				var msg ctlMsg
				if err := ws.ReadJSON(&msg); err != nil {
					return
				}
				if msg.T == "service" && msg.Service != nil {
					if offline.Load() && msg.Service.UpgradeState == "verifying" {
						lost.Store(true)
						return
					}
					updates <- update{ws, msg.Service}
				}
			}
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	cmd := exec.Command(exe, "-u", srv.URL, "-t", "secret", "-enable-upgrade", "-enable-restart")
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "NO_PUBLIC_IP=1", "UUID=test-uid", "BIND_INBOUND=127.0.0.1", "HEALTH_CHECK=0"}
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	defer func() {
		cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-done
			t.Error("guardian did not stop")
		}
	}()
	wait := func(id, state, reason string) update {
		t.Helper()
		deadline := time.After(22 * time.Second)
		for {
			select {
			case m := <-updates:
				if !m.report.UpgradeEnabled || !m.report.RestartEnabled {
					t.Fatal(m.report)
				}
				if m.report.UpgradeID == id && m.report.UpgradeState == state && m.report.UpgradeReason == reason {
					return m
				}
			case <-deadline:
				t.Fatalf("timeout awaiting %s %s", state, reason)
			case err := <-done:
				t.Fatalf("node exited: %v", err)
			}
		}
	}
	current := wait("", "", "")
	run := func(seq, version string, data []byte, state, reason string, want []byte) {
		t.Helper()
		id := strings.Repeat(seq, 32)
		artifact.Store(data)
		spec := &upgradeSpec{Version: version, Arch: buildArch, VerifySec: 5, Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
		if err := current.ws.WriteJSON(ctlMsg{T: "rollout", SID: id, Boot: current.report.Boot, Upgrade: spec}); err != nil {
			t.Fatal(err)
		}
		var verify update
		if state == "succeeded" {
			verify = wait(id, "verifying", "")
		}
		next := wait(id, state, reason)
		if next.report.Boot == current.report.Boot || verify.report != nil && verify.report.Boot != next.report.Boot {
			t.Fatal("incorrect boot continuity")
		}
		body, err := os.ReadFile(exe)
		info, _ := os.Stat(exe)
		if err != nil || !bytes.Equal(body, want) || info.Mode().Perm() != 0700 {
			t.Fatal("wrong installed binary or mode")
		}
		if _, err := os.Lstat(exe + ".rollout-" + id); !os.IsNotExist(err) {
			t.Fatal("staging path remains")
		}
		current = next
	}
	run("1", "0.16.0-dev", old, "rolled_back", "wrong_version", old)
	fault.Store(true)
	run("2", "0.16.0-dev", newer, "rolled_back", "listener", old)
	fault.Store(false)
	offline.Store(true)
	run("3", "0.16.0-dev", newer, "rolled_back", "disconnected", old)
	offline.Store(false)
	run("4", "0.16.0-dev", newer, "succeeded", "", newer)
	run("5", "0.17.0-dev", latest, "succeeded", "", latest)
	sid := strings.Repeat("a", 32)
	if err := current.ws.WriteJSON(ctlMsg{T: "service_cmd", D: "restart", SID: sid, Boot: current.report.Boot}); err != nil {
		t.Fatal(err)
	}
	restarted := wait("", "", "")
	if restarted.report.Receipt != sid || restarted.report.Boot == current.report.Boot {
		t.Fatal("restart receipt missing")
	}
}
