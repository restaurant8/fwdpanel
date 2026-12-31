package main

import (
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// 测试只打开回环 WebSocket，不启动控制主循环。测试中的重启边界由本地替身接管。
func servicePair(t *testing.T, restart bool) (*control, func() ctlMsg) {
	t.Helper()
	peer := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := websocket.Upgrader{}
		ws, err := u.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		peer <- ws
	}))
	t.Cleanup(server.Close)
	d := websocket.Dialer{HandshakeTimeout: time.Second}
	client, _, err := d.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ws := <-peer
	t.Cleanup(func() { client.Close(); ws.Close() })
	c := &control{url: server.URL, ws: client, in: newIngress(), nudge: make(chan struct{}, 1)}
	c.service = newService(c.in, &egress{}, restart)
	c.service.synced()
	read := func() ctlMsg {
		t.Helper()
		ws.SetReadDeadline(time.Now().Add(2 * time.Second))
		var m ctlMsg
		if err := ws.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	return c, read
}

func TestServiceBootAndOptIn(t *testing.T) {
	old := env.disableExec
	env.disableExec = false
	defer func() { env.disableExec = old }()
	receipt := strings.Repeat("a", 32)
	t.Setenv(receiptEnv, receipt)
	c, read := servicePair(t, false)
	c.sendService(c.ws)
	m := read()
	if m.T != "service" || m.Service == nil {
		t.Fatalf("no initial service message: %+v", m)
	}
	r := m.Service
	if !serviceID.MatchString(r.Boot) || r.Receipt != receipt || r.RestartEnabled || r.Generation != 1 ||
		r.Faults != 0 || r.Active != 0 || r.SyncAgeSec > 2 || os.Getenv(receiptEnv) != "" {
		t.Fatalf("%+v", r)
	}
	c.handle(ctlMsg{T: "service_cmd", SID: strings.Repeat("1", 32), D: "restart", Boot: r.Boot, Force: true})
	if resp := read(); resp.T != "service_ack" || resp.D != "disabled" || resp.Boot != r.Boot {
		t.Fatal(resp)
	}
	if next := c.reportService(); next.Boot != r.Boot || next.Receipt != receipt {
		t.Fatal(next)
	}
	fs := flag.NewFlagSet("svc", flag.ContinueOnError)
	enabled := fs.Bool("enable-restart", false, "")
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte("enable-restart: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadNodeConfig(fs, path); err != nil || !*enabled {
		t.Fatal(err)
	}
	env.disableExec = true
	blocked, _ := servicePair(t, *enabled)
	if next := blocked.reportService(); next.RestartEnabled || next.Boot == r.Boot || next.Receipt != "" {
		t.Fatal(next)
	}
}

func TestServiceRefreshAndCommandGuard(t *testing.T) {
	c, read := servicePair(t, true)
	cmd := func(id, op string) ctlMsg {
		return ctlMsg{T: "service_cmd", SID: strings.Repeat(id, 32), Boot: c.service.boot, D: op}
	}
	check := func(m ctlMsg, want string) ctlMsg {
		t.Helper()
		got := read()
		if got.T != "service_ack" || got.Boot != c.service.boot || got.SID != m.SID || got.D != want {
			t.Fatalf("want %s got %+v", want, got)
		}
		return got
	}
	for _, id := range []string{"", strings.Repeat("A", 32), strings.Repeat("f", 33)} {
		c.handle(ctlMsg{T: "service_cmd", SID: id, Boot: c.service.boot, D: "refresh"})
	}
	stale := cmd("1", "restart")
	stale.Boot = strings.Repeat("f", 32)
	c.handle(stale)
	check(stale, "stale")
	invalid := cmd("2", "other")
	c.handle(invalid)
	check(invalid, "invalid")
	invalid = cmd("3", "restart")
	invalid.Auto, invalid.Force = true, true
	c.handle(invalid)
	check(invalid, "invalid")
	m := cmd("4", "refresh")
	c.handle(m)
	c.handle(m)
	if len(c.service.requests) != 1 || c.maintenance.TryLock() {
		t.Fatal("duplicate or missing reservation")
	}
	busy := cmd("5", "restart")
	c.handle(busy)
	check(busy, "busy")
	job := <-c.service.requests
	c.service.synced()
	c.finishService(job, true)
	if got := check(m, "refreshed").Service; got == nil || got.Generation != 2 || got.Boot != m.Boot {
		t.Fatal(got)
	}
	c.handle(m)
	check(m, "refreshed")
	if len(c.service.requests) != 0 {
		t.Fatal("replayed request")
	}
	failed := cmd("6", "refresh")
	c.handle(failed)
	c.finishService(<-c.service.requests, false)
	check(failed, "failed")
	expired := cmd("7", "refresh")
	c.handle(expired)
	job = <-c.service.requests
	job.deadline = time.Now().Add(-time.Second)
	c.finishService(job, true)
	check(expired, "stale")
	active := cmd("8", "restart")
	udpConns.Add(1)
	c.handle(active)
	udpConns.Add(-1)
	check(active, "active")
	if !c.maintenance.TryLock() {
		t.Fatal("maintenance reservation leaked")
	}
	c.maintenance.Unlock()
}

func TestServiceDemoOnlyRestarts(t *testing.T) {
	t.Setenv("LOCAL_DEMO", "1")
	t.Setenv("DISABLE_EXECUTE", "0")
	t.Setenv("SHELL", "/nonexistent")
	prev := env
	defer func() { env = prev }()
	if err := loadEnv(); err != nil {
		t.Fatal(err)
	}
	c, read := servicePair(t, true)
	if !blockSystemCommands() || !c.reportService().RestartEnabled {
		t.Fatal("demo privilege mismatch")
	}
	c.enableTerm = true
	c.handle(ctlMsg{T: "open", SID: "demo"})
	if got := read(); got.T != "exit" || got.D != "该节点没有开启在线终端" {
		t.Fatal(got)
	}
	c.url = "http://127.0.0.1"
	c.configureUpgrade(true)
	if c.reportService().UpgradeEnabled {
		t.Fatal("demo enabled rollout")
	}
	if _, err := managedNodeService(); err == nil {
		t.Fatal("demo reported managed service")
	}
	if err := runUninstallWorker(""); err == nil || err.Error() != "本节点未开放远程卸载" {
		t.Fatal(err)
	}
	t.Setenv("DISABLE_EXECUTE", "1")
	if err := loadEnv(); err != nil || c.reportService().RestartEnabled {
		t.Fatal(err)
	}
	c.handle(ctlMsg{T: "service_cmd", SID: strings.Repeat("b", 32), Boot: c.service.boot, D: "restart", Force: true})
	if got := read(); got.D != "disabled" {
		t.Fatal(got)
	}
}

func TestServiceRestartGuard(t *testing.T) {
	c, read := servicePair(t, true)
	defer restoreTraffic(takeTraffic())
	if !c.service.restartEnabled {
		t.Fatal("flag ignored")
	}
	j := &serviceJob{ws: c.ws, sid: strings.Repeat("a", 32), restart: true, deadline: time.Now().Add(8 * time.Second)}
	calls := 0
	replace := func(path string, args, vars []string) error {
		calls++
		if path != c.service.executable || !slices.Equal(os.Args, args) || !slices.Contains(vars, receiptEnv+"="+j.sid) {
			t.Fatal("unexpected process or arguments")
		}
		m := read()
		if m.T != "service_ack" || m.D != "accepted" || m.SID != j.sid || m.Boot != c.service.boot {
			t.Fatal(m)
		}
		return errors.New("simulated failure")
	}
	j.auto = true
	if code := c.restartService(j, replace); code != "recovered" {
		t.Fatal(code)
	}
	c.serviceAck(j, "recovered")
	if m := read(); m.D != "recovered" || m.Service == nil || m.Service.Faults != 0 {
		t.Fatal(m)
	}
	j.auto = false
	tcpConns.Add(1)
	code := c.restartService(j, replace)
	tcpConns.Add(-1)
	if code != "active" {
		t.Fatal(code)
	}
	addTraffic(42, 100)
	if code := c.restartService(j, replace); code != "active" {
		t.Fatal(code)
	}
	if delta := takeTraffic(); delta[42] != 100 {
		t.Fatal(delta)
	}
	current := c.ws
	c.ws = nil
	if code := c.restartService(j, replace); code != "stale" {
		t.Fatal(code)
	}
	c.ws = current
	j.deadline = time.Now().Add(-time.Second)
	if code := c.restartService(j, replace); code != "stale" {
		t.Fatal(code)
	}
	j.deadline = time.Now().Add(8 * time.Second)
	if calls != 0 {
		t.Fatalf("rejected commands executed %d times", calls)
	}
	if code := c.restartService(j, replace); code != "failed" || calls != 1 {
		t.Fatal(code, calls)
	}
	j.force = true
	tcpConns.Add(1)
	code = c.restartService(j, replace)
	tcpConns.Add(-1)
	if code != "failed" || calls != 2 {
		t.Fatal(code, calls)
	}
	// 写回执失败时连显式强制重启也不能执行。
	c.ws.Close()
	if code := c.restartService(j, replace); code != "stale" || calls != 2 {
		t.Fatal(code, calls)
	}
	c.service.executable = filepath.Join(t.TempDir(), "missing")
	if code := c.restartService(j, replace); code != "failed" || calls != 2 {
		t.Fatal(code, calls)
	}
	for range 65 {
		c.service.remember(time.Now().String(), "failed")
	}
	if len(c.service.recent) > 64 || len(c.service.order) != 64 {
		t.Fatal("unbounded service history")
	}
}
