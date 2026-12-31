package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func TestHAConfiguration(t *testing.T) {
	for _, tc := range []struct{ dsn, id string }{
		{"local.db", "pg-a"}, {"mysql://db", "pg-b"}, {"postgres://", " "},
		{"postgres://", "../not-an-id"}, {"postgres://", strings.Repeat("x", 64)},
	} {
		if _, _, err := openHA(tc.dsn, tc.id); err == nil {
			t.Fatal("accepted invalid config")
		}
	}
	if dsn := postgresDSN("postgres://host=db-a,db-b user=app"); !strings.HasPrefix(dsn, "host=") {
		t.Fatal(dsn)
	}
	if dsn := postgresDSN("postgres://u@db/panel?host=db"); !strings.HasPrefix(dsn, "postgres://") {
		t.Fatal(dsn)
	}
}

func TestHAGate(t *testing.T) {
	old := addressPolicy.Load()
	t.Cleanup(func() { addressPolicy.Store(old) })
	sampleDB(t)
	h := &panelHA{}
	test := func(h *panelHA, path, method string, want int, hdr ...string) {
		t.Helper()
		r := gin.New()
		r.Use(h.gate)
		r.Handle(method, path, func(c *gin.Context) { c.Status(204) })
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		for _, key := range hdr {
			req.Header.Set(key, "fixture")
		}
		r.ServeHTTP(w, req)
		if w.Code != want || (want == 503 && w.Header().Get("Retry-After") == "") {
			t.Fatalf("%s %s got %d need %d", method, path, w.Code, want)
		}
	}
	live := time.Now().Add(time.Minute)
	expired := time.Now().Add(-time.Minute)
	const syncPath = "/api/v1/node/sync"
	const wsPath = "/api/v1/node/ws"
	const verifyPath = "/api/v1/node/check-backup"
	test(nil, syncPath, "POST", 204)
	test(h, "/livez", "GET", 200)
	test(h, "/readyz", "GET", 503)
	test(h, verifyPath, "POST", 503)
	h.observed.Store(&live)
	test(h, verifyPath, "POST", 204)
	test(h, wsPath, "GET", 204, "X-Node-Check-UID")
	test(h, wsPath, "GET", 503, "X-Node-UID", "X-Node-Check-UID")
	test(h, wsPath, "GET", 503, "X-Node-UID")
	test(h, syncPath, "POST", 503, "X-Node-Check-UID")
	test(h, "/api/v1/admin/users", "POST", 503)
	h.until.Store(&live)
	test(h, "/readyz", "HEAD", 200)
	test(h, syncPath, "POST", 204)
	h.uncertain.Store(true)
	test(h, syncPath, "POST", 503)
	h.uncertain.Store(false)
	h.until.Store(&expired)
	test(h, syncPath, "POST", 503)
	test(h, "/readyz", "GET", 503)
	test(h, "/livez", "HEAD", 200)
}

func TestHAAuthErrorsDoNotLogOut(t *testing.T) {
	sampleDB(t)
	if err := db.Callback().Query().Before("gorm:query").Register("test:auth-outage", func(tx *gorm.DB) { tx.AddError(errors.New("unavailable")) }); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.GET("/account", authRequired, handleMe)
	r.POST("/login", handleLogin)
	for method, path := range map[string]string{"GET": "/account", "POST": "/login"} {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"username":"admin","password":"fixture"}`))
		req.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != 503 || strings.Contains(w.Body.String(), "unavailable") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}

func TestHAFromSQLite(t *testing.T) {
	dsn, _ := haTrafficTestDSN(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "source.db")
	old := db
	t.Cleanup(func() { db = old })
	db = maintenanceDB(t, src)
	signer, err := loadBackupSigner(db)
	if err != nil {
		t.Fatal(err)
	}
	policy, _ := json.Marshal(nodeAddressPolicy{Revision: 7, Backups: []string{"https://standby.example.org"}})
	for _, obj := range []any{
		&User{ID: 17, Admin: true, Enabled: true, Username: "test"},
		&Session{Token: "old", UserID: 17},
		&KV{Key: "node_address", Value: string(policy)},
		&TrafficReceipt{GroupID: 1, UID: "test", Boot: "boot", Seq: 6, SeenAt: time.Now().Unix()},
	} {
		if err := db.Create(obj).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := cliCopyDatabase(src, dsn); err != nil {
		t.Fatal(err)
	}
	g, h, err := openHA(dsn, "first")
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := g.DB()
	defer pool.Close()
	defer h.elector.Close()
	migrated, err := prepareHA(g, dir)
	if err != nil || !bytes.Equal(signer, migrated) {
		t.Fatal("signing identity changed", err)
	}
	var receipt TrafficReceipt
	var count int64
	var row KV
	if g.First(&receipt).Error != nil || receipt.Seq != 6 ||
		g.First(&row, "key=?", "node_address").Error != nil || row.Value != string(policy) ||
		g.Model(&Session{}).Count(&count).Error != nil || count != 0 {
		t.Fatal("unexpected migrated data")
	}
	if _, err = h.tick(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	u := User{Username: "next"}
	if err = g.Create(&u).Error; err != nil || u.ID != 18 {
		t.Fatal("incorrect PostgreSQL sequence", u.ID, err)
	}
	if err = cliCopyDatabase(src, dsn); err == nil {
		t.Fatal("live cluster allowed as copy target")
	}
}

// Simultaneous elections and a paused writer with a live transaction use
// PostgreSQL's actual lock manager. No sleeps or local-clock assumptions.
func TestHAFencingDuringContention(t *testing.T) {
	dsn, _ := haTrafficTestDSN(t)
	t.Setenv("PANEL_ADMIN_PASSWORD", randHex(16))
	var panels []*panelHA
	var pools []*gorm.DB
	for _, id := range []string{"north", "east", "west"} {
		g, h, err := openHA(dsn, id)
		if err != nil {
			t.Fatal(err)
		}
		pool, err := g.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { h.elector.Close(); pool.Close() })
		if _, err = prepareHA(g, t.TempDir()); err != nil {
			t.Fatal(err)
		}
		panels = append(panels, h)
		pools = append(pools, g)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	type vote struct {
		i    int
		term haTerm
		err  error
	}
	votes := make(chan vote, len(panels))
	campaign := func(indices ...int) []vote {
		start := make(chan struct{})
		for _, i := range indices {
			go func() {
				<-start
				term, err := panels[i].tick(ctx, false)
				votes <- vote{i, term, err}
			}()
		}
		close(start)
		var leaders []vote
		for range indices {
			v := <-votes
			if v.err != nil {
				t.Fatal(v.err)
			}
			if v.term.number > 0 {
				leaders = append(leaders, v)
			}
		}
		return leaders
	}
	first := campaign(0, 1, 2)
	if len(first) != 1 || first[0].term.number != 1 {
		t.Fatal("expected one initial leader", first)
	}
	i := first[0].i
	second, third := (i+1)%3, (i+2)%3
	leader := panels[i]
	dupe := &panelHA{id: leader.id, owner: randHex(20), elector: panels[second].elector}
	if _, err := dupe.tick(ctx, false); err == nil {
		t.Fatal("accepted duplicate live member name")
	}
	tx := pools[i].WithContext(ctx).Begin()
	defer tx.Rollback()
	if err := tx.Create(&KV{Key: "uncommitted", Value: "true"}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := leader.tick(ctx, true); err != nil {
		t.Fatal("business lock blocked lease renewal", err)
	}
	if _, err := leader.elector.ExecContext(ctx, "UPDATE fwdpanel_ha_lease SET expires_at=clock_timestamp()-interval '1 second' WHERE slot=1"); err != nil {
		t.Fatal(err)
	}
	if winners := campaign(second, third); len(winners) != 0 {
		t.Fatal("takeover passed an active write", winners)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	winners := campaign(second, third)
	if len(winners) != 1 || winners[0].term.number != 2 {
		t.Fatal("expected a single successor", winners)
	}
	var saved KV
	if pools[winners[0].i].Where(&KV{Key: "uncommitted"}).First(&saved).Error != nil || saved.Value != "true" {
		t.Fatal("missing last committed data")
	}
}
