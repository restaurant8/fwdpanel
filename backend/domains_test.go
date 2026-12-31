package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"flag"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/acme"
)

func TestPanelDomains(t *testing.T) {
	for raw, want := range map[string]panelDomains{
		"":                                  nil,
		"PANEL.Example.Com":                 {"panel.example.com"},
		"admin.test, nodes.test , Old.TEST": {"admin.test", "nodes.test", "old.test"},
		"例子.测试":                             {"xn--fsqu00a.xn--0zwm56d"},
		"a.t,b.t,c.t,d.t,e.t,f.t,g.t,h.t":   {"a.t", "b.t", "c.t", "d.t", "e.t", "f.t", "g.t", "h.t"},
	} {
		if d, err := parsePanelDomains(raw); err != nil || !slices.Equal(d, want) {
			t.Errorf("domains %q = %v, %v, want %v", raw, d, err, want)
		}
	}
	for _, raw := range []string{
		" ", "localhost", "foo.localhost", "single", "https://panel.test", "user@panel.test",
		"panel.test:443", "panel.test/a", "panel.test\n", "panel.test.", "*.example.com",
		"bad_name.test", "bad-.test", "-bad.test", ".test", "a..test", "a.test,", ",a.test",
		"127.0.0.1", "127.1", "0x7f.0x01", "127.0.0.01", "[::1]", "a.test,a.TEST",
		"例子.测试,xn--fsqu00a.xn--0zwm56d", strings.Repeat("a", 64) + ".test",
		strings.Repeat(strings.Repeat("b", 63)+".", 4) + "t", "a.t,b.t,c.t,d.t,e.t,f.t,g.t,h.t,i.t",
	} {
		if d, err := parsePanelDomains(raw); err == nil {
			t.Errorf("unexpectedly accepted %q as %v", raw, d)
		}
	}
}

func TestPanelDomainConfig(t *testing.T) {
	for _, tc := range []struct {
		yaml, override, want string
	}{
		{"panel.test", "", "panel.test"},
		{"admin.test,nodes.test", "", "admin.test,nodes.test"},
		{"[admin.test, nodes.test, old.test]", "", "admin.test,nodes.test,old.test"},
		{"\n  - admin.test\n  - nodes.test", "", "admin.test,nodes.test"},
		{"[old.test, nodes.test]", "new.test,nodes.test", "new.test,nodes.test"},
		{"[]", "", ""}, {"[panel.test, 8080]", "", ""}, {"[null]", "", ""},
		{"['a.test,b.test']", "", ""}, {"123", "", ""},
	} {
		fs := flag.NewFlagSet("panel", flag.ContinueOnError)
		domain := fs.String("domain", "", "")
		if tc.override != "" {
			if err := fs.Parse([]string{"-domain", tc.override}); err != nil {
				t.Fatal(err)
			}
		}
		path := filepath.Join(t.TempDir(), "config.yml")
		if err := os.WriteFile(path, []byte("domain: "+tc.yaml+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := loadPanelConfig(fs, path); (err != nil) != (tc.want == "") || *domain != tc.want {
			t.Errorf("domain %q override %q = %q, %v, want %q", tc.yaml, tc.override, *domain, err, tc.want)
		}
	}
}

func TestPanelDomainNodeURL(t *testing.T) {
	for _, domains := range []panelDomains{nil, {"legacy.test"}} {
		if val, err := domains.nodeURL(":8080", false); err != nil || val != "" {
			t.Fatal("unconfigured and single domains must keep the browser origin", val, err)
		}
	}
	before := panelDomains{"admin.test", "nodes.test", "old.test"}
	after := panelDomains{"new.test", "nodes.test", "admin.test", "old.test"}
	for _, domains := range []panelDomains{before, after} {
		for _, tc := range []struct {
			listen string
			manual bool
			want   string
		}{
			{":8080", false, "https://nodes.test"},
			{"127.0.0.1:443", true, "https://nodes.test"},
			{"[::]:8443", true, "https://nodes.test:8443"},
			{"", true, ""}, {":0", true, ""}, {":65536", true, ""}, {":http", true, ""},
		} {
			if val, err := domains.nodeURL(tc.listen, tc.manual); val != tc.want || (err != nil) != (tc.want == "") {
				t.Errorf("nodeURL(%v, %q, %t) = %q, %v", domains, tc.listen, tc.manual, val, err)
			}
		}
	}
}

func TestPanelDomainAutoHTTPS(t *testing.T) {
	d := panelDomains{"admin.test", "nodes.test", "old.test"}
	m := d.manager(nil)
	cfg := d.restrictTLS(m.TLSConfig())
	if cfg.GetCertificate == nil || !slices.Contains(cfg.NextProtos, acme.ALPNProto) || !slices.Contains(cfg.NextProtos, "h2") {
		t.Fatal("ACME certificate and ALPN support must survive SNI restriction")
	}
	for host, allowed := range map[string]bool{
		"admin.test": true, "nodes.test": true, "old.test": true, "retired.test": false, "x.admin.test": false, "": false,
	} {
		if err := m.HostPolicy(t.Context(), host); (err == nil) != allowed {
			t.Errorf("ACME HostPolicy(%q) returned %v", host, err)
		}
		if _, err := cfg.GetConfigForClient(&tls.ClientHelloInfo{ServerName: host}); (err == nil) != allowed {
			t.Errorf("TLS SNI %q returned %v", host, err)
		}
	}
	redirect := d.guard(m.HTTPHandler(nil))
	for _, tc := range []struct {
		host     string
		status   int
		location string
	}{
		{"NODES.test:80", http.StatusFound, "https://nodes.test/login?ok=1"},
		{"old.test:1234", http.StatusFound, "https://old.test/login?ok=1"},
		{"other.test", http.StatusMisdirectedRequest, ""},
		{"nodes.test.attacker.test", http.StatusMisdirectedRequest, ""},
		{"nodes.test:", http.StatusBadRequest, ""}, {"nodes.test:65536", http.StatusBadRequest, ""},
		{"nodes.test:443:80", http.StatusBadRequest, ""},
	} {
		r := httptest.NewRequest(http.MethodGet, "/login?ok=1", nil)
		r.Host = tc.host
		r.Header.Set("X-Forwarded-Host", "attacker.test")
		w := httptest.NewRecorder()
		redirect.ServeHTTP(w, r)
		if got := w.Header().Get("Location"); w.Code != tc.status || got != tc.location {
			t.Errorf("host %q HTTP %d Location %q", tc.host, w.Code, got)
		}
	}
	// Domain removed while the browser retains a TLS connection or a cached cert.
	r := httptest.NewRequest(http.MethodGet, "https://old.test/api/v1/site", nil)
	w := httptest.NewRecorder()
	d[:2].guard(http.NotFoundHandler()).ServeHTTP(w, r)
	if w.Code != http.StatusMisdirectedRequest {
		t.Fatalf("retired host accepted on HTTPS, HTTP %d", w.Code)
	}
}

func testPanelCert(t *testing.T, start time.Time, usage x509.ExtKeyUsage) (string, string, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    start, NotAfter: start.Add(24 * time.Hour),
		DNSNames:    []string{"admin.test", "nodes.test", "old.test"},
		ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(certPath, cert, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: pk}), 0600); err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		t.Fatal("cannot trust test certificate")
	}
	return certPath, keyPath, roots
}

func TestPanelDomainManualHTTPS(t *testing.T) {
	d := panelDomains{"admin.test", "nodes.test"}
	now := time.Now()
	cert, key, roots := testPanelCert(t, now.Add(-time.Hour), x509.ExtKeyUsageServerAuth)
	cfg, err := d.manualTLS(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := append(d, "new.test").manualTLS(cert, key); err == nil {
		t.Fatal("new name without corresponding SAN accepted")
	}
	for _, tc := range []struct {
		start time.Time
		usage x509.ExtKeyUsage
	}{
		{now.Add(-48 * time.Hour), x509.ExtKeyUsageServerAuth},
		{now.Add(time.Hour), x509.ExtKeyUsageServerAuth},
		{now.Add(-time.Hour), x509.ExtKeyUsageClientAuth},
	} {
		badCert, badKey, _ := testPanelCert(t, tc.start, tc.usage)
		if _, err := d.manualTLS(badCert, badKey); err == nil {
			t.Fatal("invalid server certificate accepted")
		}
		if _, err := d.manualTLS(cert, badKey); err == nil {
			t.Fatal("mismatched key accepted")
		}
	}
	// The test certificate includes the retired domain, so only the server's
	// SNI check can reject it. Use in-memory connections without public DNS.
	for host, allowed := range map[string]bool{"admin.test": true, "nodes.test": true, "old.test": false} {
		a, b := net.Pipe()
		a.SetDeadline(time.Now().Add(3 * time.Second))
		b.SetDeadline(time.Now().Add(3 * time.Second))
		done := make(chan error, 1)
		go func() { done <- tls.Server(a, cfg).Handshake() }()
		clientErr := tls.Client(b, &tls.Config{ServerName: host, RootCAs: roots}).Handshake()
		b.Close()
		serverErr := <-done
		a.Close()
		if (serverErr == nil) != allowed || (clientErr == nil) != allowed {
			t.Errorf("TLS %q client=%v, server=%v", host, clientErr, serverErr)
		}
	}
}
