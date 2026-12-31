package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"flag"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestPanelProxy(t *testing.T) {
	prev := env
	t.Cleanup(func() { env = prev })
	t.Setenv("NYA_PROXY", "unsupported://user:password@127.0.0.1:8080")
	if err := loadEnv(); err == nil || strings.Contains(err.Error(), "password") {
		t.Fatal("unsupported proxy must stop startup without disclosing credentials")
	}
	for _, scheme := range []string{"http", "https", "socks5"} {
		t.Setenv("NYA_PROXY", scheme+"://127.0.0.1:8888")
		if err := loadEnv(); err != nil {
			t.Fatal(err)
		}
		u, err := env.proxy(httptest.NewRequest("GET", "https://test.example", nil))
		if err != nil || u == nil || u.Scheme != scheme || u.Host != "127.0.0.1:8888" {
			t.Fatal("unexpected proxy selection", err)
		}
	}
}

func TestPanelOptions(t *testing.T) {
	old := env.ech
	t.Cleanup(func() { env.ech = old })
	t.Setenv("INSECURE", "")
	if configurePanel("http://panel.example", false, "", false) == nil {
		t.Fatal("unexpected HTTP")
	}
	if configurePanel("http://127.0.0.1", true, "", false) == nil {
		t.Fatal("ECH must use HTTPS")
	}
	if configurePanel("https://panel.example", true, "svc.example", false) != nil || env.ech != "svc.example." {
		t.Fatal("query override")
	}
	fs := flag.NewFlagSet("cfg", flag.ContinueOnError)
	var p nodePorts
	p.register(fs)
	ech := fs.Bool("ech", false, "")
	query := fs.String("ech-query-name", "", "")
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte("use-ech: true\nech-query-name: svc.example\ndirect-port: 2300\nconnect-direct-port: 8300\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadNodeConfig(fs, path); err != nil || !*ech || *query != "svc.example" || p.direct != 2300 || p.publicDirect != 8300 {
		t.Fatal("yaml flags", err)
	}
	p.ws = 2300
	if p.checkBindings(0) == nil {
		t.Fatal("overlapping TCP listeners")
	}
	p.ws = 0
	p.udp = 2300
	if p.checkBindings(0) != nil {
		t.Fatal("UDP and TCP may share a number")
	}
}

// 仅本地测试。每次生成一对临时 ECH 测试密钥，客户端和服务端均由 crypto/tls 执行握手。
func TestPanelECH(t *testing.T) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	vector := func(b []byte) []byte { return append(binary.BigEndian.AppendUint16(nil, uint16(len(b))), b...) }
	body := append([]byte{7, 0, 32}, vector(key.PublicKey().Bytes())...)
	body = append(body, vector([]byte{0, 1, 0, 1})...)
	cover := "public.example"
	body = append(body, 0, byte(len(cover)))
	body = append(body, cover...)
	body = append(body, 0, 0)
	raw := append([]byte{0xfe, 0x0d}, vector(body)...)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.TLS.ECHAccepted {
			w.WriteHeader(400)
		}
	}))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13, EncryptedClientHelloKeys: []tls.EncryptedClientHelloKey{{Config: raw, PrivateKey: key.Bytes()}}}
	server.StartTLS()
	defer server.Close()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ns := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg).SetReply(r)
		h := dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeHTTPS, Class: dns.ClassINET, Ttl: 30}
		switch h.Name {
		case "query.example.":
			m.Answer = []dns.RR{&dns.HTTPS{SVCB: dns.SVCB{Hdr: h, Target: "service.example."}}}
		case "service.example.":
			m.Answer = []dns.RR{&dns.HTTPS{SVCB: dns.SVCB{Hdr: h, Priority: 1, Target: ".", Value: []dns.SVCBKeyValue{&dns.SVCBECHConfig{ECH: vector(raw)}}}}}
		}
		w.WriteMsg(m)
	})}
	go ns.ActivateAndServe()
	defer ns.Shutdown()
	servers := []string{pc.LocalAddr().String()}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if _, _, err = resolveECH(ctx, servers, "empty.example"); err == nil {
		t.Fatal("empty HTTPS answer accepted")
	}
	cfg, ttl, err := resolveECH(ctx, servers, "query.example")
	if err != nil || ttl != 30*time.Second {
		t.Fatal(ttl, err)
	}
	cfg.RootCAs = x509.NewCertPool()
	cfg.RootCAs.AddCert(server.Certificate())
	cfg.ServerName = "example.com"
	tr := &http.Transport{TLSClientConfig: cfg}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 4 * time.Second}
	res, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || !res.TLS.ECHAccepted {
		t.Fatal("ECH was not accepted")
	}
}

func TestNodePortReporting(t *testing.T) {
	t.Setenv("LOCAL_DEMO", "1")
	old := ports
	t.Cleanup(func() { ports = old })
	ports = nodePorts{multi: true, publicDirect: 27011, publicTLS: 27012, publicWS: 27013, publicUDP: 27014}
	e := new(egress)
	defer e.stop()
	r := syncResp{TunnelKey: "fixture", TunnelProto: "tls", EnableUDP: true}
	if err := e.apply(&r); err != nil {
		t.Fatal(err)
	}
	var req syncReq
	e.reportPorts(&req)
	if req.DirectPort != 27011 || req.TLSPort != 27012 || req.WSPort != 27013 || req.UDPPort != 27014 || e.udpPort == 0 {
		t.Fatal("unreported endpoints")
	}
	if len(e.listeners) != 3 {
		t.Fatal("expected three TCP ports")
	}
	a := e.listeners["direct"].Addr().String()
	c, err := net.DialTimeout("tcp", a, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("inactive transport accepted")
	}
	c.Close()
	r.TunnelProto = "direct"
	if err := e.apply(&r); err != nil || e.listeners["direct"].Addr().String() != a {
		t.Fatal("port changed", err)
	}
	// 模拟管理员指定端口，而该端口刚好已被另一动态监听占用。
	r.FixedTunnelPort = true
	r.TunnelPort = e.listeners["ws"].Addr().(*net.TCPAddr).Port
	if err := e.apply(&r); err != nil {
		t.Fatal(err)
	}
	if e.listeners["direct"].Addr().(*net.TCPAddr).Port != r.TunnelPort || e.listeners["ws"].Addr().(*net.TCPAddr).Port == r.TunnelPort {
		t.Fatal("group port should belong to the selected protocol")
	}
	r.TunnelProto = "tls"
	if err := e.apply(&r); err != nil || e.listeners["tls"].Addr().(*net.TCPAddr).Port != r.TunnelPort {
		t.Fatal("fixed port should follow protocol", err)
	}
	e.stop()
	e.reportPorts(&req)
	if req.DirectPort+req.WSPort+req.TLSPort+req.UDPPort != 0 {
		t.Fatal("stopped listeners must not be advertised")
	}
}

func TestPanelRedirect(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/done", http.StatusTemporaryRedirect)
		case "/http":
			http.Redirect(w, r, "http://"+r.Host+"/done", http.StatusTemporaryRedirect)
		case "/other":
			http.Redirect(w, r, "https://other.example/done", http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer s.Close()
	c := newPanelClient(time.Second)
	c.Transport = s.Client().Transport
	defer c.CloseIdleConnections()
	for _, p := range []string{"/same", "/http", "/other"} {
		res, err := c.Get(s.URL + p)
		if res != nil {
			res.Body.Close()
		}
		if p == "/same" {
			if err != nil || res.StatusCode != http.StatusNoContent {
				t.Fatal("same panel redirect", err)
			}
		} else if err == nil || res == nil || res.StatusCode != http.StatusTemporaryRedirect {
			t.Fatal("unexpected redirect", p, err)
		}
	}
}
