package main

import (
	"context"
	"testing"
)

func TestUDPProxyHeader(t *testing.T) {
	for _, pair := range []struct {
		src, dst string
		family   byte
		n        int
	}{
		{"127.0.0.1:1300", "127.0.0.1:1301", 0x12, 28}, {"[::1]:1234", "[::1]:3210", 0x22, 52}} {
		h := udpProxyHeader(pair.src, pair.dst)
		if len(h) != pair.n || h[13] != pair.family || ppHeader(3, pair.src, pair.dst)[13] != pair.family-1 {
			t.Fatal(h)
		}
	}
}

func TestTargetPolicies(t *testing.T) {
	l := new(ruleListener)
	cfg := &ruleCfg{LB: "ip_hash", Targets: []string{"one", "two", "three"}}
	first := l.targetOrder(cfg, "127.0.0.1")[0]
	for i := 0; i < 30; i++ {
		if first != l.targetOrder(cfg, "127.0.0.1")[0] {
			t.Fatal("not stable")
		}
	}
	cfg.LB = "least_load"
	release1 := l.reserveTarget(cfg, "one")
	release2 := l.reserveTarget(cfg, "two")
	for i := 0; i < 30; i++ {
		if l.targetOrder(cfg, "127.0.0.1")[0] != "three" {
			t.Fatal("expected idle target")
		}
	}
	release1()
	release2()
	if len(l.loads) != 0 {
		t.Fatal("leaked target counter")
	}
}

func TestDemoProbeAllowlist(t *testing.T) {
	t.Setenv("LOCAL_DEMO", "1")
	t.Setenv("LOOKING_GLASS_HOSTS", "example.test")
	if _, err := probeIP(context.Background(), "example.test"); err == nil {
		t.Fatal("non-local target")
	}
	if ip, err := probeIP(context.Background(), "localhost"); err != nil || !ip.IsLoopback() {
		t.Fatal(ip, err)
	}
}
