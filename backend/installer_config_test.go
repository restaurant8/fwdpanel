package main

import (
	"bytes"
	"flag"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallerDoesNotLogDatabaseSecrets(t *testing.T) {
	const secret = "never-print-db-password"
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	for _, dsn := range []string{
		"postgres://admin:" + secret + "@[broken/db",
		"mysql://admin:" + secret + "@tcp(broken",
	} {
		_, err := openDB(dsn)
		if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(logs.String(), secret) {
			t.Fatal("database initialization must fail without logging credentials")
		}
	}
	cfg := filepath.Join(t.TempDir(), "database.yml")
	if err := os.WriteFile(cfg, []byte("database-path: 'postgres://user:"+secret+"@db/test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadPanelConfig(flag.NewFlagSet("test", flag.ContinueOnError), cfg); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("YAML syntax errors must not expose the connection string")
	}
}
