package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestBackupOrigins(t *testing.T) {
	const primary = "https://nodes.test"
	for _, urls := range [][]string{
		{"https://nodes.test:443/"}, {"https://other.test", "https://OTHER.test/"}, {"http://spare.test"},
		{"https://a.test?b"}, {"https://b.test/sync"}, {"https://u:p@a.test"}, {"https://a.test:0"},
		{"https://1.test", "https://2.test", "https://3.test", "https://4.test", "https://5.test", "https://6.test"},
	} {
		if _, ok := cleanBackups(urls, primary); ok {
			t.Fatalf("accepted invalid backup list: %v", urls)
		}
	}
	got, ok := cleanBackups([]string{"https://Z.test:8443/", "https://A.test:443", "https://[::1]:8443"}, primary)
	if !ok || !slices.Equal(got, []string{"https://z.test:8443", "https://a.test", "https://[::1]:8443"}) {
		t.Fatal(got)
	}
	p := &nodeAddressPolicy{Backups: got}
	info := sanitizeBackupReport(&backupReport{Primary: primary, Ready: []string{got[1], "https://bogus.test", got[0]}, Failed: []string{got[1]}}, p)
	if info == nil || !slices.Equal(info.Ready, got[:1]) || !slices.Equal(info.Failed, got[1:2]) {
		t.Fatal(info)
	}
}

func TestBackupSignerRestartAndProofScope(t *testing.T) {
	conn := maintenanceDB(t, filepath.Join(t.TempDir(), "sign.db"))
	oldSigner, old := backupSigner, addressPolicy.Load()
	t.Cleanup(func() { backupSigner = oldSigner; addressPolicy.Store(old) })
	first, err := loadBackupSigner(conn)
	if err != nil {
		t.Fatal(err)
	}
	backupSigner, err = loadBackupSigner(conn)
	if err != nil || !first.Equal(backupSigner) || kvKeys["node_backup_signer"] {
		t.Fatal("panel proof key not stable or exposed")
	}
	pub := first.Public().(ed25519.PublicKey)
	const origin = "https://spare.test:4433"
	addressPolicy.Store(&nodeAddressPolicy{Backups: []string{origin}, Revision: 1})
	nonce := strings.Repeat("ef", 32)
	verify := func(u, n string, home bool, want int) []byte {
		b, _ := json.Marshal(gin.H{"challenge": n, "home": home})
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", u+"/api/v1/node/check-backup", strings.NewReader(string(b)))
		handleBackupCheck(c)
		c.Writer.WriteHeaderNow()
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("bad status %d", w.Code)
		}
		if want != 200 {
			return nil
		}
		var answer struct{ Signature string }
		if json.Unmarshal(w.Body.Bytes(), &answer) != nil {
			t.Fatal("bad proof")
		}
		sig, err := hex.DecodeString(answer.Signature)
		if err != nil || !ed25519.Verify(pub, backupMessage(u, n, home), sig) {
			t.Fatal("invalid signature")
		}
		return sig
	}
	verify("https://spare.test", nonce, false, 403)
	verify(origin, "bad", false, 403)
	sig := verify(origin, nonce, false, 200)
	for _, changed := range [][]byte{backupMessage(origin, nonce, true), backupMessage(origin+"x", nonce, false), backupMessage(origin, strings.Repeat("0", 64), false)} {
		if ed25519.Verify(pub, changed, sig) {
			t.Fatal("wrong role, host or nonce accepted")
		}
	}
	addressPolicy.Store(&nodeAddressPolicy{Revision: 2})
	verify(origin, nonce, false, 403)
	verify(origin, nonce, true, 200)
	if err := conn.Save(&KV{Key: "node_backup_signer", Value: "null"}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := loadBackupSigner(conn); err == nil {
		t.Fatal("corrupted key silently rotated")
	}
}

func TestBackupUpdateAndRevoke(t *testing.T) {
	original, old, initial := db, addressPolicy.Load(), defaultNodeBaseURL
	t.Cleanup(func() { db = original; addressPolicy.Store(old); defaultNodeBaseURL = initial })
	db = maintenanceDB(t, filepath.Join(t.TempDir(), "addresses.db"))
	defaultNodeBaseURL = "https://n.test"
	loadNodeAddress()
	put := func(body string, want int) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("PUT", "/admin/node_address", strings.NewReader(body))
		handleAdminNodeAddress(c)
		c.Writer.WriteHeaderNow()
		if w.Code != want {
			t.Fatalf("got %d, want %d", w.Code, want)
		}
	}
	put(`{"backups":["https://n.test"]}`, 400)
	put(`{"backups":["https://Y.test:443/","https://x.test"]}`, 200)
	put(`{"revision":0,"backups":[]}`, 409)
	put(`{"revision":1}`, 200)
	loadNodeAddress()
	if !slices.Equal(currentAddress().Backups, []string{"https://y.test", "https://x.test"}) {
		t.Fatal("legacy PUT or restart lost backup policy")
	}
	put(`{"revision":2,"backups":[]}`, 200)
	loadNodeAddress()
	if len(currentAddress().Backups) != 0 {
		t.Fatal("backup revocation did not persist")
	}
}
