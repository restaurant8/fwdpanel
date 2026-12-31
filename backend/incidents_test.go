package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func incidentEvents(t *testing.T, tx *gorm.DB, want int) []Incident {
	t.Helper()
	var rows []Incident
	if err := tx.Order("id").Find(&rows).Error; err != nil || len(rows) != want {
		t.Fatalf("want %d events, got %+v: %v", want, rows, err)
	}
	return rows
}

func TestIncidentNodeRestartAndRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	reopen := func() *gorm.DB {
		tx, err := openDB(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.AutoMigrate(&Incident{}); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	tx := reopen()
	base := time.Now().Truncate(time.Second)
	nodes := []Node{{ID: 1, GroupID: 2}, {ID: 3, GroupID: 2, LastSeen: base.Add(-time.Hour)}}
	tick := func(at time.Time) {
		t.Helper()
		if err := trackIncidents(tx, at, nodes, nil); err != nil {
			t.Fatal(err)
		}
	}
	tick(base) // 启动前就已离线或从未上报。
	nodes[0].LastSeen = base
	tick(base)
	off := base.Add(nodeOnlineWindow)
	tick(off.Add(-time.Second))
	incidentEvents(t, tx, 0)
	tick(off)
	tick(off.Add(2 * time.Second))
	e := incidentEvents(t, tx, 1)[0]
	if e.Kind != "node" || e.State != "offline" || e.OpenKey == nil || e.StartedAt != off.Unix() {
		t.Fatal(e)
	}
	conn, _ := tx.DB()
	conn.Close()
	tx = reopen()
	conn, _ = tx.DB()
	defer conn.Close()
	tick(off.Add(time.Minute))
	nodes[0].LastSeen = time.Time{}
	tick(off.Add(62 * time.Second))
	e = incidentEvents(t, tx, 1)[0]
	if e.EndedAt != 0 || e.LastSeenAt != off.Unix()+60 || !e.Stale {
		t.Fatal(e)
	}
	back := off.Add(65 * time.Second)
	nodes[0].LastSeen = back
	tick(back.Add(time.Second))
	e = incidentEvents(t, tx, 1)[0]
	if e.EndedAt != back.Unix() || e.State != "online" || e.OpenKey != nil || e.Stale || e.Severity != "offline" {
		t.Fatal(e)
	}
	tick(back.Add(nodeOnlineWindow))
	incidentEvents(t, tx, 2)
	if err := pruneIncidents(tx, back); err != nil {
		t.Fatal(err)
	}
	incidentEvents(t, tx, 2)
	if err := pruneIncidents(tx, back.Add(200*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if latest := incidentEvents(t, tx, 1)[0]; latest.ID == e.ID || latest.EndedAt != 0 {
		t.Fatal(latest)
	}
}

func TestIncidentRouteMergeAndConfirmation(t *testing.T) {
	sampleDB(t)
	now := time.Now().Truncate(time.Second)
	nodes := []Node{{ID: 1, GroupID: 1}, {ID: 2, GroupID: 3}}
	allowed := &routeLive{active: true, allowed: map[routeID]routeSpec{{group: 3, node: 2, udp: true}: {}}}
	m := routeMetric{GroupID: 3, NodeID: 2, Transport: "udp", State: "degraded", ConsecutiveFailures: 1,
		Samples: 8, LossSamples: 10, LatencyMS: 75.5, LastCheck: now.Unix()}
	report := func() *routeLive {
		return allowed.snapshot([]routeMetric{m, m}, false, now)
	}
	track := func(l *routeLive) {
		t.Helper()
		nodes[0].LastSeen = now
		if err := trackIncidents(db, now, nodes, map[uint]*routeLive{1: l}); err != nil {
			t.Fatal(err)
		}
	}
	writes := func() int {
		var n int
		if err := db.Raw("SELECT total_changes()").Scan(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	first := report()
	track(first)
	count := writes()
	now = now.Add(2 * time.Second)
	track(first)
	if writes() != count {
		t.Fatal("repeated snapshot wrote to database")
	}
	e := incidentEvents(t, db, 1)[0]
	if e.Severity != "degraded" || e.PeakLatencyMS != nil || e.PeakLossPct == nil || *e.PeakLossPct != 0 {
		t.Fatal(e)
	}
	m.State, m.ConsecutiveFailures, m.FailurePct, m.LossPct = "down", 5, 80, 20
	now = now.Add(5 * time.Second)
	track(report())
	m.State, m.ConsecutiveFailures, m.FailurePct, m.LossPct, m.LatencyMS = "recovering", 0, 20, 30, 15.5
	now = now.Add(5 * time.Second)
	track(report())
	open := incidentEvents(t, db, 1)[0]
	if open.StartedAt != e.StartedAt || open.LastSeenAt != now.Unix() || open.State != "recovering" ||
		open.Severity != "down" || open.EndedAt != 0 || open.Reason == "" ||
		*open.PeakFailures != 5 || *open.PeakFailurePct != 80 || *open.PeakLossPct != 30 || *open.PeakLatencyMS != 15.5 {
		t.Fatal(open)
	}
	// 缺报、截断、未知、过期、撤销授权和已删除的出口都不能推断为恢复。
	m.State = "unknown"
	unknown := report()
	m.State = "healthy"
	expired := report()
	now = now.Add(21 * time.Second)
	for _, l := range []*routeLive{nil, allowed.snapshot(nil, true, now), expired, {updated: now, metrics: []routeMetric{m}}} {
		track(l)
	}
	unknown.updated = now
	track(unknown)
	nodes = nodes[:1]
	track(report())
	e = incidentEvents(t, db, 1)[0]
	if !e.Stale || e.EndedAt != 0 || e.LastSeenAt != open.LastSeenAt {
		t.Fatal(e)
	}
	nodes = nodes[:2]
	m.LastCheck, allowed.active = 0, false // 关闭主动探测时，真实业务成功同样能确认恢复。
	track(report())
	track(report())
	e = incidentEvents(t, db, 1)[0]
	if e.State != "healthy" || e.EndedAt != now.Unix() || e.Severity != "down" || e.OpenKey != nil || e.Stale {
		t.Fatal(e)
	}
	m.State, m.LastCheck = "down", now.Unix()
	now = now.Add(time.Second)
	track(report())
	second := incidentEvents(t, db, 2)[1]
	if second.PeakLossPct != nil || second.PeakFailurePct != nil || second.PeakLatencyMS != nil {
		t.Fatal("passive failure must not supply probe measurements")
	}
}

func TestIncidentQueryVisibilityAndPaging(t *testing.T) {
	u := sampleDB(t)
	if w := request(t, u, handleAdminIncidents, "GET", ""); w.Code != 403 {
		t.Fatal(w.Code)
	}
	u.Admin = true
	now := time.Now().Truncate(time.Second)
	nodes := []Node{{ID: 7, GroupID: 1, Name: "来源", UID: "source-private", IP: "10.9.8.7", LastSeen: now},
		{ID: 8, GroupID: 2, Name: "终点", UID: "exit-private", LastSeen: now}}
	for _, v := range []any{&DeviceGroup{ID: 2, Type: GroupOut, Name: "出口", Token: "out-secret"},
		&DeviceGroup{ID: 3, Type: GroupOut, Name: "静态", Token: "static-secret"}, &nodes} {
		if err := db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	l := routeLive{allowed: map[routeID]routeSpec{}}
	var metrics []routeMetric
	for _, k := range []routeID{{2, 8, false, false}, {2, 8, true, false}, {2, 8, false, true}, {3, 0, false, false}} {
		l.allowed[k] = routeSpec{}
		proto := "tcp"
		if k.udp {
			proto = "udp"
		}
		metrics = append(metrics, routeMetric{GroupID: k.group, NodeID: k.node, Transport: proto, State: "down", Backup: k.backup})
	}
	track := func(at time.Time) {
		t.Helper()
		nodes[0].LastSeen = at
		if err := trackIncidents(db, at, nodes, map[uint]*routeLive{7: l.snapshot(metrics, false, at)}); err != nil {
			t.Fatal(err)
		}
	}
	start := now.Add(-nodeOnlineWindow)
	nodes[1].LastSeen = start
	track(start)
	metrics[1].State = "healthy"
	track(now)
	incidentEvents(t, db, 5)
	get := func(raw string, code, total, count int) []incidentRow {
		t.Helper()
		w := request(t, u, func(c *gin.Context) { c.Request.URL.RawQuery = raw; handleAdminIncidents(c) }, "GET", "")
		body := w.Body.String()
		if w.Code != code || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%q: %d %s", raw, w.Code, body)
		}
		if code != 200 {
			return nil
		}
		for _, secret := range []string{"-secret", "-private", "10.9.8.7", "open_key"} {
			if strings.Contains(body, secret) {
				t.Fatalf("private data in %s", body)
			}
		}
		var data struct {
			Total     int
			Incidents []incidentRow
		}
		if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil || data.Total != total || len(data.Incidents) != count || data.Incidents == nil {
			t.Fatalf("%q want total %d len %d: %s %v", raw, total, count, body, err)
		}
		return data.Incidents
	}
	for _, q := range []string{"page=0", "page_size=101", "page_size=-1", "status=healthy", "kind=udp", "transport=abc",
		"target_id=-1", "node_id=0", "group_id=-1", "backup=bad", "from=100&to=90", "from=foo", "to=-1"} {
		get(q, 400, 0, 0)
	}
	first := get("page_size=2", 200, 5, 2)
	second := get("page=2&page_size=2", 200, 5, 2)
	if first[0].Kind != "node" || first[1].ID <= second[0].ID {
		t.Fatal("pagination not stable")
	}
	get("status=open", 200, 4, 4)
	get("kind=node&node_id=8", 200, 1, 1)
	get("kind=route&node_id=7&group_id=2&target_id=8&transport=tcp", 200, 2, 2)
	get("backup=true", 200, 1, 1)
	get("backup=false", 200, 3, 3)
	if row := get("target_id=0", 200, 1, 1)[0]; row.GroupName != "静态" || row.TargetName != "固定地址" {
		t.Fatal(row)
	}
	if row := get("status=closed&transport=udp", 200, 1, 1)[0]; row.Status != "closed" || row.DurationSec != now.Unix()-start.Unix() || row.TargetName != "终点" {
		t.Fatal(row)
	}
	get("from=1&to=2", 200, 0, 0)
	get("from=4102444800", 200, 4, 4)
	setVisibility := func(id uint, hide int) {
		if err := db.Model(&DeviceGroup{}).Where("id = ?", id).Update("hide_in_status", hide).Error; err != nil {
			t.Fatal(err)
		}
	}
	setVisibility(2, 2)
	get("", 200, 1, 1)
	get("target_id=8", 200, 0, 0)
	setVisibility(2, 1)
	get("", 200, 5, 5)
	if err := db.Delete(&Node{}, 8).Error; err != nil {
		t.Fatal(err)
	}
	get("", 200, 1, 1)
	setVisibility(1, 2)
	get("", 200, 0, 0)
}
