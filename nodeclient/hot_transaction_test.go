package main

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestHotRuleScopeAndLegacyCompatibility(t *testing.T) {
	original := syncResp{Type: "in", GroupID: 1, TunnelKey: "local", Rules: []ruleCfg{
		{ID: 1, Proto: "both", TLS: &tlsCfg{Mode: 1}, Out: &outCfg{GroupID: 2, Key: "out", Fallback: &outCfg{GroupID: 3, Key: "backup"}}},
		{ID: 2, Proto: "tcp", TLSFromGroup: 4, Next: &outCfg{GroupID: 5}},
	}, TLSPeers: map[uint]map[uint]string{
		2: {42: strings.Repeat("2", 64)}, 3: {43: strings.Repeat("3", 64)}, 4: {44: strings.Repeat("4", 64)}, 5: {45: strings.Repeat("5", 64)},
	}}
	keys := ruleFingerprints(&original)
	if original.Rules[0].Proto != "both" {
		t.Fatal("snapshot mutated")
	}
	legacy := &oldGeneration{legacy: true, legacyAuth: keys, auth: forwardingHash(&original)}
	copyConfig := func() *syncResp {
		data, _ := json.Marshal(original)
		var c syncResp
		if err := json.Unmarshal(data, &c); err != nil {
			t.Fatal(err)
		}
		return &c
	}
	t.Run("normalized tls", func(t *testing.T) {
		c := copyConfig()
		c.Rules[0].Proto = "tcp"
		c.Rules[1].Targets = []string{"localhost:1"}
		if ruleFingerprints(c)[1] != keys[1] || legacy.drainRules(c)[1] != authorizationDigest(c.Rules[0]) {
			t.Fatal("unrelated change terminated a TLS connection")
		}
	})
	for g := uint(2); g <= 5; g++ {
		c := copyConfig()
		delete(c.TLSPeers, g)
		changed, ok := uint(1), uint(2)
		if g >= 4 {
			changed, ok = ok, changed
		}
		fresh := ruleFingerprints(c)
		if fresh[changed] == keys[changed] || fresh[ok] != keys[ok] || len(legacy.drainRules(c)) != 1 {
			t.Errorf("peer group %d did not selectively revoke", g)
		}
	}
	c := copyConfig()
	c.TunnelKey = "new"
	if len(legacy.drainRules(c)) != 0 || ruleFingerprints(c)[2] == keys[2] {
		t.Fatal("key rotation ineffective")
	}
	c = copyConfig()
	c.Rules[0].Out.NonceHello = true
	c.Rules[0].Out.Fallback.NonceHello = true
	if legacy.changedConfig(c, forwardingHash(c)) != nil || !c.Rules[0].Out.NonceHello {
		t.Fatal("legacy ignored optional handshake flag")
	}
	c.Rules[0].PublicOnly = true
	if offer := legacy.changedConfig(c, forwardingHash(c)); offer == nil || len(offer.Rules) != 1 || offer.Rules[0].ID != 2 {
		t.Fatal("unsupported authorization restriction forwarded to old process")
	}
}

func TestHotCommitResetsExpiredDeadline(t *testing.T) {
	old, ch := privateChannel(t)
	ch.SetDeadline(time.Now().Add(-time.Second))
	go func() {
		var action string
		if readLocal(old, &action) == nil && action == "commit" {
			writeLocal(old, drainSnapshot{Done: true})
		}
	}()
	snap, err := commitHandoff(&oldGeneration{ch: ch})
	if err != nil || !snap.Done {
		t.Fatal("stale prepare deadline leaked into commit", err)
	}
	if (&upgradeWorker{}).awaitPhase("commit", 5*time.Millisecond) {
		t.Fatal("timeout interpreted as commit")
	}
}

// 在真实私有套接字上模拟旧进程和看护，故意丢弃确认时不能开放候选监听。
func handoffFixture(t *testing.T, mode string) *control {
	t.Helper()
	c, _ := servicePair(t, true)
	c.url = moveSource
	s := c.service
	sink, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sink.Close(); out.Close() })
	old, ch := privateChannel(t)
	g := &oldGeneration{ch: ch, gate: make(chan struct{}), changes: make(chan drainRequest, 4)}
	s.previous.Store(g)
	c.in.previous, s.out.previous = g, g
	s.worker = &upgradeWorker{events: out, phases: make(chan string, 2)}
	s.worker.syncOK.Store(true)
	s.worker.phases <- "commit"
	if mode == "activation lost" {
		s.worker.phases <- "abort"
	} else {
		s.worker.phases <- "activate"
	}
	s.setUpgrade(strings.Repeat("a", 32), "verifying", "")
	c.maintenance.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer old.Close()
		var action string
		if readLocal(old, &action) != nil || action != "prepare" || mode == "old process exited" {
			return
		}
		if writeLocal(old, "prepared") != nil || readLocal(old, &action) != nil || action != "commit" || mode == "snapshot lost" {
			return
		}
		if mode == "invalid snapshot" {
			writeLocal(old, drainSnapshot{Done: true, Active: 1})
			return
		}
		for {
			if writeLocal(old, drainSnapshot{Active: 1}) != nil {
				return
			}
			var request drainRequest
			if readLocal(old, &request) != nil || request.Action == "reject" {
				return
			}
		}
	}()
	ok := c.takeHandoff("prepare2")
	if ok != (mode == "success") {
		t.Fatalf("handoff %s: success=%v", mode, ok)
	}
	if !ok {
		ch.Close()
		<-done
		select {
		case <-g.gate:
			t.Fatal("candidate admitted traffic before confirmation")
		default:
		}
		if g.committed || c.in.previous != g || s.out.previous != g {
			t.Fatal("ownership changed before acknowledgement")
		}
		c.maintenance.Unlock()
		return c
	}
	select {
	case <-g.gate:
	default:
		t.Fatal("gate still closed")
	}
	if !c.maintenance.TryLock() {
		t.Fatal("background drain is blocking a panel change")
	}
	c.maintenance.Unlock()
	if s.draining() != 1 || !g.committed || s.verifying() {
		t.Fatal("drain state not established")
	}
	t.Cleanup(func() {
		s.updateDrain(nil)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("retired worker did not exit")
		}
		until := time.Now().Add(time.Second)
		for s.previous.Load() != nil && time.Now().Before(until) {
			time.Sleep(time.Millisecond)
		}
		if s.previous.Load() != nil {
			t.Error("drain state leaked")
		}
	})
	return c
}

func TestHotCandidateActivation(t *testing.T) {
	for _, mode := range []string{"old process exited", "snapshot lost", "invalid snapshot", "activation lost", "success"} {
		t.Run(mode, func(t *testing.T) { handoffFixture(t, mode) })
	}
}

func TestHotManagerRequiresRetirement(t *testing.T) {
	for _, msg := range []string{"lost", "listener", "closed", "activated", "retired", "success"} {
		t.Run(msg, func(t *testing.T) {
			in, out, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			p := &managedProcess{commands: out, messages: make(chan string, 3), done: make(chan struct{})}
			p.messages <- "ready"
			if msg == "success" {
				p.messages <- "retired"
				p.messages <- "activated"
			} else if msg != "closed" {
				p.messages <- msg
			}
			close(p.messages)
			ok := p.activate()
			out.Close()
			b, err := io.ReadAll(in)
			expectCommand := msg == "retired" || msg == "success"
			if err != nil || ok != (msg == "success") || expectCommand != (string(b) == "activate\n") {
				t.Fatal(ok, err)
			}
		})
	}
}
