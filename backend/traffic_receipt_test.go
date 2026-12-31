package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func trafficFixture(t *testing.T) syncReq {
	t.Helper()
	u := sampleDB(t)
	r := Rule{ID: 1, UserID: u.ID, InGroupID: 1, ListenPort: 23456, Targets: "127.0.0.1:8080"}
	if err := db.Create(&r).Error; err != nil {
		t.Fatal(err)
	}
	return syncReq{UID: "node1", TrafficID: strings.Repeat("a", 32) + "0000000000000001", Traffic: map[uint]int64{1: 100}}
}

func checkTraffic(t *testing.T, bytes, receipts int64) {
	t.Helper()
	var u User
	var r Rule
	var g DeviceGroup
	var daily TrafficDaily
	var groupDaily GroupTrafficDaily
	var count int64
	if db.First(&u).Error != nil || db.First(&r).Error != nil || db.First(&g).Error != nil ||
		db.Find(&daily).Error != nil || db.Find(&groupDaily).Error != nil ||
		db.Model(&TrafficReceipt{}).Count(&count).Error != nil {
		t.Fatal("unable to read traffic ledger")
	}
	if u.TrafficUsed != bytes*3/2 || r.TrafficUsed != bytes || g.TrafficUsed != bytes ||
		daily.Bytes != bytes || groupDaily.Bytes != bytes || count != receipts {
		t.Fatalf("expected %d bytes and %d receipts, got user=%d rule=%d group=%d daily=%d groupDaily=%d receipts=%d",
			bytes, receipts, u.TrafficUsed, r.TrafficUsed, g.TrafficUsed, daily.Bytes, groupDaily.Bytes, count)
	}
}

func TestTrafficReceiptsAcrossFailover(t *testing.T) {
	req := trafficFixture(t)
	// 首次落库成功但响应丢失。另一个面板进程使用新队列重新处理同一批。
	syncNodeForTest(t, "fixture", req, 200)
	trafficWriter = newTrafficQueue(4)
	defer func() { close(trafficWriter.jobs); trafficWriter = nil }()
	syncNodeForTest(t, "fixture", req, 200)
	checkTraffic(t, 100, 1)
	next := req
	next.TrafficID = strings.Repeat("a", 32) + "0000000000000002"
	next.Traffic = map[uint]int64{1: 200}
	syncNodeForTest(t, "fixture", next, 200)
	syncNodeForTest(t, "fixture", req, 200) // 延迟抵达的第一批
	syncNodeForTest(t, "fixture", next, 200)
	checkTraffic(t, 300, 1)
	req.UID = "node2"
	syncNodeForTest(t, "fixture", req, 200)
	req.TrafficID = strings.Repeat("b", 32) + "0000000000000015" // 换进程，面板中途升级
	syncNodeForTest(t, "fixture", req, 200)
	syncNodeForTest(t, "fixture", req, 200)
	checkTraffic(t, 500, 3)
	req.TrafficID = "" // 旧节点没有批次编号，仍逐次计费。
	syncNodeForTest(t, "fixture", req, 200)
	syncNodeForTest(t, "fixture", req, 200)
	checkTraffic(t, 700, 3)
}

func TestTrafficReceiptRollback(t *testing.T) {
	req := trafficFixture(t)
	for i := int64(1); i <= 2; i++ {
		req.TrafficID = fmt.Sprintf("%s%016x", strings.Repeat("a", 32), i)
		if err := db.Exec(`CREATE TRIGGER reject_charge BEFORE UPDATE OF traffic_used ON device_groups
			BEGIN SELECT RAISE(ABORT, 'test fault'); END`).Error; err != nil {
			t.Fatal(err)
		}
		syncNodeForTest(t, "fixture", req, 503)
		checkTraffic(t, (i-1)*100, i-1)
		if err := db.Exec("DROP TRIGGER reject_charge").Error; err != nil {
			t.Fatal(err)
		}
		syncNodeForTest(t, "fixture", req, 200)
		syncNodeForTest(t, "fixture", req, 200)
		checkTraffic(t, i*100, 1)
	}
}

func TestTrafficReceiptValidationAndRetention(t *testing.T) {
	req := trafficFixture(t)
	for _, id := range []string{"x", strings.Repeat("0", 48), strings.Repeat("A", 48), strings.Repeat("z", 48), strings.Repeat("f", 48)} {
		invalid := req
		invalid.TrafficID = id
		syncNodeForTest(t, "fixture", invalid, 422)
	}
	checkTraffic(t, 0, 0)
	receipt, ok := parseTrafficID(1, req.UID, req.TrafficID)
	if !ok || receipt == nil {
		t.Fatal("valid ID rejected")
	}
	group := loadGroup(1)
	results := make(chan error, 12)
	for range cap(results) {
		go func() { results <- recordTraffic(group, req.Traffic, receipt) }()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	checkTraffic(t, 100, 1)
	now := time.Now()
	if err := pruneTrafficReceipts(db, now.Add(29*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	checkTraffic(t, 100, 1)
	if err := pruneTrafficReceipts(db, now.Add(31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	checkTraffic(t, 100, 0)
}
