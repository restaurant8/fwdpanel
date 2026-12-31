package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func recoveryFixture(t *testing.T) (*recoveryStore, *syncResp, *tls.Certificate) {
	t.Helper()
	s, err := newRecoveryStore(filepath.Join(t.TempDir(), "custom-id"), "https://panel.example", "secret-token", "node-A", "config", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := freshNodeIdentity()
	if err != nil {
		t.Fatal(err)
	}
	pin := spkiPin(cert.Leaf)
	r := &syncResp{Type: "in", Global: []globalHint{{GroupID: 1}}, GlobalTTL: 12, Interval: 4,
		TLSPeers: map[uint]map[uint]string{12: {7: pin}}, Rules: []ruleCfg{{
			ID: 5, ListenPort: 20000, Targets: []string{"internal.example:1234"},
			Out: &outCfg{GroupID: 12, NodeIDs: []uint{7}, Key: "private-tunnel-key"},
		}}}
	return s, r, cert
}

func TestRecoveryRoundTrip(t *testing.T) {
	s, r, cert := recoveryFixture(t)
	r.PanelMove = testMove("https://new.example")
	r.PanelBackups = &panelBackups{URLs: []string{"https://backup.example"}}
	now := time.Now()
	if err := s.save(now, r, cert, nil); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(s.path)
	if err != nil || fi.Mode().Perm() != 0600 || fi.Name() != "custom-id.recovery" {
		t.Fatal("file location or mode", err)
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range [][]byte{[]byte("secret-token"), []byte("private-tunnel-key"), []byte("internal.example"), cert.Leaf.Raw} {
		if bytes.Contains(raw, secret) {
			t.Fatal("plaintext data in recovery file")
		}
	}
	n, err := s.load(now.Add(time.Minute))
	if err != nil || n == nil {
		t.Fatal("invalid snapshot", err)
	}
	if n.config.Rules[0].Out.serverPins(0) != spkiPin(cert.Leaf) || !n.identity.Leaf.Equal(cert.Leaf) ||
		n.config.PanelMove != nil || r.PanelMove == nil || n.config.PanelBackups != nil || r.PanelBackups == nil ||
		n.config.Global != nil || n.config.GlobalTTL != 0 || n.config.Interval != 0 || len(r.Global) != 1 ||
		n.until.Sub(now) != time.Hour {
		t.Fatal("incorrect identity, stale control state or changed expiry")
	}
	// 相同规则但控制面指标变化时不重复落盘；撤销或变更规则时立即替换旧快照。
	r.Global[0].GroupID = 2
	if err := s.save(now.Add(time.Second), r, cert, nil); err != nil {
		t.Fatal(err)
	}
	if next, _ := os.Stat(s.path); !os.SameFile(fi, next) {
		t.Error("rewrote unchanged rules")
	}
	r.Rules[0].ListenPort++
	if err := s.save(now.Add(2*time.Second), r, cert, nil); err != nil {
		t.Fatal(err)
	}
	n, err = s.load(now.Add(3 * time.Second))
	if err != nil || n.config.Rules[0].ListenPort != 20001 {
		t.Fatal("changed rule not saved", err)
	}
	r.Rules = nil
	if err := s.save(now.Add(4*time.Second), r, cert, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("empty authorization left stale snapshot")
	}
}

func TestRecoveryRejectsMismatchesAndExpiredData(t *testing.T) {
	s, r, cert := recoveryFixture(t)
	now := time.Now()
	if err := s.save(now, r, cert, nil); err != nil {
		t.Fatal(err)
	}
	uidFile := filepath.Join(filepath.Dir(s.path), "custom-id")
	for _, binding := range [][4]string{
		{"https://another.example", "secret-token", "node-A", "config"},
		{"https://panel.example", "rotated", "node-A", "config"},
		{"https://panel.example", "secret-token", "node-B", "config"},
		{"https://panel.example", "secret-token", "node-A", "changed"},
	} {
		other, err := newRecoveryStore(uidFile, binding[0], binding[1], binding[2], binding[3], time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if result, err := other.load(now); result != nil || !errors.Is(err, errRecoveryInvalid) {
			t.Fatalf("accepted wrong binding: %v", err)
		}
	}
	for _, tt := range []struct{ age, ttl time.Duration }{{-time.Second, time.Hour}, {time.Hour, 2 * time.Hour}, {time.Minute, time.Minute}} {
		s.ttl = tt.ttl
		if result, err := s.load(now.Add(tt.age)); result != nil || !errors.Is(err, errRecoveryExpired) {
			t.Fatal("invalid expiry accepted", tt, err)
		}
	}
	raw, _ := os.ReadFile(s.path)
	plain, err := s.aead.Open(nil, nil, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	var rec recoveryRecord
	if err := json.Unmarshal(plain, &rec); err != nil {
		t.Fatal(err)
	}
	other, err := freshNodeIdentity()
	if err != nil {
		t.Fatal(err)
	}
	rec.Certificate = other.Leaf.Raw
	plain, _ = json.Marshal(rec)
	raw[len(raw)-1] ^= 1
	for _, altered := range [][]byte{raw, raw[:8], s.aead.Seal(nil, nil, plain, nil)} {
		if err := os.WriteFile(s.path, altered, 0600); err != nil {
			t.Fatal(err)
		}
		if result, err := s.load(now); result != nil || !errors.Is(err, errRecoveryInvalid) {
			t.Fatal("corrupt or mismatched certificate accepted", err)
		}
	}
	if off, err := newRecoveryStore(uidFile, "https://panel.example", "secret-token", "node-A", "config", 0); off != nil || err != nil {
		t.Fatal("disable failed", err)
	}
	if _, err := os.Stat(s.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("disabled recovery left stale data")
	}
	if off, err := newRecoveryStore(uidFile, "http://panel.example", "t", "u", "", time.Hour); off != nil || err != nil {
		t.Fatal("untrusted HTTP panel enabled recovery", err)
	}
	for _, ttl := range []time.Duration{-1, maxRecoveryTTL + 1} {
		if _, err := newRecoveryStore(uidFile, "https://panel.example", "t", "u", "", ttl); err == nil {
			t.Error("invalid lifetime accepted")
		}
	}
}

func TestRecoveryRejectsUnsafeFiles(t *testing.T) {
	s, r, cert := recoveryFixture(t)
	now := time.Now()
	if err := s.save(now, r, cert, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(s.path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.load(now); !errors.Is(err, errRecoveryUnsafe) {
		t.Fatal("world-readable snapshot accepted", err)
	}
	if err := os.Chmod(s.path, 0600); err != nil {
		t.Fatal(err)
	}
	target := s.path + ".original"
	if err := os.Rename(s.path, target); err != nil {
		t.Fatal(err)
	}
	for _, link := range []func(string, string) error{os.Link, os.Symlink} {
		if err := link(target, s.path); err != nil {
			t.Fatal(err)
		}
		if _, err := s.load(now); err == nil {
			t.Fatal("linked file accepted")
		}
		if err := writeRecovery(s.path, []byte("not data")); !errors.Is(err, errRecoveryUnsafe) {
			t.Fatal("linked file writable", err)
		}
		if err := os.Remove(s.path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRecoveryLease(t *testing.T) {
	for _, tc := range []struct {
		name    string
		renewed bool
	}{{"stalled_control", false}, {"reauthorized", true}} {
		t.Run(tc.name, func(t *testing.T) {
			store, r, cert := recoveryFixture(t)
			// 即便快照还在有效期内，恢复期限也不能晚于身份有效期。
			now := cert.Leaf.NotAfter.Add(-time.Minute)
			if err := store.save(now, r, cert, nil); err != nil {
				t.Fatal(err)
			}
			cached, err := store.load(now)
			if err != nil || cached == nil || !cached.until.Equal(cert.Leaf.NotAfter) {
				t.Fatal("recovery outlived certificate", err)
			}
			synctest.Test(t, func(t *testing.T) {
				c := &control{in: newIngress(), service: &serviceState{out: new(egress)}}
				c.in.ls[1] = &ruleListener{id: 1}
				c.wmu.Lock() // 控制面阻塞时，过期不依赖主同步循环再次取得控制锁。
				defer c.wmu.Unlock()
				lease := c.expireRecoveryAt(time.Now().Add(cached.until.Sub(now)), store)
				time.Sleep(time.Minute - time.Nanosecond)
				synctest.Wait()
				if !c.in.statuses()[1].OK {
					t.Fatal("early expiration")
				}
				if tc.renewed {
					lease.cancel()
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				if c.in.statuses()[1].OK != tc.renewed {
					t.Fatal("wrong listeners after recovery deadline")
				}
				if _, err := os.Stat(store.path); tc.renewed && err != nil || !tc.renewed && !os.IsNotExist(err) {
					t.Fatal("wrong recovery file after deadline", err)
				}
				lease.cancel() // 可等待已触发的回调，也可重复取消。
			})
		})
	}
}

func TestRecoveryLocalPorts(t *testing.T) {
	t.Setenv("LOCAL_DEMO", "1")
	old := ports
	t.Cleanup(func() { ports = old })
	ports = nodePorts{multi: true, publicTLS: 17, publicUDP: 19}
	s, r, cert := recoveryFixture(t)
	r.Type, r.TunnelKey, r.TunnelProto, r.EnableUDP = "out", "test", "tls", true
	out := &egress{}
	defer out.stop()
	if err := out.apply(r); err != nil {
		t.Fatal(err)
	}
	orig := out.localPorts()
	if len(orig) != 4 || orig["tls"] == 17 || orig["udp"] == 19 {
		t.Fatalf("unexpected ports %v", orig)
	}
	now := time.Now()
	if err := s.save(now, r, cert, out); err != nil {
		t.Fatal(err)
	}
	out.stop()
	n, err := s.load(now)
	if err != nil || !reflect.DeepEqual(n.ports, orig) {
		t.Fatal("stored public ports instead of actual bindings", err)
	}
	restored := &egress{lostPort: n.ports}
	defer restored.stop()
	if err := restored.apply(n.config); err != nil {
		t.Fatal(err)
	}
	if next := restored.localPorts(); !reflect.DeepEqual(orig, next) {
		t.Fatalf("dynamic port changed %v -> %v", orig, next)
	}
}

func TestRecoverySyncErrors(t *testing.T) {
	for _, e := range []error{syncStatus(408), syncStatus(429), syncStatus(502), syncStatus(503),
		context.DeadlineExceeded, io.EOF, &url.Error{Err: errPanelProxyUnavailable}, &url.Error{Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}}} {
		if syncRejected(e) || !temporarySyncFailure(e) {
			t.Errorf("expected transient error: %v", e)
		}
	}
	for _, e := range []error{nil, syncStatus(404), syncStatus(407), context.Canceled, errRecoveryInvalid, &tls.CertificateVerificationError{Err: errors.New("bad certificate")}} {
		if syncRejected(e) || temporarySyncFailure(e) {
			t.Error("unexpected restoration or revocation")
		}
	}
	for _, code := range []int{400, 401, 403, 410} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "secret-token", code)
		}))
		_, err := doSync(srv.Client(), srv.URL, "secret-token", &syncReq{})
		srv.Close()
		if !syncRejected(err) || temporarySyncFailure(err) || bytes.Contains([]byte(err.Error()), []byte("secret-token")) {
			t.Errorf("failed to handle rejection %d", code)
		}
	}
}

func TestRecoveryWithdrawsPendingRepairs(t *testing.T) {
	c := localService(t)
	busy, rev := loopbackListener(t), loopbackListener(t)
	port := busy.Addr().(*net.TCPAddr).Port
	reversePort := rev.Addr().(*net.TCPAddr).Port
	cfg := syncResp{Type: "in", Rules: []ruleCfg{{
		ID: 19, ListenPort: port, Proto: "tcp", Targets: []string{"127.0.0.1:1"},
	}}}
	c.applyForwarding(&cfg, &syncReq{}, reversePort)
	waitFaults(t, c, 2)
	if len(c.service.repairs) == 0 {
		t.Fatal("no repair requested")
	}
	c.stopForwarding()
	busy.Close()
	rev.Close()
	// 模拟故障监听曾经排队、退避结束后才获得修复锁。
	c.repairOnce()
	if c.in.reversePort() != 0 || c.in.failureCount() != 0 || len(c.in.statuses()) != 0 {
		t.Fatal("pending repair recreated a withdrawn listener")
	}
	c.applyForwarding(&cfg, &syncReq{}, reversePort)
	if c.in.reversePort() != reversePort || !c.in.statuses()[19].OK {
		t.Fatal("new authorization did not restore both listeners")
	}
	c.stopForwarding()
	c.repairOnce()
	if c.in.reversePort() != 0 || c.in.failureCount() != 0 || len(c.in.statuses()) != 0 {
		t.Fatal("listener survived revocation")
	}
}
