package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// 只在显式提供的本机测试库内创建随机 schema，不在 public 上迁移或清理。
func haTrafficTestDSN(t *testing.T) (string, string) {
	t.Helper()
	u, err := url.Parse(strings.TrimSpace(os.Getenv("FWDPANEL_TEST_HA_DSN")))
	if err != nil || u.Scheme != "postgres" || u.Path != "/fwd_ha_test" {
		t.Skip("需要本机 fwd_ha_test 测试库")
	}
	loopback := func(host string) bool {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.IsLoopback()
	}
	if !loopback(u.Hostname()) {
		t.Skip("仅接受回环 IP")
	}
	q := u.Query()
	for key := range q {
		if key != "sslmode" {
			t.Skip("测试连接仅允许 sslmode 查询参数")
		}
	}
	schema := "traffic_test_" + randHex(12)
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil || cfg.Database != "fwd_ha_test" || !loopback(cfg.Host) {
		t.Skip("只允许本机 fwd_ha_test")
	}
	for _, f := range cfg.Fallbacks {
		if !loopback(f.Host) {
			t.Skip("备用主机必须使用回环 IP")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal("无法连接本机测试库")
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	name := pgx.Identifier{schema}.Sanitize()
	if _, err = conn.Exec(ctx, "CREATE SCHEMA "+name); err != nil {
		t.Fatal("无法创建临时 schema")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(ctx, "DROP SCHEMA "+name+" CASCADE"); err != nil {
			t.Error("清理临时 schema 失败", schema)
		}
	})
	return u.String(), schema
}

func TestHATrafficFailover(t *testing.T) {
	dsn, schema := haTrafficTestDSN(t)
	t.Setenv("PANEL_ADMIN_PASSWORD", randHex(16))
	open := func(id string) (*gorm.DB, *panelHA, []byte) {
		t.Helper()
		g, h, err := openHA(dsn, id)
		if err != nil {
			t.Fatal("无法连接高可用测试库")
		}
		pool, err := g.DB()
		if err != nil {
			t.Fatal("测试库连接池不可用")
		}
		t.Cleanup(func() { pool.Close(); h.elector.Close() })
		g = g.Session(&gorm.Session{Logger: logger.Discard})
		for _, p := range []*sql.DB{pool, h.elector} {
			var ok bool
			if err := p.QueryRowContext(t.Context(), "SELECT current_database()='fwd_ha_test' AND current_schema()=$1", schema).Scan(&ok); err != nil || !ok {
				t.Fatal("面板连接未隔离到临时 schema")
			}
		}
		key, err := prepareHA(g, t.TempDir())
		if err != nil {
			t.Fatalf("面板初始化失败 (%T)", err)
		}
		return g, h, key
	}
	a, first, key := open("first")
	b, second, other := open("second")
	if !bytes.Equal(key, other) {
		t.Fatal("面板签名身份未同步")
	}
	savedDB, savedHA, savedWriter := db, panelCluster, trafficWriter
	t.Cleanup(func() { db, panelCluster, trafficWriter = savedDB, savedHA, savedWriter })
	trafficWriter = nil
	tick := func(h *panelHA, active bool, want int64) {
		t.Helper()
		deadline := time.Now().Add(haSafety)
		term, err := h.tick(t.Context(), active)
		if err != nil || term.number != want {
			t.Fatalf("面板 %s 期望任期 %d，得到 %d (%T)", h.id, want, term.number, err)
		}
		if want != 0 {
			h.until.Store(&deadline)
		}
	}
	tick(first, false, 1)
	tick(second, false, 0)
	db, panelCluster = a, first
	group := DeviceGroup{ID: 1, Name: "In", Type: GroupIn, Token: "fixture", DirectPolicy: 1, Ratio: 1.5}
	rule := Rule{ID: 1, UserID: 1, InGroupID: 1, ListenPort: 23456, Targets: "127.0.0.1:8080"}
	if a.Create(&group).Error != nil || a.Create(&rule).Error != nil {
		t.Fatal("主面板无法写入测试数据")
	}
	req := syncReq{UID: "node1", TrafficID: strings.Repeat("a", 32) + "0000000000000001", Traffic: map[uint]int64{1: 100}}
	syncNodeForTest(t, "fixture", req, 200)
	checkTraffic(t, 100, 1)
	// 模拟提交后响应丢失。停止续租，按实际数据库时间等待旧主到期。
	time.Sleep(haTTL + 100*time.Millisecond)
	tick(second, false, 2)
	if _, err := first.tick(t.Context(), true); !errors.Is(err, errLostLease) {
		t.Fatal("旧主错误续租")
	}
	// 直接通过旧进程的业务连接写入，验证数据库侧能独立拒绝过期所有者。
	next := strings.Repeat("a", 32) + "0000000000000002"
	receipt, _ := parseTrafficID(group.ID, req.UID, next)
	var rejected *pgconn.PgError
	if err := recordTraffic(&group, req.Traffic, receipt); !errors.As(err, &rejected) || rejected.Code != "55000" {
		t.Fatalf("旧主写入未被数据库租约阻止 (%T)", err)
	}
	db, panelCluster = b, second
	syncNodeForTest(t, "fixture", req, 200)
	checkTraffic(t, 100, 1)
	req.TrafficID = next
	syncNodeForTest(t, "fixture", req, 200)
	checkTraffic(t, 200, 1)
}
