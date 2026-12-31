package main

import (
	"encoding/csv"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func qualityFixture(t *testing.T) *User {
	t.Helper()
	u := sampleDB(t)
	u.Admin = true
	for _, rows := range []any{
		&[]DeviceGroup{
			{ID: 2, Type: GroupOut, Name: "出口", Token: "private-token"},
			{ID: 3, Type: GroupOut, Name: "隐藏", Token: "hidden-token", HideInStatus: 2},
		},
		&[]Node{
			{ID: 10, GroupID: 1, UID: "source", Name: "入口", IP: "192.0.2.10"},
			{ID: 20, GroupID: 2, UID: "target", Name: "出口节点"},
			{ID: 30, GroupID: 3, UID: "hidden", Name: "隐藏节点"},
		},
	} {
		if err := db.Create(rows).Error; err != nil {
			t.Fatal(err)
		}
	}
	return u
}

func readQualityDay(t *testing.T, tx *gorm.DB, day, now time.Time) qualityDay {
	t.Helper()
	d, err := qualityWindow(day.Format(time.DateOnly), now)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.read(tx, &User{Admin: true}, now); err != nil {
		t.Fatal(err)
	}
	return d
}

func checkQualityMetric[T float64 | int64](t *testing.T, metric string, got *T, want T) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s missing, want %v", metric, want)
	}
	if *got != want {
		t.Fatalf("%s = %v, want %v", metric, *got, want)
	}
}

func TestQualityReportCalendar(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		date  string
		hours int64
	}{{"2025-03-09", 23}, {"2025-11-02", 25}} {
		day, err := time.ParseInLocation(time.DateOnly, tc.date, loc)
		if err != nil {
			t.Fatal(err)
		}
		now := day.AddDate(0, 0, 29).Add(17 * time.Minute)
		d, err := qualityWindow(tc.date, now)
		if err != nil || d.MinDate != tc.date || d.InProgress || d.From != day.Unix() ||
			d.To-d.From != tc.hours*3600 || d.Timezone != day.Format("MST -07:00") {
			t.Fatal(d, err)
		}
		today, err := qualityWindow(d.Today, now)
		if err != nil || !today.InProgress || today.To != now.Unix()+1 || today.To-today.From != 17*60+1 {
			t.Fatal(today, err)
		}
		for _, date := range []string{"", "2025-02-29", "2025-3-9", tc.date + "T00:00:00",
			day.AddDate(0, 0, -1).Format(time.DateOnly), now.AddDate(0, 0, 1).Format(time.DateOnly)} {
			if _, err := qualityWindow(date, now); err == nil {
				t.Fatalf("accepted invalid date %q", date)
			}
		}
	}
}

func TestQualityReportHistoryRollup(t *testing.T) {
	qualityFixture(t)
	now := time.Date(2026, 1, 7, 12, 0, 0, 0, time.FixedZone("NPT", 5*3600+45*60))
	day := qualityMidnight(now).AddDate(0, 0, -4)
	host := HistoryStream{SourceID: 10}
	udp := HistoryStream{SourceID: 10, GroupID: 2, TargetID: 20, Transport: "udp"}
	tcp := HistoryStream{SourceID: 10, GroupID: 2, Transport: "tcp"}
	hidden := HistoryStream{SourceID: 10, GroupID: 3, TargetID: 30, Transport: "udp"}
	metric := func(lat, jitter, loss, fail, score float64) monitorValue {
		v := monitorValue{state: "healthy"}
		v.put(0, lat)
		v.put(1, jitter)
		v.put(2, loss)
		v.put(3, fail)
		v.put(6, score)
		return v
	}
	var m monitor
	save := func(offset int64, values map[HistoryStream]monitorValue) {
		t.Helper()
		if err := m.save(db, day.Unix()+offset, values); err != nil {
			t.Fatal(err)
		}
	}
	// 新格式和旧版单点都能准确还原。中间缺采的时间不算离线。
	online := hostObservation(day, Node{LastSeen: day}, nodeLive{})
	offline := hostObservation(day, Node{LastSeen: day.Add(-time.Hour)}, nodeLive{})
	save(-5, map[HistoryStream]monitorValue{host: offline})
	save(0, map[HistoryStream]monitorValue{host: online, udp: metric(10, 0, 0, 0, 100), hidden: metric(1000, 10, 50, 50, 100)})
	save(5, map[HistoryStream]monitorValue{host: {state: "online"}, udp: metric(20, 2, 24, 10, 80)})
	save(65, map[HistoryStream]monitorValue{host: offline, tcp: metric(90, 4, -1, 20, 60)})
	save(300, map[HistoryStream]monitorValue{host: {state: "offline"}, udp: metric(-1, -1, -1, 30, 0)})
	save(86400, map[HistoryStream]monitorValue{host: online, udp: metric(1000, 10, 50, 50, 100)})
	// 旧版整分钟的最差状态不能用于推算整分钟的离线时长。
	old := HistoryStream{SourceID: 20}
	if err := db.Create(&old).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&HistoryPoint{StreamID: old.ID, At: day.Unix(), Span: 60, State: "offline", Data: "{}"}).Error; err != nil {
		t.Fatal(err)
	}
	raw := readQualityDay(t, db, day, now)
	if len(raw.Nodes) != 2 || raw.Nodes[0].NodeID != 10 || raw.Nodes[1].NodeID != 20 {
		t.Fatal(raw)
	}
	r := raw.Nodes[0]
	checkQualityMetric(t, "coverage", r.CoveragePct, 0.02)
	checkQualityMetric(t, "online", r.OnlinePct, 50)
	checkQualityMetric(t, "offline", r.OfflineSec, 10)
	checkQualityMetric(t, "latency", r.LatencyMS, 40)
	checkQualityMetric(t, "jitter", r.JitterMS, 2)
	checkQualityMetric(t, "loss", r.LossPct, 12)
	checkQualityMetric(t, "failure", r.FailurePct, 15)
	checkQualityMetric(t, "score", r.Score, 60)
	if empty := raw.Nodes[1]; empty.CoveragePct != nil || empty.OnlinePct != nil || empty.OfflineSec != nil ||
		empty.LatencyMS != nil || empty.JitterMS != nil || empty.LossPct != nil || empty.FailurePct != nil || empty.Score != nil {
		t.Fatal("invented measurements", empty)
	}
	for _, step := range []func(*gorm.DB, time.Time) error{compactHistory, maintainQualityReports} {
		if err := step(db, now); err != nil {
			t.Fatal(err)
		}
		if got := readQualityDay(t, db, day, now); !reflect.DeepEqual(got, raw) {
			t.Fatal("rollup or stored report changed metrics", got)
		}
	}
	if err := db.Model(&DeviceGroup{}).Where("id = 2").Update("hide_in_status", 2).Error; err != nil {
		t.Fatal(err)
	}
	if got := readQualityDay(t, db, day, now); len(got.Nodes) != 1 || got.Nodes[0].LatencyMS != nil || got.Nodes[0].Score != nil {
		t.Fatal("stored report exposed hidden targets", got)
	}
}

func TestQualityReportEventsBySource(t *testing.T) {
	qualityFixture(t)
	now := time.Date(2026, 6, 3, 10, 0, 0, 0, time.UTC)
	day := qualityMidnight(now).AddDate(0, 0, -1)
	from, to := day.Unix(), day.AddDate(0, 0, 1).Unix()
	incidents := []Incident{
		{Kind: "node", NodeID: 10, SourceGroupID: 1, StartedAt: from - 60, EndedAt: from + 5},
		{Kind: "node", NodeID: 10, SourceGroupID: 1, StartedAt: from - 60, EndedAt: from},
		{Kind: "node", NodeID: 10, SourceGroupID: 1, StartedAt: to},
		{Kind: "node", NodeID: 10, SourceGroupID: 1, StartedAt: from - 60, LastSeenAt: from - 1, Stale: true},
		{Kind: "node", NodeID: 10, SourceGroupID: 1, StartedAt: from - 60, LastSeenAt: from - 30},
		{Kind: "node", NodeID: 10, SourceGroupID: 99, StartedAt: from},
		{Kind: "route", NodeID: 10, SourceGroupID: 1, GroupID: 2, TargetID: 20, Transport: "udp", StartedAt: from - 60, LastSeenAt: from, Stale: true},
		{Kind: "route", NodeID: 10, SourceGroupID: 1, GroupID: 2, Transport: "tcp", StartedAt: from, EndedAt: to + 1},
		{Kind: "route", NodeID: 10, SourceGroupID: 1, GroupID: 3, TargetID: 30, Transport: "tcp", StartedAt: from},
	}
	path := OperationState{SourceID: 10, GroupID: 2, NodeID: 20, Transport: "udp"}
	fixed := OperationState{SourceID: 10, GroupID: 2, Transport: "tcp"}
	events := []OperationEvent{
		path.event(from-1, "normal", "loss", 100), path.event(from, "reduced", "loss", 20),
		path.event(from+60, "recovering", "loss", 20), path.event(from+120, "normal", "loss", 100),
		path.event(from+180, "reduced", "loss", 20), path.event(from+240, "reset", "disabled", 100),
		fixed.event(to-1, "reduced", "latency", 20), fixed.event(to, "normal", "latency", 100),
		{At: from, SourceID: 10, GroupID: 3, NodeID: 30, Transport: "tcp", Stage: "normal"},
		{At: from, SourceID: 10, GroupID: 2, NodeID: 30, Transport: "udp", Stage: "reduced"},
	}
	for _, rows := range []any{&incidents, &events} {
		if err := db.Create(rows).Error; err != nil {
			t.Fatal(err)
		}
	}
	before := readQualityDay(t, db, day, now)
	r, target := before.Nodes[0], before.Nodes[1]
	if r.NodeIncidents != 1 || r.RouteIncidents != 2 || r.Incidents != 3 || r.Actions != 3 || r.Recoveries != 1 ||
		target.Actions != 0 || target.Recoveries != 0 || target.Incidents != 0 {
		t.Fatal(r, target)
	}
	if err := maintainQualityReports(db, now); err != nil {
		t.Fatal(err)
	}
	if got := readQualityDay(t, db, day, now.Add(time.Hour)); !reflect.DeepEqual(got, before) {
		t.Fatal("cached event counts or generation time changed", got)
	}
	if err := db.Model(&DeviceGroup{}).Where("id = 2").Update("hide_in_status", 2).Error; err != nil {
		t.Fatal(err)
	}
	if r := readQualityDay(t, db, day, now).Nodes[0]; r.Actions != 0 || r.Recoveries != 0 || r.Incidents != 1 {
		t.Fatal("hidden events were counted", r)
	}
}

func TestQualityReportAPIAndCSV(t *testing.T) {
	admin := qualityFixture(t)
	for _, q := range []string{"", "format=csv"} {
		monitorGET(t, &User{}, handleQualityReport, q, 403)
	}
	for _, q := range []string{"format=", "format=xlsx", "date=", "date=2025-02-30", "date=2000-01-01", "date=9999-12-31", "date=2026-01-01%0A"} {
		monitorGET(t, admin, handleQualityReport, q, 400)
	}
	name, group := "\uFEFF  =1+1,\"a\"", "@出口"
	if err := db.Model(&Node{}).Where("id = 10").Update("name", name).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&DeviceGroup{}).Where("id = 1").Update("name", group).Error; err != nil {
		t.Fatal(err)
	}
	body := monitorGET(t, admin, handleQualityReport, "format=json", 200)
	var d qualityDay
	if err := json.Unmarshal([]byte(body), &d); err != nil || d.Today != d.Date || !d.InProgress || d.GeneratedAt == 0 ||
		len(d.Nodes) != 2 || d.Nodes[0].NodeName != name || d.Nodes[0].GroupName != group {
		t.Fatal(body, err)
	}
	for _, key := range []string{"coverage_pct", "online_pct", "offline_sec", "latency_ms", "jitter_ms", "loss_pct", "failure_pct", "score"} {
		if !strings.Contains(body, "\""+key+"\":null") {
			t.Fatalf("missing explicit null %s in %s", key, body)
		}
	}
	rr := request(t, admin, func(c *gin.Context) {
		c.Request = httptest.NewRequest("GET", "/api/v1/admin/operations/reports?format=csv&date="+d.Date, nil)
		handleQualityReport(c)
	}, "GET", "")
	out := rr.Body.String()
	if rr.Code != 200 || rr.Header().Get("Cache-Control") != "no-store" || rr.Header().Get("X-Content-Type-Options") != "nosniff" ||
		rr.Header().Get("Content-Type") != "text/csv; charset=utf-8" || rr.Header().Get("Content-Disposition") != "attachment; filename=\"quality-"+d.Date+".csv\"" ||
		!strings.HasPrefix(out, "\uFEFF") {
		t.Fatal(rr.Code, rr.Header(), out)
	}
	for _, secret := range []string{"192.0.2.10", "private-token", "隐藏节点", "hidden-token"} {
		if strings.Contains(body+out, secret) {
			t.Fatal("report exposed", secret)
		}
	}
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(out, "\uFEFF"))).ReadAll()
	if err != nil || len(rows) != 3 || len(rows[0]) != 20 || rows[1][0] != d.Date || rows[1][4] != "'"+name ||
		rows[1][6] != "'"+group || strings.Join(rows[1][7:15], "") != "" || rows[1][15] != "0" {
		t.Fatal(rows, err)
	}
	for _, s := range []string{"=1", "+3", " -4", "@data", "\tvalue", "a\r\nb", "\u200b＝1", "　＋5", "\x00－3", "＠test"} {
		if qualityCSVName(s) != "'"+s {
			t.Fatalf("unsafe CSV string %q", s)
		}
	}
	if s := "出口,+1"; qualityCSVName(s) != s {
		t.Fatal("changed ordinary name")
	}
}
