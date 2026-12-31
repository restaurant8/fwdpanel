package main

import (
	"path/filepath"
	"testing"
	"time"
)

// 在独立临时库中构造 30 天跨三种分辨率的连续样本。仅在运行 benchmark 时执行。
// 检查读取成本随留存条数增长时，前端仍只会收到最多 361 个时段。
func BenchmarkThirtyDayHistory(b *testing.B) {
	tx, err := openDB(filepath.Join(b.TempDir(), "history.db"))
	if err != nil {
		b.Fatal(err)
	}
	sqlDB, err := tx.DB()
	if err != nil {
		b.Fatal(err)
	}
	defer sqlDB.Close()
	if err := tx.AutoMigrate(&HistoryPoint{}, &HistoryStream{}); err != nil {
		b.Fatal(err)
	}
	now := time.Now().Truncate(2 * time.Hour)
	window := historyWindow{from: now.Add(-historyRetention).Unix(), to: now.Unix() - 1, step: 7200}
	key := HistoryStream{SourceID: 9, GroupID: 15, TargetID: 24, Transport: "udp"}
	stream := key
	if err := tx.Create(&stream).Error; err != nil {
		b.Fatal(err)
	}
	points := make([]HistoryPoint, 0, 16000)
	for at := window.from; at <= window.to; {
		span := 300
		if at >= now.Add(-detailRetention).Unix() {
			span = 5
		} else if at >= now.Add(-minuteRetention).Unix() {
			span = 60
		}
		var value monitorValue
		value.state = "healthy"
		for i := range value.Count {
			value.Count[i] = uint32(span / 5)
			value.Sum[i] = float64((1 + i) * span / 5)
		}
		if at == window.from+3600 {
			value.state = "down"
		}
		point, err := value.point(stream.ID, at, span)
		if err != nil {
			b.Fatal(err)
		}
		points = append(points, point)
		at += int64(span)
	}
	if err := tx.CreateInBatches(points, 100).Error; err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		rows, err := historySeries(tx, key, window)
		if err != nil || len(rows) != 360 || rows[0]["state"] != "down" || *rows[359]["latency_ms"].(*float64) != 1 {
			b.Fatal(len(rows), err)
		}
	}
	b.ReportMetric(float64(len(points)), "rows/query")
}
