package main

import (
	"crypto/tls"
	"net"
	"testing"
	"time"
)

func TestOnlyStandaloneTLSListens(t *testing.T) {
	c := localService(t)
	target, opens := echoTCP(t)
	addr := loopbackListener(t)
	port := addr.Addr().(*net.TCPAddr).Port
	addr.Close()
	makeRule := func(mode int) ruleCfg {
		return ruleCfg{ID: uint(mode), ListenPort: port, Proto: "both", Targets: []string{target},
			TLS: &tlsCfg{Mode: mode, SNIs: []string{"edge.test"}, ALPN: []string{"demo"}}}
	}
	c.in.apply([]ruleCfg{makeRule(2), makeRule(3), makeRule(0)})
	if len(c.in.statuses()) != 0 {
		t.Fatal("unsupported rule opened a listener")
	}
	c.in.apply([]ruleCfg{makeRule(2), makeRule(1), makeRule(3)})
	if s := c.in.statuses(); len(s) != 1 || !s[1].OK {
		t.Fatal(s)
	}
	for _, tc := range []struct {
		sni  string
		alpn []string
		ok   bool
	}{
		{"other.test", []string{"demo"}, false}, {"edge.test", nil, false}, {"edge.test", []string{"demo"}, true},
	} {
		client, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr.Addr().String(), &tls.Config{ServerName: tc.sni, NextProtos: tc.alpn, InsecureSkipVerify: true})
		if err != nil {
			t.Fatal(err)
		}
		client.SetDeadline(time.Now().Add(2 * time.Second))
		if tc.ok {
			roundTripTunnel(t, client, []byte("valid"))
		} else {
			client.Write([]byte("invalid"))
			if n, err := client.Read(make([]byte, 10)); n != 0 || err == nil {
				t.Fatal("invalid SNI or ALPN reached target")
			}
		}
		client.Close()
	}
	if opens.Load() != 1 {
		t.Fatal("target count", opens.Load())
	}
	c.in.apply([]ruleCfg{makeRule(2)})
	if len(c.in.statuses()) != 0 {
		t.Fatal("stale listener after config change")
	}
}
