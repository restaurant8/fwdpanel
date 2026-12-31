package main

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func standbyFixture(t *testing.T, targets ...string) *ruleCfg {
	t.Helper()
	c := &ruleCfg{LB: "failover", Proto: "tcp", MaxFail: 1, Targets: targets}
	watchEgress([]ruleCfg{*c})
	t.Cleanup(func() { watchEgress(nil) })
	return c
}

func TestStandbyStallAndReturn(t *testing.T) {
	cfg := standbyFixture(t, "primary", "secondary")
	a, b := net.Pipe()
	defer b.Close()
	slowClosed := make(chan struct{})
	var dials atomic.Int32
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		if addr == "primary" {
			<-ctx.Done()
			close(slowClosed)
			return nil, ctx.Err()
		}
		return a, nil
	}
	got, err := connectStandby(cfg, dial, 5*time.Millisecond)
	if err != nil || got != a {
		t.Fatal("standby did not win", err)
	}
	got.Close()
	select {
	case <-slowClosed:
	case <-time.After(time.Second):
		t.Fatal("first dial leaked")
	}
	if dials.Load() != 2 || egressDown("primary") {
		t.Fatal("canceled dial counted as failure")
	}
	if !slices.Equal(standbyTargets(cfg.Targets, time.Now()), []string{"secondary", "primary"}) {
		t.Fatal("slow target not moved behind healthy standby")
	}
	if !slices.Equal(standbyTargets(cfg.Targets, time.Now().Add(4*time.Second)), cfg.Targets) {
		t.Fatal("slow target never retried")
	}
	egressOK("primary")
	if !slices.Equal(standbyTargets(cfg.Targets, time.Now()), cfg.Targets) {
		t.Fatal("successful primary not restored")
	}
}

func TestStandbyBoundedAndNoLateWrite(t *testing.T) {
	cfg := standbyFixture(t, "slow", "refused", "winner", "unused")
	slow, peer := net.Pipe()
	defer peer.Close()
	winner, other := net.Pipe()
	defer other.Close()
	var active, peak, extra atomic.Int32
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		n := active.Add(1)
		defer active.Add(-1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		switch addr {
		case "slow":
			<-ctx.Done()
			// A late successful dial must also be closed after cancellation.
			return slow, nil
		case "winner":
			return winner, nil
		case "unused":
			extra.Add(1)
		}
		return nil, errors.New("refused")
	}
	got, err := connectStandby(cfg, dial, 10*time.Millisecond)
	if err != nil || got != winner {
		t.Fatal("did not skip failed alternative", err)
	}
	defer got.Close()
	peer.SetReadDeadline(time.Now().Add(time.Second))
	var v [1]byte
	if n, e := peer.Read(v[:]); n != 0 || e != io.EOF {
		t.Fatalf("discarded connection still live or received data %d %v", n, e)
	}
	if peak.Load() != 2 || active.Load() != 0 || extra.Load() != 0 || !egressDown("refused") || egressDown("slow") {
		t.Fatal("wrong race bounds or cancellation accounting")
	}
}

func TestStandbyPreferredAndFastFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		c := standbyFixture(t, "first", "second", "third")
		left, right := net.Pipe()
		defer right.Close()
		var count atomic.Int32
		got, err := connectStandby(c, func(_ context.Context, _, a string) (net.Conn, error) {
			count.Add(1)
			if fail && a == "first" {
				return nil, errors.New("refused")
			}
			return left, nil
		}, time.Hour)
		if err != nil || got != left {
			t.Fatal(err)
		}
		got.Close()
		if count.Load() != 1 && !fail || count.Load() != 2 && fail {
			t.Fatal("unnecessary extra connection")
		}
		egressFail("first", 1, time.Minute)
		egressFail("second", 1, time.Minute)
		egressFail("third", 1, time.Minute)
		_, err = connectStandby(c, func(context.Context, string, string) (net.Conn, error) { panic("dial to cooled target") }, time.Second)
		if err == nil {
			t.Fatal("all cooled targets were accepted")
		}
		watchEgress(nil)
	}
}

func TestBoundLimitsSurviveDelayedDial(t *testing.T) {
	old := &ruleCfg{ID: 95, UserID: 95, RuleSpeed: 123, UserSpeed: 0}
	old.limits = bindLimits(old)
	l := new(ruleListener)
	next := &ruleCfg{ID: old.ID, UserID: old.UserID, RuleSpeed: 0, UserSpeed: 456}
	next.limits = bindLimits(next)
	l.cfg.Store(next)
	t.Cleanup(func() { trimLimits(nil) })
	for _, cfg := range []*ruleCfg{old, next} {
		lims := l.lims(cfg)
		if lims[0] != next.limits[0] || lims[1] != next.limits[1] || lims[0] == lims[1] {
			t.Fatal("limits no longer shared")
		}
		if !lims[0].up.enabled.Load() || !lims[0].down.enabled.Load() || lims[1].up.enabled.Load() || lims[1].down.enabled.Load() {
			t.Fatal("delayed handshake reset live traffic limits")
		}
	}
	if n := testing.AllocsPerRun(100, func() { _ = l.lims(next); _ = l.targetOrder(&ruleCfg{Targets: []string{"example.test:80"}}, "") }); n != 0 {
		t.Errorf("unexpected allocations %.0f", n)
	}
}
