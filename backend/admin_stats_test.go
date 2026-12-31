package main

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type statsQueryCounter struct {
	logger.Interface
	n atomic.Int64
}

func (s *statsQueryCounter) Trace(context.Context, time.Time, func() (string, int64), error) {
	s.n.Add(1)
}

func TestAdminStatsRanksAndCalendar(t *testing.T) {
	u := sampleDB(t)
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)
	for d := range 2 {
		date := day.AddDate(0, 0, -d).Format(time.DateOnly)
		for i := range 12 {
			bytes := int64(200 - d*100 - i)
			if err := db.Create(&TrafficDaily{date, u.ID + uint(i), bytes}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&GroupTrafficDaily{date, 1 + uint(i), bytes * 2}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	for i, offset := range []int{-32, -31, -1, 0, 1, 31, 0, 0} {
		at := day.AddDate(0, 0, offset)
		order := Order{No: fmt.Sprint(i), Type: "充值", Status: "已完成", PaidAt: &at, Amount: float64(i + 1)}
		if i == 6 {
			order.Status = "未支付"
		} else if i == 7 {
			order.Type = "购买"
		}
		if err := db.Create(&order).Error; err != nil {
			t.Fatal(err)
		}
	}
	counter := &statsQueryCounter{Interface: logger.Discard}
	stats, err := queryAdminStats(db.Session(&gorm.Session{Logger: counter}), day)
	if err != nil || counter.n.Load() != 7 {
		t.Fatal("query count", counter.n.Load(), err)
	}
	if stats["today_bytes"] != int64(2334) || stats["yesterday_bytes"] != int64(1134) ||
		stats["recharge_today"] != 4.0 || stats["recharge_yesterday"] != 3.0 ||
		stats["recharge_month"] != 9.0 || stats["recharge_last_month"] != 5.0 {
		t.Fatal(stats)
	}
	for key, first := range map[string]rankRow{
		"user_rank_today": {"test (#17)", 200}, "user_rank_yesterday": {"test (#17)", 100},
		"node_rank_today": {"In (#1)", 400}, "node_rank_yesterday": {"In (#1)", 200},
	} {
		if rows := stats[key].([]rankRow); len(rows) != 10 || rows[0] != first {
			t.Fatal(key, rows)
		}
	}
	if got := stats["user_rank_today"].([]rankRow)[9]; got != (rankRow{" (#26)", 191}) {
		t.Fatal("missing account", got)
	}
}

func TestLightAdminStatsOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lightMaintenanceFixture(t)
		sampleDB(t)
		counter := &statsQueryCounter{Interface: logger.Discard}
		tx := db.Session(&gorm.Session{Logger: counter})
		// 暂用 SQLite 的唯一连接，让并发请求稳定地落在同一次查询期间。
		pool, _ := tx.DB()
		conn, err := pool.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		today := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		cancelled := make(chan error, 1)
		go func() {
			_, err := loadAdminStats(ctx, tx, today)
			cancelled <- err
		}()
		synctest.Wait()
		results := make(chan gin.H, 2)
		for range 2 {
			go func() {
				stats, err := loadAdminStats(t.Context(), tx, today)
				if err != nil {
					t.Error(err)
				}
				results <- stats
			}()
		}
		synctest.Wait()
		cancel()
		if err := <-cancelled; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		conn.Close()
		a, b := <-results, <-results
		if counter.n.Load() != 7 || a == nil || b == nil {
			t.Fatal("duplicate or cancelled query", counter.n.Load())
		}
		a["traffic_queue"] = queueStats()
		if _, ok := b["traffic_queue"]; ok {
			t.Fatal("responses share writable map")
		}
		if _, err := loadAdminStats(t.Context(), tx, today); err != nil || counter.n.Load() != 14 {
			t.Fatal("completed result reused", err, counter.n.Load())
		}
	})
}
