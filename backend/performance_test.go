package main

import (
	"net/http/httptest"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func performanceFixture(t *testing.T) *User {
	t.Helper()
	oldDB, oldMode := db, lightMode()
	t.Cleanup(func() {
		performance.mu.Lock()
		defer performance.mu.Unlock()
		applyPerformanceMode(oldMode)
		db = oldDB
	})
	u := sampleDB(t)
	restorePerformanceMode()
	if lightMode() {
		t.Fatal("existing installations should default to performance mode")
	}
	return u
}

func TestPerformanceAccessAndPersistence(t *testing.T) {
	u := performanceFixture(t)
	s := Session{Token: randHex(24), UserID: u.ID, ExpireAt: time.Now().Add(time.Hour)}
	if err := db.Create(&s).Error; err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	registerRoutes(r.Group("/api/v1"))
	call := func(method, path, token, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/admin/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s got %d want %d", method, path, w.Code, want)
		}
		return w.Body.String()
	}
	const light = `{"mode":"light"}`
	for _, method := range []string{"GET", "PUT"} {
		call(method, "performance", "", light, 401)
		call(method, "performance", s.Token, light, 403)
	}
	if err := db.Model(u).Update("admin", true).Error; err != nil {
		t.Fatal(err)
	}
	call("PUT", "kv/"+performanceKey, s.Token, light, 404)
	for _, bad := range []string{"", "null", "{}", `{"mode":"low"}`, `{"mode":"light","other":0}`, light + "{}", light + strings.Repeat(" ", 1024)} {
		call("PUT", "performance", s.Token, bad, 400)
	}
	if lightMode() {
		t.Fatal("unauthorized or invalid write changed the mode")
	}
	call("PUT", "performance", s.Token, light, 200)
	call("PUT", "performance", s.Token, light, 200)
	call("PUT", "kv/site", s.Token, `{"title":"Example"}`, 200)
	if !lightMode() {
		t.Fatal("site settings overwrote performance mode")
	}
	performance.mu.Lock()
	applyPerformanceMode(false)
	performance.mu.Unlock()
	restorePerformanceMode()
	if call("GET", "performance", s.Token, "", 200) != light {
		t.Fatal("failed to restore light mode")
	}
	call("PUT", "performance", s.Token, `{"mode":"performance"}`, 200)
	restorePerformanceMode()
	if lightMode() || loadSite().Title != "Example" {
		t.Fatal("mode and site settings should be independent")
	}
}

func TestPerformanceStorageFailure(t *testing.T) {
	u := performanceFixture(t)
	if err := db.Migrator().DropTable(&KV{}); err != nil {
		t.Fatal(err)
	}
	w := request(t, u, handleSetPerformanceMode, "PUT", `{"mode":"light"}`)
	if w.Code != 503 || lightMode() || strings.Contains(w.Body.String(), "table") {
		t.Fatal("failed write applied a change or exposed storage details")
	}
}

func TestPerformanceConcurrentWrites(t *testing.T) {
	u := performanceFixture(t)
	gin.SetMode(gin.TestMode)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := []string{`{"mode":"performance"}`, `{"mode":"light"}`}[i%2]
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Set("user", u)
			c.Request = httptest.NewRequest("PUT", "/", strings.NewReader(body))
			handleSetPerformanceMode(c)
			if c.Writer.Status() != 200 {
				t.Errorf("status %d", c.Writer.Status())
			}
		}()
	}
	wg.Wait()
	var saved performanceSetting
	if !getKV(performanceKey, &saved) || !saved.valid() || lightMode() != (saved.Mode == "light") {
		t.Fatal("active and persisted modes differ")
	}
}

func TestPerformanceRestoresGCPolicy(t *testing.T) {
	u := performanceFixture(t)
	old := debug.SetGCPercent(95)
	defer debug.SetGCPercent(old)
	t.Setenv("GOGC", "95")
	set := func(mode string) {
		t.Helper()
		if w := request(t, u, handleSetPerformanceMode, "PUT", `{"mode":"`+mode+`"}`); w.Code != 200 {
			t.Fatal(w.Code)
		}
	}
	set("light")
	set("performance")
	if got := debug.SetGCPercent(95); got != 95 || performance.adjustedGC {
		t.Fatal("explicit GC configuration was overridden")
	}
	if err := os.Unsetenv("GOGC"); err != nil {
		t.Fatal(err)
	}
	set("light")
	set("light")
	if got := debug.SetGCPercent(60); got != 60 {
		t.Fatal("light GC policy not applied")
	}
	set("performance")
	if got := debug.SetGCPercent(95); got != 95 {
		t.Fatal("GC policy not restored")
	}
}
