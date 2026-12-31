package main

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestPanelWebEntry(t *testing.T) {
	oldDB, prior, policy := db, panelWeb, addressPolicy.Load()
	t.Cleanup(func() { db, panelWeb = oldDB, prior; addressPolicy.Store(policy) })
	addressPolicy.Store(&nodeAddressPolicy{})
	u := sampleDB(t)
	session := Session{Token: randHex(24), UserID: u.ID, ExpireAt: time.Now().Add(time.Hour)}
	if err := db.Create(&session).Error; err != nil {
		t.Fatal(err)
	}
	base := panelDomains{"admin.example.com", "nodes.example.com"}
	panelWeb = newPanelWeb(base, false, false)
	r := gin.New()
	registerRoutes(r.Group("/api/v1"))
	call := func(host, body string, want int) {
		t.Helper()
		method, path := "PUT", "/api/v1/admin/panel/domains"
		if body == "" {
			method, path = "GET", "/api/v1/admin/panel"
		}
		q := httptest.NewRequest(method, "https://"+host+path, strings.NewReader(body))
		q.Header.Set("Authorization", "Bearer "+session.Token)
		q.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, q)
		if rec.Code != want || strings.Contains(rec.Body.String(), session.Token) {
			t.Fatalf("%s status %d, want %d", method, rec.Code, want)
		}
	}
	const add = `{"action":"add","name":"Other.Example.com","revision":0}`
	const del = `{"action":"remove","name":"other.example.com","revision":1}`
	const other = "other.example.com"
	call(base[0], "", 403)
	call(base[0], add, 403)
	if err := db.Model(u).Update("admin", true).Error; err != nil {
		t.Fatal(err)
	}
	call(base[0], "", 200)
	for _, bad := range []string{"a.example.com,b.example.com", "127.0.0.1", "https://bad.example.com", "*.example.com", "", base[1]} {
		call(base[0], strings.Replace(add, "Other.Example.com", bad, 1), 400)
	}
	cfg := restrictPanelTLS(&tls.Config{}, panelWeb.domains)
	guard := guardPanelHosts(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }), panelWeb.domains)
	check := func(host string, allowed bool) {
		t.Helper()
		_, err := cfg.GetConfigForClient(&tls.ClientHelloInfo{ServerName: host})
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, httptest.NewRequest("GET", "https://"+host+"/", nil))
		if (rec.Code == 204) != allowed || (err == nil) != allowed || (panelWeb.checkCertificateHost(context.Background(), host) == nil) != allowed {
			t.Fatalf("Host, SNI and ACME should agree on allowed=%v", allowed)
		}
	}
	check(other, false)
	call(base[0], add, 200)
	check(other, true)
	check(base[1], true)
	call(base[0], add, 409)
	call(base[0], strings.Replace(del, other, base[0], 1), 400)
	call(other+":443", del, 409)
	addressPolicy.Store(&nodeAddressPolicy{Backups: []string{"https://" + other}})
	call(base[0], del, 409)
	addressPolicy.Store(&nodeAddressPolicy{})
	if !slices.Contains(newPanelWeb(base, false, false).domains(), other) {
		t.Fatal("missing alias after restart")
	}
	if slices.Contains(newPanelWeb(panelDomains{"new.example.com"}, false, false).domains(), other) {
		t.Fatal("aliases leaked to different deployment")
	}
	for _, w := range []*panelWebsite{newPanelWeb(base, true, false), newPanelWeb(base, false, true), newPanelWeb(nil, false, false)} {
		if w.canEdit() || slices.Contains(w.domains(), other) {
			t.Fatal("unexpected domain control")
		}
	}
	call(base[0], del, 200)
	check(other, false)
	check(base[0], true)
	check(base[1], true)
	if !slices.Equal(newPanelWeb(base, false, false).domains(), base) {
		t.Fatal("removed alias became active again")
	}
	if err := db.Migrator().DropTable(&KV{}); err != nil {
		t.Fatal(err)
	}
	call(base[0], strings.Replace(add, "revision\":0", "revision\":2", 1), 503)
	check(other, false)
}
