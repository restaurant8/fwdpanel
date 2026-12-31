package main

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// 从日内小计跨到次日结算，再迁库重启。缓存与原始明细同时存在也只能计算一次。
func TestOperationsCopyAcrossMidnight(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "panel.db"), filepath.Join(dir, "copy.db")
	prev, snapshot := db, scheduleSnapshot.Swap(nil)
	t.Cleanup(func() { db = prev; scheduleSnapshot.Store(snapshot) })
	db = maintenanceDB(t, src)
	day := time.Date(2026, 6, 12, 0, 0, 0, 0, time.UTC)
	noon, next := day.Add(12*time.Hour), day.Add(24*time.Hour)
	p := defaultOperationPolicy()
	p.Enabled, p.GroupIDs = true, []uint{2}
	p, err := saveOperationPolicy(db, p, noon)
	if err != nil {
		t.Fatal(err)
	}
	host := HistoryStream{SourceID: 4}
	route := HistoryStream{SourceID: 4, GroupID: 2, TargetID: 5, Transport: "udp"}
	var m monitor
	save := func(at time.Time, online bool, delay float64) {
		t.Helper()
		last := at
		if !online {
			last = last.Add(-time.Hour)
		}
		sample := monitorValue{state: "healthy"}
		sample.put(0, delay)
		values := map[HistoryStream]monitorValue{
			host: hostObservation(at, Node{LastSeen: last}, nodeLive{}), route: sample,
		}
		if err := m.save(db, at.Unix(), values); err != nil {
			t.Fatal(err)
		}
	}
	save(day.Add(time.Hour), true, 10)
	if err := maintainQualityReports(db, noon); err != nil {
		t.Fatal(err)
	}
	save(noon, false, 30)
	save(next, true, 90)
	at := next.Add(-10 * time.Second)
	state := OperationState{SourceID: 4, GroupID: 2, NodeID: 5, Transport: "udp",
		Stage: "reduced", Reason: "loss", Pct: p.FloorPct, Since: at.Unix(), LastAt: at.Unix(), LastReport: at.UnixNano()}
	event := state.event(at.Unix(), state.Stage, state.Reason, state.Pct)
	event.PreviousPct = 100
	for _, row := range []any{&state, &event} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := compactHistory(db, next); err != nil {
		t.Fatal(err)
	}
	if err := maintainQualityReports(db, next); err != nil {
		t.Fatal(err)
	}
	if err := cliCopyDatabase(src, dst); err != nil {
		t.Fatal(err)
	}
	clone := maintenanceDB(t, dst)
	got, err := readOperationPolicy(clone)
	if err != nil || !reflect.DeepEqual(got, p) {
		t.Fatal(got, err)
	}
	var s OperationState
	var e OperationEvent
	if err := clone.First(&s).Error; err != nil || s != state {
		t.Fatal(s, err)
	}
	if err := clone.First(&e).Error; err != nil || e != event {
		t.Fatal(e, err)
	}
	for range 2 {
		if err := maintainQualityReports(clone, next.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	entries, generated, err := loadQualityEntries(clone, day.Unix(), next.Unix(), next.Add(2*time.Hour).Unix(), false)
	if err != nil || generated != next.Unix() || entries[host] == nil || entries[route] == nil {
		t.Fatal("missing original settlement", generated, err)
	}
	h, r := entries[host], entries[route]
	if h.Online != 1 || h.Offline != 1 || r.Count[0] != 2 || r.Actions != 1 || r.Recoveries != 0 {
		t.Fatalf("host=%+v route=%+v", h, r)
	}
	checkQualityMetric(t, "latency", r.mean(0), 20)
	var n int64
	if err := clone.Model(&QualityReport{}).Where("source_id = 0").Count(&n).Error; err != nil || n != qualityDays {
		t.Fatal(n, err)
	}
}
