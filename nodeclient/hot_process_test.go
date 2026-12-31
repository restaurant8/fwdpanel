package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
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

// 可选真实看护 + 双工作进程交接测试。只使用回环及本轮单独编译的两个版本。
// FWDPANEL_TEST_ROLLOUT=1 go test -run TestHotProcessContinuity -count=1
func TestHotProcessContinuity(t *testing.T) {
	if os.Getenv("FWDPANEL_TEST_ROLLOUT") != "1" {
		t.Skip("real process test")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const oldVersion = "0.24.0-dev"
	const releaseVersion = "0.24.1-dev"
	build := func(name, v string) []byte {
		path := filepath.Join(dir, name)
		cmd := exec.Command("go", "build", "-trimpath", "-ldflags", "-s -w -X main.version="+v, "-o", path, ".")
		cmd.Env = append(os.Environ(), "GOPROXY=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v", out, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	original, release := build("nodeclient", oldVersion), build("candidate", releaseVersion)
	exe := filepath.Join(dir, "nodeclient")
	if err = os.Chmod(exe, 0700); err != nil {
		t.Fatal(err)
	}

	// 已写入 commit，但接管确认丢失时，看护必须恢复原程序及权限。
	t.Run("restoreAfterLostActivation", func(t *testing.T) {
		trial := upgradeTrial{ID: strings.Repeat("b", 32), Spec: upgradeSpec{
			Version: releaseVersion, Arch: buildArch, Hot: true, VerifySec: 5,
			SHA256: fmt.Sprintf("%x", sha256.Sum256(release)), Size: int64(len(release)),
		}}
		stage := trial.stage(exe)
		if err := os.Mkdir(filepath.Dir(stage), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stage, release, 0700); err != nil {
			t.Fatal(err)
		}
		old, candidate := safeInstall(exe), safeInstall(stage)
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		replaced := false
		reason := trial.promote(exe, old, candidate, w, func() bool {
			replaced = sameInstall(exe, candidate)
			return false
		})
		if reason != "commit" || !replaced || !sameInstall(exe, old) {
			t.Fatalf("rollback failed: %q, replaced=%t", reason, replaced)
		}
		if _, err := os.Lstat(filepath.Dir(stage)); !os.IsNotExist(err) {
			t.Fatal("private stage directory leaked")
		}
	})

	target := loopbackListener(t)
	go func() {
		for {
			c, err := target.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); c.SetDeadline(time.Now().Add(90 * time.Second)); io.Copy(c, c) }()
		}
	}()
	entry, other := loopbackListener(t), loopbackListener(t)
	port := entry.Addr().(*net.TCPAddr).Port
	otherPort := other.Addr().(*net.TCPAddr).Port
	entry.Close()
	other.Close()

	type update struct {
		ws     *websocket.Conn
		report *serviceReport
	}
	reports := make(chan update, 128)
	var artifact atomic.Value
	var failTrial, offline atomic.Bool
	var revision, applied atomic.Int32
	var unavailable atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/download/nodeclient_" + buildArch:
			w.Write(artifact.Load().([]byte))
		case syncPath:
			var req syncReq
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.UID != "hot-fixture" || r.Header.Get("Authorization") != "Bearer test-local" {
				w.WriteHeader(403)
				t.Error("unexpected identity")
				return
			}
			if offline.Load() || req.Version == releaseVersion && failTrial.Load() {
				unavailable.Add(1)
				w.WriteHeader(503)
				return
			}
			rev := revision.Load()
			rule := ruleCfg{ID: 1, ListenPort: port, Targets: []string{target.Addr().String()}, Proto: "both", TLS: &tlsCfg{Mode: 1, SNIs: []string{"fixed.invalid"}}}
			cfg := syncResp{Type: "in", GroupID: 1, Interval: 1, Rules: []ruleCfg{rule}}
			if rev >= 1 {
				cfg.Rules = append(cfg.Rules, ruleCfg{ID: 2, ListenPort: otherPort, Targets: rule.Targets, Proto: "tcp"})
			}
			if rev >= 2 {
				cfg.Rules = cfg.Rules[1:]
			}
			json.NewEncoder(w).Encode(cfg)
			applied.Store(rev)
		case "/api/v1/node/ws":
			ws, err := new(websocket.Upgrader).Upgrade(w, r, nil)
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
					select {
					case reports <- update{ws, msg.Service}:
					case <-t.Context().Done():
						return
					}
				}
			}
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	proc := exec.Command(exe, "-u", server.URL, "-t", "test-local", "-enable-upgrade", "-enable-restart")
	proc.Dir = dir
	proc.Env = []string{"HOME=" + dir, "UUID=hot-fixture", "NO_PUBLIC_IP=1", "BIND_INBOUND=127.0.0.1", "HEALTH_CHECK=0"}
	proc.Stderr = os.Stderr
	if err = proc.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- proc.Wait(); close(done) }()
	defer func() {
		proc.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			proc.Process.Kill()
			<-done
			t.Error("manager did not stop")
		}
	}()

	dial := func() net.Conn {
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", entry.Addr().String(), &tls.Config{InsecureSkipVerify: true, ServerName: "fixed.invalid"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	var held net.Conn
	var probes int
	wait := func(match func(*serviceReport) bool, probe bool) update {
		t.Helper()
		timeout := time.NewTimer(25 * time.Second)
		defer timeout.Stop()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-timeout.C:
				t.Fatal("timed out waiting for service report")
			case err := <-done:
				t.Fatalf("manager exited: %v", err)
			case event := <-reports:
				if match(event.report) {
					return event
				}
			case <-tick.C:
				if probe {
					roundTripTunnel(t, held, []byte("retained"))
					c := dial()
					roundTripTunnel(t, c, []byte("new"))
					c.Close()
					probes++
				}
			}
		}
	}
	current := wait(func(r *serviceReport) bool { return r.HotUpgrade && r.UpgradeEnabled }, false)
	held = dial()
	defer held.Close()
	roundTripTunnel(t, held, []byte("before"))
	startingBoot := current.report.Boot
	run := func(id string, program []byte, status string) {
		t.Helper()
		id = strings.Repeat(id, 32)
		artifact.Store(program)
		spec := upgradeSpec{Hot: true, Version: releaseVersion, Arch: buildArch, SHA256: fmt.Sprintf("%x", sha256.Sum256(program)), Size: int64(len(program)), VerifySec: 5}
		if err := current.ws.WriteJSON(ctlMsg{T: "rollout", Boot: current.report.Boot, SID: id, Upgrade: &spec}); err != nil {
			t.Fatal(err)
		}
		current = wait(func(r *serviceReport) bool { return r.UpgradeID == id && r.UpgradeState == status }, true)
		want := original
		if status == "succeeded" {
			want = release
		}
		data, err := os.ReadFile(exe)
		if err != nil || !bytes.Equal(data, want) {
			t.Fatal("wrong installed program")
		}
		if (status == "succeeded") == (current.report.Boot == startingBoot) {
			t.Fatal("unexpected process identity")
		}
		roundTripTunnel(t, held, []byte(status))
	}
	run("1", original, "failed")
	failTrial.Store(true)
	run("2", release, "failed")
	failTrial.Store(false)
	if unavailable.Load() == 0 {
		t.Fatal("candidate did not observe the outage")
	}
	run("3", release, "succeeded")
	if current.report.Draining < 1 || current.report.HotUpgrade {
		t.Fatal("missing drain gate")
	}
	if probes < 10 {
		t.Fatal("insufficient traffic during handoff")
	}
	t.Logf("successful paired long/short TLS checks across verification, rollback and commit: %d", probes)
	syncNow := func() {
		if err := current.ws.WriteJSON(ctlMsg{T: "sync"}); err != nil {
			t.Fatal(err)
		}
	}
	deadline := func(ready func() bool) {
		t.Helper()
		until := time.Now().Add(5 * time.Second)
		for !ready() {
			if time.Now().After(until) {
				t.Fatal("sync timeout")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	revision.Store(1)
	syncNow()
	deadline(func() bool { return applied.Load() == 1 })
	current = wait(func(r *serviceReport) bool { return r.Generation > current.report.Generation && r.Draining > 0 }, true)
	roundTripTunnel(t, held, []byte("unrelated rule"))
	lossCount := unavailable.Load()
	offline.Store(true)
	syncNow()
	deadline(func() bool { return unavailable.Load() > lossCount })
	roundTripTunnel(t, held, []byte("panel offline"))
	fresh := dial()
	roundTripTunnel(t, fresh, []byte("new offline"))
	fresh.Close()
	offline.Store(false)
	revision.Store(2)
	syncNow()
	deadline(func() bool { return applied.Load() == 2 })
	wait(func(r *serviceReport) bool { return r.HotUpgrade && r.Draining == 0 }, false)
	held.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := held.Read(make([]byte, 1)); err == nil {
		t.Fatal("deleted TLS rule retained a live stream")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("authorization revocation timeout")
	}
}
