package main

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func monitorGET(t *testing.T, u *User, h gin.HandlerFunc, q string, code int) string {
	t.Helper()
	rr := request(t, u, func(c *gin.Context) {
		c.Request = httptest.NewRequest("GET", "/history?"+q, nil)
		h(c)
	}, "GET", "")
	if rr.Code != code || (code == 200 && rr.Header().Get("Cache-Control") != "no-store") {
		t.Fatal(q, rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

func TestHistoryRollupAndCopy(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.db"), filepath.Join(dir, "dst.db")
	conn := maintenanceDB(t, src)
	db = conn
	var m monitor
	now := time.Now().Truncate(time.Hour)
	before := now.Add(-72 * time.Hour).Unix()
	key := HistoryStream{SourceID: 4, GroupID: 6, TargetID: 7, Transport: "udp"}
	save := func(offset int64, state string, lat, loss float64) {
		t.Helper()
		v := monitorValue{state: state}
		v.put(0, lat)
		v.put(2, loss)
		if err := m.save(conn, offset, map[HistoryStream]monitorValue{key: v}); err != nil {
			t.Fatal(err)
		}
	}
	save(now.Add(-historyRetention-time.Hour).Unix(), "healthy", 500, 20)
	// 三次有效延迟分布在两个分钟桶，失联时保留空值，按样本数加权。
	save(before, "healthy", 10, 0)
	save(before+5, "healthy", 20, -1)
	save(before+10, "down", -1, -1)
	save(before+65, "healthy", 90, 25)
	save(before+65, "healthy", 200, 66) // 同一时段不重复写入
	save(before+600, "unknown", -1, -1)
	save(now.Add(-9*time.Hour).Unix(), "healthy", 2, 0)
	save(now.Add(-time.Hour).Unix(), "healthy", 6, 0)
	for range 2 {
		if err := compactHistory(conn, now); err != nil {
			t.Fatal(err)
		}
	}
	var pts []HistoryPoint
	if err := conn.Order("at").Find(&pts).Error; err != nil || len(pts) != 4 {
		t.Fatal(pts, err)
	}
	if pts[0].Span != 300 || pts[0].At != before || pts[0].State != "down" || pts[2].Span != 60 || pts[3].Span != 5 {
		t.Fatal(pts)
	}
	var agg monitorValue
	if err := agg.merge(pts[0]); err != nil || *agg.mean(0) != 40 || *agg.mean(2) != 12.5 || agg.Count[0] != 3 || agg.mean(1) != nil {
		t.Fatal(agg, err)
	}
	w := historyWindow{from: before, to: before + 899, step: 300}
	bins, err := historySeries(conn, key, historyWindow{from: before + 301, to: before + 899, step: 1800})
	if err != nil || len(bins) != 1 || bins[0]["state"] != "unknown" {
		t.Fatal("unrelated samples before range", bins, err)
	}
	out, err := historySeries(conn, key, w)
	if err != nil || len(out) != 2 || out[1]["at"] != before+600 || out[1]["loss_pct"].(*float64) != nil {
		t.Fatal(out, err)
	}
	if err := conn.Create(&Incident{Kind: "node", State: "offline", NodeID: 4, SourceGroupID: 3, StartedAt: before}).Error; err != nil {
		t.Fatal(err)
	}
	for i := range 210 {
		save(now.Unix()-int64(5*i), "healthy", 2, 0)
	}
	if err := cliCopyDatabase(src, dst); err != nil {
		t.Fatal(err)
	}
	cloned := maintenanceDB(t, dst)
	var count int64
	if err := cloned.Model(&HistoryPoint{}).Count(&count).Error; err != nil || count != 214 {
		t.Fatal(err, count)
	}
	if err := cloned.Model(&Incident{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatal(err, count)
	}
	out, err = historySeries(cloned, key, w)
	if err != nil || len(out) != 2 || *out[0]["latency_ms"].(*float64) != 40 {
		t.Fatal(out, err)
	}
}

func TestHistoryCompactionRollback(t *testing.T) {
	sampleDB(t)
	p := HistoryPoint{StreamID: 1, At: time.Now().Add(-8 * time.Hour).Unix(), Span: 5, State: "down", Data: "{}"}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TRIGGER reject_rollup BEFORE INSERT ON history_points BEGIN SELECT RAISE(ABORT,'rollback'); END").Error; err != nil {
		t.Fatal(err)
	}
	if err := compactHistory(db, time.Now()); err == nil {
		t.Fatal("expected write failure")
	}
	var kept HistoryPoint
	if err := db.First(&kept).Error; err != nil || p != kept {
		t.Fatal("lost point", kept, err)
	}
}

func TestHistoryPrivacyGapsAndAccess(t *testing.T) {
	u := sampleDB(t)
	monitorGET(t, u, handleAdminHistory, "node_id=51", 403)
	monitorGET(t, u, handleHistoryCatalog, "", 403)
	u.Admin = true
	now := time.Now()
	for _, row := range []any{&DeviceGroup{ID: 2, Name: "egress", Type: GroupOut, Token: "secret-token"},
		&Node{ID: 51, UID: "src", GroupID: 1, Name: "ingress", IP: "10.0.0.1", LastSeen: now, Conns: 3, ConnsUDP: 1},
		&Node{ID: 52, UID: "dst", GroupID: 2, Name: "target", LastSeen: now}} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { liveMu.Lock(); delete(live, 51); liveMu.Unlock() })
	row := routeMetric{GroupID: 2, NodeID: 52, Transport: "udp", State: "healthy", Samples: 4, LastCheck: now.Unix(), LatencyMS: 12, LossSamples: 4, LossPct: 0, Score: 94}
	l := &routeLive{active: true, updated: now, metrics: []routeMetric{row}, allowed: map[routeID]routeSpec{{group: 2, node: 52, udp: true}: {}}}
	setLive(51, nodeLive{Routes: l, Status: json.RawMessage(`{"os":"linux/arm64","cpu":0,"secret":"must_not_leak","mem_used":2,"mem_total":5,"net_tx":0,"net_rx":20}`)})
	var m monitor
	if err := m.collect(db, now); err != nil {
		t.Fatal(err)
	}
	if err := m.collect(db, now); err != nil {
		t.Fatal(err)
	}
	// 上游仍在线但已断报。过期快照不应续写线路数据。
	if err := db.Model(&Node{}).Where("id = ?", 51).Update("last_seen", now.Add(30*time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	if err := m.collect(db, now.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := db.Model(&HistoryPoint{}).Where("state=?", "healthy").Count(&n).Error; err != nil || n != 1 {
		t.Fatal(n, err)
	}
	catalog := monitorGET(t, u, handleHistoryCatalog, "", 200)
	filter := "node_id=51&group_id=2&transport=udp&target_id=52"
	data := monitorGET(t, u, handleAdminHistory, filter+"&range=15m", 200)
	if !strings.Contains(catalog, `"target_id":52`) || !strings.Contains(data, `"loss_pct":0`) || !strings.Contains(data, `"cpu":0`) || !strings.Contains(data, `"memory":40`) || !strings.Contains(data, `"tcp":2`) {
		t.Fatal(catalog, data)
	}
	for _, secret := range []string{"secret-token", "10.0.0.1", "must_not_leak"} {
		if strings.Contains(catalog+data, secret) {
			t.Fatal(secret)
		}
	}
	for _, q := range []string{"", "node_id=1x", "node_id=0", "node_id=51&range=2y", "node_id=51&transport=udp", "node_id=51&group_id=2&target_id=12&transport=tls", "node_id=51&to=1", "node_id=51&from=2&to=1", "node_id=51&from=1&to=10000000"} {
		monitorGET(t, u, handleAdminHistory, q, 400)
	}
	for period, step := range map[string]int{"15m": 5, "1h": 10, "6h": 60, "24h": 300, "7d": 1800, "30d": 7200} {
		var answer struct {
			Step     int
			From, To int64
		}
		body := monitorGET(t, u, handleAdminHistory, "node_id=51&range="+period, 200)
		if json.Unmarshal([]byte(body), &answer) != nil || answer.Step != step || answer.To-answer.From != historyPresets[period] {
			t.Fatal(period, body)
		}
	}
	if err := db.Model(&DeviceGroup{}).Where("id=?", 2).Update("hide_in_status", 2).Error; err != nil {
		t.Fatal(err)
	}
	monitorGET(t, u, handleAdminHistory, filter, 404)
	monitorGET(t, u, handleAdminHistory, "node_id=52", 404)
	if strings.Contains(monitorGET(t, u, handleHistoryCatalog, "", 200), "target") {
		t.Fatal("hidden exit leaked")
	}
}

func TestHistoryMissingSamples(t *testing.T) {
	now := time.Now()
	n := Node{LastSeen: now}
	l := nodeLive{lastSync: now, Status: json.RawMessage(`{"os":"darwin/arm64","cpu":0,"net_tx":0,"mem_total":10,"mem_used":0,"disk_used":5,"disk_total":10}`)}
	x := hostObservation(now, n, l)
	if x.mean(4) != nil || x.mean(5) != nil || x.mean(3) != nil || *x.mean(6) != 50 {
		t.Fatal(x)
	}
	l.Status = json.RawMessage(`{"os":"linux/arm64","cpu":0,"net_tx":0,"available":{"cpu":false,"network":false,"memory":false}}`)
	if x = hostObservation(now, n, l); x.mean(4) != nil || x.mean(3) != nil {
		t.Fatal(x)
	}
	if x = hostObservation(now.Add(time.Hour), n, l); x.state != "offline" || x.mean(0) != nil {
		t.Fatal(x)
	}
	row := routeMetric{State: "healthy", Transport: "udp", LastCheck: now.Unix(), LatencyMS: 11, LossPct: 0, LossSamples: 12, Samples: 2}
	if x = routeObservation(now, row, true); *x.mean(2) != 0 || *x.mean(3) != 0 {
		t.Fatal(x)
	}
	if x = routeObservation(now, row, false); x.mean(0) != nil || x.mean(2) != nil {
		t.Fatal(x)
	}
	if x = routeObservation(now.Add(time.Minute), row, true); x.mean(0) != nil || x.mean(2) != nil || x.mean(3) != nil {
		t.Fatal(x)
	}
	row.State = "down"
	row.ConsecutiveFailures = 2
	if x = routeObservation(now, row, true); x.mean(0) != nil || x.mean(1) != nil {
		t.Fatal("stale latency", x)
	}
}
