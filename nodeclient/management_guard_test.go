package main

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalManagementTrustBoundaries(t *testing.T) {
	prev := env
	t.Cleanup(func() { env = prev })
	t.Setenv("DISABLE_EXECUTE", "0")
	t.Setenv("LOCAL_DEMO", "0")
	t.Setenv("NO_PUBLIC_IP", "0")
	t.Setenv("NYA_PROXY", "http://127.0.0.1:1234")
	if err := loadEnv(); err != nil {
		t.Fatal(err)
	}
	c, read := servicePair(t, true)
	c.url = "http://127.0.0.1"
	c.enableTerm, c.enableUninstall = true, true
	if !skipPublicProbe() || upgradeAllowed(true, c.url) || c.canUninstall() || c.reportService().UninstallEnabled {
		t.Fatal("plaintext loopback via explicit proxy was trusted")
	}
	c.queueService(ctlMsg{T: "service_cmd", SID: strings.Repeat("a", 32), D: "restart", Boot: c.service.boot})
	if got := read(); got.T != "service_ack" || got.D != "disabled" || c.reportService().RestartEnabled {
		t.Fatal("untrusted control permitted restart")
	}
	c.openTerm(ctlMsg{SID: "not-opened"})
	if got := read(); got.T != "exit" {
		t.Fatal("untrusted control opened shell")
	}
	c.url = "https://panel.invalid"
	if !c.canUninstall() || !upgradeAllowed(true, c.url) {
		t.Fatal("verified transport disabled")
	}
	c.enableUninstall = false
	if c.canUninstall() || c.reportService().UninstallEnabled || c.scheduleUninstall(ctlMsg{Token: strings.Repeat("a", 64)}, c.ws, c.url) == nil {
		t.Fatal("missing independent uninstall permission")
	}
	c.enableUninstall = true
	if c.scheduleUninstall(ctlMsg{Token: strings.Repeat("b", 64)}, nil, c.url) == nil {
		t.Fatal("stale session accepted")
	}
	t.Setenv("DISABLE_EXECUTE", "1")
	if c.canUninstall() || upgradeAllowed(true, c.url) {
		t.Fatal("system opt-out ignored")
	}
}

// 只创建临时用户目录和本机 PTY。测试不向 shell 发送任何命令。
func TestTerminalSingleOwnerAndDisconnect(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("ENV", "")
	t.Setenv("BASH_ENV", "")
	t.Setenv("DISABLE_EXECUTE", "0")
	t.Setenv("LOCAL_DEMO", "0")
	prev := env
	env.proxy = nil
	env.disableExec = false
	t.Cleanup(func() { env = prev })
	c, _ := servicePair(t, false)
	defer c.closeAllTerms()
	c.url = "http://127.0.0.1"
	c.enableTerm = true
	c.openTerm(ctlMsg{})
	if len(c.terms) != 0 {
		t.Fatal("empty session accepted")
	}
	msg := ctlMsg{SID: strings.Repeat("a", 32), T: "open"}
	c.handle(msg)
	old := c.term(msg.SID)
	if old == nil {
		t.Fatal("PTY unavailable")
	}
	c.handle(msg)
	if c.term(msg.SID) != old {
		t.Fatal("duplicate session replaced live PTY")
	}
	c.closeTerm(msg.SID)
	if c.term(msg.SID) != nil || old.cmd.ProcessState == nil {
		t.Fatal("shell not reaped")
	}
	c.handle(msg)
	next := c.term(msg.SID)
	if next == nil || next == old {
		t.Fatal("could not reuse released SID")
	}
	c.endTerm(msg.SID, old, "stale reader")
	if c.term(msg.SID) != next {
		t.Fatal("stale reader killed new session")
	}
	c.closeAllTerms()
	if next.cmd.ProcessState == nil || c.term(msg.SID) != nil {
		t.Fatal("disconnect left an orphan")
	}
}

func TestRemoveOnlyManagedNodeFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range managedNodeFiles {
		if name != "node_id.panel" {
			write(name, "fixture")
		}
	}
	write("manage.sh", "#!/bin/bash\n# fwdpanel node manager\n")
	if err := os.Mkdir(filepath.Join(dir, "backups"), 0700); err != nil {
		t.Fatal(err)
	}
	custom := []string{"config.yml", "custom.sh", "backups/important", "nodeclient.bak"}
	for _, name := range custom {
		write(name, "keep")
	}
	if err := os.Symlink("backups/important", filepath.Join(dir, "node_id.panel")); err != nil {
		t.Fatal(err)
	}
	if err := removeManagedFiles(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range managedNodeFiles {
		if name == "node_id.panel" {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatal(name, err)
		}
	}
	for _, name := range append(custom, "node_id.panel") {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != "keep" {
			t.Fatal(name, err)
		}
	}
	// 避免本机与远程卸载清单日后发生分歧。
	if source, err := os.ReadFile("../scripts/node-install.sh"); err == nil && !strings.Contains(string(source), "for file in "+strings.Join(managedNodeFiles, " ")+"; do") {
		t.Fatal("installer and node removal manifests diverged")
	}
}

func TestInboundCertCacheMatchesPrivateKey(t *testing.T) {
	cert, err := selfSignedCert()
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	c := &tlsCfg{SNIs: []string{"Mixed.Example"}, Cert: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})), Key: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))}
	if !c.hasSNI("mixed.example") || certFor(c) == nil {
		t.Fatal("valid certificate rejected")
	}
	c.Key = ""
	if certFor(c) != nil {
		t.Fatal("stale key silently reused")
	}
}
