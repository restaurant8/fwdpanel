package main

import (
	"errors"
	"io"
	"os"
	"testing"
	"time"
)

func TestLongSniff(t *testing.T) {
	if os.Getenv("FWDPANEL_LONG_SNIFF") != "1" {
		t.Skip("set FWDPANEL_LONG_SNIFF=1 to run the 95 second test")
	}
	for _, name := range []string{"silent", "downlink"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, up, l := sniffWelcome(t, &filterCfg{BlockedHost: []string{"deny.test"}})
			deadline := time.Now().Add(103 * time.Second)
			c.SetDeadline(deadline)
			up.SetDeadline(deadline)
			start := time.Now()
			data := make([]byte, 1)
			if name == "silent" {
				n, err := c.Read(data)
				d := time.Since(start)
				if n > 0 || err == nil || errors.Is(err, os.ErrDeadlineExceeded) || d < 89*time.Second || d > 94*time.Second {
					t.Fatal(n, err, d)
				}
				time.Sleep(50 * time.Millisecond)
				if l.active.Load() != 0 {
					t.Fatal("connection not released")
				}
				t.Logf("idle client and server disconnected after %v", d)
				return
			}
			for i := 0; i <= 95; i++ {
				time.Sleep(time.Until(start.Add(time.Duration(i) * time.Second)))
				if _, err := up.Write([]byte{byte(i)}); err != nil {
					t.Fatal(i, err)
				}
				if _, err := io.ReadFull(c, data); err != nil || data[0] != byte(i) {
					t.Fatal(i, data[0], err)
				}
			}
			if _, err := io.WriteString(c, "ping"); err != nil {
				t.Fatal(err)
			}
			reply := make([]byte, 4)
			if _, err := io.ReadFull(up, reply); err != nil || string(reply) != "ping" {
				t.Fatal("late reply failed", reply, err)
			}
			t.Logf("96/96 delivered downstream, got client reply after %v", time.Since(start))
		})
	}
}
