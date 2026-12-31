package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"testing"
	"time"
)

const sniffTestID = 971

// 只使用回环套接字，经真实入口转发到模拟的服务端。可把本文件原样复制到旧版本做 A/B。
func sniffTestRoute(t *testing.T, cfg ruleCfg) (string, net.Listener, *ruleListener) {
	t.Helper()
	target, ingress := loopbackListener(t), loopbackListener(t)
	cfg.ID, cfg.Targets = sniffTestID, []string{target.Addr().String()}
	l := &ruleListener{id: cfg.ID, conns: map[io.Closer]struct{}{}}
	l.cfg.Store(&cfg)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ingress.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { l.handle(c) })
		}
	})
	t.Cleanup(func() { ingress.Close(); l.close(); target.Close(); wg.Wait() })
	return ingress.Addr().String(), target, l
}

func TestSniffProfile(t *testing.T) {
	if os.Getenv("FWDPANEL_TEST_SNIFF") != "1" {
		t.Skip("set FWDPANEL_TEST_SNIFF=1 to measure TCP first bytes")
	}
	for _, tc := range []struct{ name, banner string }{
		{"ssh", "SSH-2.0-test\r\n"},
		{"smtp", "220 test ESMTP ready\r\n"},
		{"mysql", "\x0a\x00\x00\x00\x0a8.0-test\x00"},
		{"short", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, target, _ := sniffTestRoute(t, ruleCfg{Filter: &filterCfg{BlockedHost: []string{"denied.test"}, BlockedProtocol: []string{"socks"}, BlockedPath: []string{"/private"}}})
			var servers sync.WaitGroup
			servers.Go(func() {
				for {
					c, err := target.Accept()
					if err != nil {
						return
					}
					servers.Go(func() {
						defer c.Close()
						c.SetDeadline(time.Now().Add(4 * time.Second))
						if tc.banner != "" {
							if _, err := io.WriteString(c, tc.banner); err != nil {
								return
							}
						}
						io.Copy(c, c)
					})
				}
			})
			defer func() { target.Close(); servers.Wait() }()
			const count, workers = 100, 4
			var durations [count]time.Duration
			exchange := func(i int) error {
				start := time.Now()
				c, err := net.DialTimeout("tcp4", addr, 2*time.Second)
				if err != nil {
					return err
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(3 * time.Second))
				receive := func(want string) error {
					p := make([]byte, len(want))
					if _, err := io.ReadFull(c, p); err != nil {
						return err
					}
					if !bytes.Equal(p, []byte(want)) {
						return fmt.Errorf("got %q, want %q", p, want)
					}
					return nil
				}
				if tc.banner != "" {
					if err := receive(tc.banner); err != nil {
						return err
					}
					durations[i] = time.Since(start)
				}
				const msg = "ping"
				if _, err = io.WriteString(c, msg); err != nil {
					return err
				}
				if err = receive(msg); err != nil {
					return err
				}
				if tc.banner == "" {
					durations[i] = time.Since(start)
				}
				return nil
			}
			var jobs sync.WaitGroup
			for w := range workers {
				jobs.Go(func() {
					for i := w; i < count; i += workers {
						if err := exchange(i); err != nil {
							t.Errorf("sample %d: %v", i, err)
							return
						}
					}
				})
			}
			jobs.Wait()
			if !t.Failed() {
				slices.Sort(durations[:])
				t.Logf("sniff scenario=%s samples=%d workers=%d p50=%v p95=%v p99=%v", tc.name, count, workers, durations[49], durations[94], durations[98])
			}
		})
	}
}
