package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func mustOutInfo(t *testing.T, g *DeviceGroup, v6 bool) *syncOut {
	t.Helper()
	o, err := outInfo(db, g, v6)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// 在取到部分数据后中断查询，模拟数据库切换发生在同步请求的不同阶段。
func TestNodeSyncInterruptedQuery(t *testing.T) {
	u := sampleDB(t)
	pin := strings.Repeat("1", 64)
	in := syncReq{UID: "entry", TLSSPKI: pin, Advertise: "entry.test", RevPort: 1234}
	out := syncReq{UID: "primary", TLSSPKI: strings.Repeat("2", 64), Advertise: "out.test", TunnelPort: 2000}
	pinFixture(t,
		&DeviceGroup{ID: 2, Type: GroupOut, Token: "out", FailoverGroupID: 3},
		&DeviceGroup{ID: 3, Type: GroupOut, Token: "backup"},
		&Node{ID: 11, UID: in.UID, GroupID: 1},
		&Node{ID: 12, UID: out.UID, GroupID: 2},
		&Node{ID: 13, UID: "backup", GroupID: 3, LastSeen: time.Now(), Advertise: "backup.test", TunnelPort: 2001, TLSSPKI: strings.Repeat("3", 64)},
		&Rule{ID: 1, UserID: u.ID, InGroupID: 1, ListenPort: 12340, Targets: "direct.test:80"},
		&Rule{ID: 2, UserID: u.ID, InGroupID: 1, OutGroupID: 2, ListenPort: 12341, Targets: "target.test:443"},
	)
	if err := db.Model(&DeviceGroup{}).Where("id = 1").Update("config", `{"reverse_group":[2]}`).Error; err != nil {
		t.Fatal(err)
	}
	syncNodeForTest(t, "out", out, 200)
	healthy := syncNodeForTest(t, "fixture", in, 200)
	if len(healthy.Rules) != 2 || len(healthy.TLSPeers) != 2 || healthy.Rules[1].Out == nil || healthy.Rules[1].Out.Fallback == nil {
		t.Fatal("fixture must exercise direct, primary and backup paths")
	}
	var target string
	const secret = "sensitive-database-error"
	if err := db.Callback().Query().After("gorm:query").Register("test:interrupt_sync", func(tx *gorm.DB) {
		if target == "" {
			return
		}
		var stage string
		switch row := tx.Statement.Dest.(type) {
		case *DeviceGroup:
			stage = "auth"
		case *[]DeviceGroup:
			if len(*row) > 0 && (*row)[0].ID == 2 {
				stage = "primary_group"
			} else if len(*row) > 0 && (*row)[0].ID == 3 {
				stage = "backup_group"
			}
		case *Node:
			stage = "node"
		case *[]Rule:
			stage = "rules"
		case *[]User:
			stage = "user"
		case *[]Node:
			switch {
			case strings.Contains(tx.Statement.SQL.String(), "tls_spki"):
				stage = "pins"
			case strings.Contains(tx.Statement.SQL.String(), "rev_port"):
				stage = "reverse"
			case len(*row) > 0 && (*row)[0].GroupID == 2:
				stage = "primary_addresses"
			case len(*row) > 0 && (*row)[0].GroupID == 3:
				stage = "backup_addresses"
			}
		}
		if stage == target {
			target = ""
			tx.AddError(errors.New(secret))
		}
	}); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"auth", "node", "rules", "user", "primary_group", "backup_group", "primary_addresses", "backup_addresses", "pins", "reverse", "ws_auth", "ws_node"} {
		t.Run(stage, func(t *testing.T) {
			req, token, nodeID := in, "fixture", uint(11)
			if stage == "reverse" {
				req, token, nodeID = out, "out", 12
			}
			before := getLive(nodeID)
			body, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			target = strings.TrimPrefix(stage, "ws_")
			w := request(t, nil, func(c *gin.Context) {
				c.Request.Header.Set("Authorization", "Bearer "+token)
				if strings.HasPrefix(stage, "ws_") {
					c.Request.Header.Set("X-Node-UID", req.UID)
					handleNodeWS(c)
					return
				}
				handleNodeSync(c)
			}, "POST", string(body))
			if target != "" || w.Code != 503 || w.Header().Get("Retry-After") == "" {
				t.Fatalf("query not interrupted safely, stage=%s status=%d", target, w.Code)
			}
			if strings.Contains(w.Body.String(), "rules") || strings.Contains(w.Body.String(), secret) || getLive(nodeID).lastSync != before.lastSync {
				t.Fatal("a failed sync exposed partial rules, database details, or replaced the previous live state")
			}
		})
	}
	if recovered := syncNodeForTest(t, "fixture", in, 200); len(recovered.Rules) != 2 || len(recovered.TLSPeers) != 2 {
		t.Fatal("healthy retries must restore the full response")
	}
	if err := db.Delete(&Rule{}, 1).Error; err != nil {
		t.Fatal(err)
	}
	if resp := syncNodeForTest(t, "fixture", in, 200); len(resp.Rules) != 1 || resp.Rules[0].ID != 2 {
		t.Fatal("a deliberate rule deletion must take effect")
	}
	if err := db.Delete(&DeviceGroup{}, 2).Error; err != nil {
		t.Fatal(err)
	}
	if resp := syncNodeForTest(t, "fixture", in, 200); len(resp.Rules) != 0 {
		t.Fatal("an explicitly deleted group must not survive")
	}
	syncNodeForTest(t, "out", out, 401)
}

func TestNodeSyncReadsOneSnapshot(t *testing.T) {
	u := sampleDB(t)
	pinFixture(t, &Rule{ID: 1, UserID: u.ID, InGroupID: 1, ListenPort: 12340, Targets: "direct.test:80"})
	// SQLite WAL 下另一连接在规则读取和用户权限读取之间提交禁用操作。
	// 本次同步必须与首次读取同一快照，下一次应立即观察到撤销。
	var files []struct{ File string }
	if err := db.Raw("PRAGMA database_list").Scan(&files).Error; err != nil || len(files) == 0 || !filepath.IsAbs(files[0].File) {
		t.Fatal(err, files)
	}
	writer, err := openDB(files[0].File)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := writer.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	changed := false
	if err := db.Callback().Query().After("gorm:query").Register("test:change_user", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]Rule); !changed && ok {
			changed = true
			tx.AddError(writer.Model(u).Update("enabled", false).Error)
		}
	}); err != nil {
		t.Fatal(err)
	}
	req := syncReq{UID: "in"}
	if got := syncNodeForTest(t, "fixture", req, 200); !changed || len(got.Rules) != 1 {
		t.Fatal("mixed snapshots across a concurrent account update")
	}
	if got := syncNodeForTest(t, "fixture", req, 200); len(got.Rules) != 0 {
		t.Fatal("disabled account kept its routes")
	}
}

func TestRouteRecoveryOnlyRetainsRecentlyActivePaths(t *testing.T) {
	u := sampleDB(t)
	old := routeRecovery.Load()
	t.Cleanup(func() { routeRecovery.Store(old) })
	now := time.Now()
	outage := now.Add(-2 * time.Minute)
	recent, stale := outage.Add(-10*time.Second), outage.Add(-time.Minute)
	beginRouteRecovery(outage, now)
	pin := strings.Repeat("1", 64)
	pinFixture(t,
		&DeviceGroup{ID: 2, Type: GroupOut, Token: "out"},
		&Rule{ID: 2, UserID: u.ID, InGroupID: 1, OutGroupID: 2, ListenPort: 12341, Targets: "target.test:443"},
		&Node{ID: 11, UID: "entry", GroupID: 1, LastSeen: recent, TLSSPKI: pin, Advertise: "entry.test", RevPort: 1234, ReverseOverride: "[2]"},
		&Node{ID: 12, UID: "out", GroupID: 2, LastSeen: recent, TLSSPKI: pin, Advertise: "out.test", TunnelPort: 2000},
		&Node{ID: 13, UID: "old", GroupID: 2, LastSeen: stale, TLSSPKI: pin, Advertise: "old.test", TunnelPort: 2001},
	)
	if (&Node{LastSeen: recent}).online() {
		t.Fatal("recovery grace may not change monitoring status")
	}
	in := syncNodeForTest(t, "fixture", syncReq{UID: "entry", TLSSPKI: pin, RevPort: 1234, Advertise: "entry.test", LocalGroup: json.RawMessage(`{"reverse_group":[2]}`)}, 200)
	if len(in.Rules) != 1 || in.Rules[0].Out == nil || !slices.Equal(in.Rules[0].Out.Addrs, []string{"out.test:2000"}) || !in.Rules[0].Out.Reverse {
		t.Fatal("recovery must keep the recently active path only")
	}
	if err := db.Model(&Node{}).Where("id = 11").UpdateColumn("last_seen", recent).Error; err != nil {
		t.Fatal(err)
	}
	out := syncNodeForTest(t, "out", syncReq{UID: "out", TLSSPKI: pin}, 200)
	if !slices.Equal(out.Reverse, []string{"entry.test:1234"}) || out.ReversePins["entry.test:1234"] != pin {
		t.Fatal("reverse route lost its binding during recovery")
	}
	if routeAvailable(recent, 20*time.Second, now.Add(routeRecoveryGrace)) ||
		routeAvailable(now.Add(time.Second), 20*time.Second, now.Add(30*time.Second)) ||
		!routeAvailable(stale, 90*time.Second, now) {
		t.Fatal("recovery must expire, respect post-activation disconnects and preserve group drain thresholds")
	}
}

func TestNodeSyncLostLeaseBeforeReply(t *testing.T) {
	u := sampleDB(t)
	pinFixture(t, &Rule{ID: 1, UserID: u.ID, InGroupID: 1, ListenPort: 12340, Targets: "direct.test:80"})
	old := panelCluster
	t.Cleanup(func() { panelCluster = old })
	panelCluster = &panelHA{}
	valid := time.Now().Add(time.Minute)
	panelCluster.until.Store(&valid)
	if err := db.Callback().Query().After("gorm:query").Register("test:lease_expired", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]Rule); ok {
			panelCluster.until.Store(nil)
		}
	}); err != nil {
		t.Fatal(err)
	}
	syncNodeForTest(t, "fixture", syncReq{UID: "in"}, 503)
	if err := (&wsPeer{}).send(ctlMsg{T: "sync"}); !errors.Is(err, http.ErrServerClosed) {
		t.Fatal("former primary attempted to send control messages", err)
	}
}

func TestNodeSyncBatchesRuleDependencies(t *testing.T) {
	sampleDB(t)
	const n = 510
	users, groups, rules := make([]User, n), make([]DeviceGroup, n), make([]Rule, n)
	for i := range n {
		id := uint(100 + i)
		users[i] = User{ID: id, Username: fmt.Sprintf("user-%d", id), Enabled: true, GroupID: 3, SpeedLimit: int64(id), IPLimit: 10, ConnLimit: 20}
		groups[i] = DeviceGroup{ID: id, Token: fmt.Sprintf("out-%d", id), Type: GroupOut, AllowGroups: "3", Config: `{"connect_type":"static","connect_address":"out.test","connect_port":1234}`}
		rules[i] = Rule{ID: id, UserID: id, InGroupID: 1, OutGroupID: id, ListenPort: 10000 + i, Targets: "target.test:443"}
	}
	for _, rows := range []any{&users, &groups, &rules} {
		if err := db.CreateInBatches(rows, 50).Error; err != nil {
			t.Fatal(err)
		}
	}
	var userReads, groupReads int
	if err := db.Callback().Query().After("gorm:query").Register("test:count_bulk", func(tx *gorm.DB) {
		switch tx.Statement.Dest.(type) {
		case *[]User:
			userReads++
		case *[]DeviceGroup:
			groupReads++
		}
	}); err != nil {
		t.Fatal(err)
	}
	resp := syncNodeForTest(t, "fixture", syncReq{UID: "batch"}, 200)
	if len(resp.Rules) != n || userReads != 2 || groupReads != 2 {
		t.Fatalf("expected %d rules and 2 batches each, got %d rules with %d user reads and %d group reads", n, len(resp.Rules), userReads, groupReads)
	}
	for _, r := range resp.Rules {
		if r.UserID != r.ID || r.UserSpeed != int64(r.ID) || r.IPLimit != 10 || r.UserConns != 20 || r.Out == nil || r.Out.GroupID != r.ID {
			t.Fatalf("batch mixed users, limits or destinations for rule %d", r.ID)
		}
	}
}
