package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testSpec() upgradeSpec {
	var major int
	if _, err := fmt.Sscanf(strings.TrimPrefix(version, "v"), "%d.", &major); err != nil {
		panic(err)
	}
	return upgradeSpec{Version: fmt.Sprintf("%d.0.0", major+1), Arch: buildArch, SHA256: strings.Repeat("a", 64), Size: 1 << 20, VerifySec: 5}
}

func TestUpgradeValidation(t *testing.T) {
	for _, tc := range []struct {
		to, from string
		want     bool
	}{
		{"0.16.0-dev", "0.15.9-dev", true}, {"v0.16.0", "0.16.0-dev", true},
		{"1.0.0-rc.11", "1.0.0-rc.9", true}, {"1.0.0-rc.9", "1.0.0-rc.11", false},
		{"0.16.0-dev", "0.16.0-dev", false}, {"0.16.0-dev", "0.16.0", false},
		{"0.16.0+meta", "0.16.0+other", false}, {"0.16.0", "1.0.0", false},
		{"0.16.0-01", "0.15.0", false}, {"1.0.0", "0.15.0-alpha.01", false},
		{"1.0.0", "0.15", false}, {"1.0.0+", "0.15.0", false}, {"1.0.0\n", "0.1.0", false},
	} {
		if newerNodeVersion(tc.to, tc.from) != tc.want {
			t.Errorf("%s -> %s", tc.from, tc.to)
		}
	}
	valid := testSpec()
	if !valid.valid() {
		t.Fatal("valid spec rejected")
	}
	for _, alter := range []func(*upgradeSpec){
		func(u *upgradeSpec) { u.Arch = "../" + buildArch },
		func(u *upgradeSpec) { u.Version = version },
		func(u *upgradeSpec) { u.Size-- },
		func(u *upgradeSpec) { u.Size = 128<<20 + 1 },
		func(u *upgradeSpec) { u.VerifySec = 4 },
		func(u *upgradeSpec) { u.VerifySec = 121 },
		func(u *upgradeSpec) { u.SHA256 = strings.Repeat("Z", 64) },
		func(u *upgradeSpec) { u.SHA256 = strings.Repeat("a", 63) },
	} {
		spec := valid
		alter(&spec)
		if spec.valid() {
			t.Fatalf("invalid spec accepted: %+v", spec)
		}
	}
	spec, _ := json.Marshal(valid)
	for _, field := range []string{"url", "path", "script", "command"} {
		var bad upgradeSpec
		data := append(spec[:len(spec)-1:len(spec)-1], []byte(`,"`+field+`":"x"}`)...)
		if err := json.Unmarshal(data, &bad); err != nil || bad.valid() {
			t.Fatalf("accepted %s", data)
		}
	}
}

func TestUpgradeOptIn(t *testing.T) {
	t.Setenv("LOCAL_DEMO", "0")
	t.Setenv("DISABLE_EXECUTE", "0")
	panel := "https://panel.invalid"
	if !upgradeAllowed(true, panel) || !upgradeAllowed(true, "http://127.0.0.1") || !upgradeAllowed(true, "http://[::1]") ||
		upgradeAllowed(true, "http://panel.invalid") || upgradeAllowed(false, panel) || upgradeAllowed(true, "https://user@panel.invalid") {
		t.Fatal("unexpected panel policy")
	}
	f := flag.NewFlagSet("test", flag.ContinueOnError)
	enabled := f.Bool("enable-upgrade", false, "")
	hot := f.Bool("hot-upgrade", true, "")
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte("enable-upgrade: true\nhot-upgrade: false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadNodeConfig(f, path); err != nil || !*enabled || *hot {
		t.Fatal("YAML opt-in ignored")
	}
	for _, name := range []string{"LOCAL_DEMO", "DISABLE_EXECUTE"} {
		t.Setenv(name, "1")
		if upgradeAllowed(true, panel) {
			t.Fatalf("%s ignored", name)
		}
		t.Setenv(name, "0")
	}
}

func testInstall(t *testing.T) (string, os.FileInfo) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "nodeclient")
	if err := os.WriteFile(exe, []byte("original"), 0700); err != nil {
		t.Fatal(err)
	}
	info := safeInstall(exe)
	if info == nil {
		t.Fatal("private directory rejected")
	}
	return exe, info
}

func TestUpgradePrivateStaging(t *testing.T) {
	t.Setenv("LOCAL_DEMO", "0")
	t.Setenv("DISABLE_EXECUTE", "0")
	exe, info := testInstall(t)
	link := exe + ".symlink"
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	if safeInstall(link) != nil || sameInstall(link, info) {
		t.Fatal("symlink accepted")
	}
	if err := os.Chmod(exe, 0720); err != nil {
		t.Fatal(err)
	}
	if safeInstall(exe) != nil {
		t.Fatal("group writable image accepted")
	}
	if err := os.Chmod(exe, 0700); err != nil {
		t.Fatal(err)
	}
	trial := upgradeTrial{ID: strings.Repeat("1", 32), Spec: testSpec()}
	data := bytes.Repeat([]byte{0}, int(trial.Spec.Size))
	for _, tc := range []struct{ name, want string }{
		{"redirect", "download"}, {"short", "size"}, {"oversize", "size"}, {"wrong digest", "sha256"}, {"wrong binary", "architecture"}, {"existing stage", "storage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var called atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called.Add(1)
				if r.URL.Path != "/download/nodeclient_"+buildArch || r.Header.Get("Authorization") != "" {
					t.Error("unexpected request")
				}
				switch tc.name {
				case "redirect":
					http.Redirect(w, r, "/alternate", 302)
				case "short":
					w.Write(data[:len(data)-1])
				case "oversize":
					w.Write(data)
					w.Write([]byte{0})
				default:
					w.Write(data)
				}
			}))
			defer srv.Close()
			if tc.name == "wrong binary" {
				trial.Spec.SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
			}
			stage := trial.stage(exe)
			if tc.name == "existing stage" {
				if err := os.Symlink(filepath.Dir(exe), filepath.Dir(stage)); err != nil {
					t.Fatal(err)
				}
			}
			if got := trial.download(srv.URL, exe, info.Mode()); got != tc.want || called.Load() != 1 {
				t.Fatalf("got %q want %q HTTP count %d", got, tc.want, called.Load())
			}
			if tc.name != "existing stage" {
				if _, err := os.Lstat(filepath.Dir(stage)); !os.IsNotExist(err) {
					t.Error("leaked stage")
				}
			}
			if !sameInstall(exe, info) {
				t.Error("original changed")
			}
		})
	}
}

func TestUpgradeBoundary(t *testing.T) {
	t.Setenv("LOCAL_DEMO", "0")
	t.Setenv("DISABLE_EXECUTE", "0")
	defer restoreTraffic(takeTraffic())
	c, read := servicePair(t, false)
	s := c.service
	c.url = "http://127.0.0.1"
	s.executable, s.image = testInstall(t)
	spec := testSpec()
	m := ctlMsg{T: "rollout", Boot: s.boot, SID: strings.Repeat("a", 32), Upgrade: &spec}
	check := func(want string) {
		t.Helper()
		c.handle(m)
		if ack := read(); ack.T != "rollout_ack" || ack.D != want || ack.SID != m.SID || ack.Boot != s.boot || ack.Service.Arch != buildArch {
			t.Fatalf("want %s got %+v", want, ack)
		}
	}
	c.handle(ctlMsg{T: "upgrade"})
	check("disabled")
	s.upgradeEnabled = true
	m.Force = true
	check("invalid")
	m.Force = false
	m.Boot = "old"
	check("stale")
	m.Boot = s.boot
	c.maintenance.Lock()
	check("busy")
	c.maintenance.Unlock()
	udpConns.Add(1)
	check("active")
	udpConns.Add(-1)
	s.out.faults = 1
	check("failed")
	s.out.faults = 0
	j := &serviceJob{sid: m.SID, ws: c.ws, deadline: time.Now().Add(5 * time.Second), upgrade: &upgradeTrial{ID: m.SID, Spec: spec}}
	var calls int
	replace := func(path string, args, vars []string) error {
		calls++
		if path != s.executable || !strings.Contains(vars[len(vars)-1], watchEnv+"=") {
			t.Error("unexpected exec target")
		}
		return errors.New("test")
	}
	begin := func(want string) {
		t.Helper()
		if got := c.beginUpgrade(j, replace); got != want {
			t.Fatalf("want %q got %q", want, got)
		}
	}
	tcpConns.Add(1)
	begin("active")
	tcpConns.Add(-1)
	addTraffic(42, 123)
	begin("active")
	if d := takeTraffic(); d[42] != 123 {
		t.Fatal("lost traffic")
	}
	s.out.faults = 1
	begin("listener")
	s.out.faults = 0
	j.ws = nil
	begin("stale")
	j.ws = c.ws
	if calls != 0 {
		t.Fatal("rejected exec called")
	}
	begin("launch")
	if ack := read(); ack.D != "staging" || calls != 1 {
		t.Fatal(ack)
	}
	s.setUpgrade(j.sid, "failed", "launch")
	check("stale")
	for range 2 {
		c.sendService(c.ws)
		if r := read().Service; r.UpgradeID != j.sid || r.UpgradeState != "failed" || r.UpgradeReason != "launch" {
			t.Fatal("lost receipt")
		}
	}
}

func TestUpgradeWindow(t *testing.T) {
	now := time.Now()
	w := upgradeWindow{started: now, duration: 5 * time.Second}
	if w.expired(now.Add(30*time.Second)) != "timeout" || w.ready(now) || w.ready(now.Add(4999*time.Millisecond)) || !w.ready(now.Add(5*time.Second)) {
		t.Fatal("verification window bypassed")
	}
	w.first = time.Time{}
	if w.ready(now.Add(6*time.Second)) || w.expired(now.Add(18*time.Second)) != "disconnected" || w.expired(now.Add(51*time.Second)) != "timeout" {
		t.Fatal("interruption not respected")
	}
}
