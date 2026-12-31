package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var allModels = []any{&User{}, &UserGroup{}, &DeviceGroup{}, &Node{}, &Rule{}, &RuleGroup{}, &KV{},
	&GroupTrafficDaily{}, &Session{}, &TrafficDaily{}, &TrafficReceipt{}, &TrafficArchive{}, &NodeRegistration{}, &Order{}, &NodeUninstall{}, &HistoryStream{}, &HistoryPoint{}, &Incident{}, &ScheduleDecision{}, &OperationState{}, &OperationEvent{}, &QualityReport{}, &ServicePolicy{}, &ServiceJob{}, &RolloutPlan{}, &RolloutItem{}}

// openDB 按连接串打开数据库：
//
//	panel.db 或 sqlite3://panel.db                                   SQLite（默认）
//	mysql://用户:密码@tcp(127.0.0.1:3306)/库名?charset=utf8mb4&parseTime=true
//	postgres://host=localhost user=x password=x dbname=x port=5432 sslmode=disable
func openDB(dsn string) (*gorm.DB, error) {
	sqlLog := logger.New(log.Default(), logger.Config{
		LogLevel: logger.Warn, IgnoreRecordNotFoundError: true, SlowThreshold: time.Second, ParameterizedQueries: true,
	})
	if !isSQLite(dsn) {
		var driver gorm.Dialector
		if strings.HasPrefix(dsn, "mysql://") {
			driver = mysql.Open(strings.TrimPrefix(dsn, "mysql://"))
		} else {
			driver = postgres.Open(postgresDSN(dsn))
		}
		// Malformed connection strings can be included verbatim in both
		// GORM's initialization log and the error returned by the driver.
		d, err := gorm.Open(driver, &gorm.Config{Logger: logger.Discard})
		if err != nil {
			return nil, fmt.Errorf("无法连接 %s，请检查连接串、网络、证书及数据库权限", driver.Name())
		}
		pool, err := d.DB()
		if err != nil {
			return nil, err
		}
		pool.SetConnMaxLifetime(30 * time.Minute)
		pool.SetConnMaxIdleTime(5 * time.Minute)
		d.Logger = sqlLog
		return d, nil
	}
	cfg := &gorm.Config{Logger: sqlLog}
	path := sqlitePath(dsn)
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	d, err := gorm.Open(sqlite.Open(path+sep+"_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"), cfg)
	if err == nil {
		if sqlDB, e := d.DB(); e == nil {
			sqlDB.SetMaxOpenConns(1)
		}
	}
	return d, err
}

func isPostgres(dsn string) bool {
	return strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://")
}

func postgresDSN(dsn string) string {
	if strings.HasPrefix(dsn, "postgresql://") {
		dsn = "postgres://" + strings.TrimPrefix(dsn, "postgresql://")
	}
	rest := strings.TrimPrefix(dsn, "postgres://")
	if strings.HasPrefix(rest, "host=") || strings.Contains(rest, " host=") {
		return rest
	}
	return dsn
}

func sqlitePath(dsn string) string { return strings.TrimPrefix(dsn, "sqlite3://") }
func isSQLite(dsn string) bool {
	return !strings.HasPrefix(dsn, "mysql://") && !isPostgres(dsn)
}

// ---------- 命令行工具 ----------

func cliRenameUser(oldName, newName string) error {
	if oldName == newName || !usernameRe.MatchString(newName) {
		return fmt.Errorf("请输入有效的新用户名")
	}
	return db.Transaction(func(tx *gorm.DB) error {
		var u User
		if err := tx.Where("username=?", oldName).First(&u).Error; err != nil {
			return err
		}
		if err := tx.Model(&u).Updates(map[string]any{"username": newName, "api_key": "", "tg_bind_code": ""}).Error; err != nil {
			return err
		}
		return tx.Where("user_id=?", u.ID).Delete(&Session{}).Error
	})
}

// 密码和会话在同一事务中变更，只在成功提交后输出新密码。
func cliResetPassword(username string) (string, error) {
	pw := randHex(12)
	err := db.Transaction(func(tx *gorm.DB) error {
		var user User
		err := tx.Where("username = ?", username).First(&user).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("用户 %s 不存在", username)
		}
		if err != nil {
			return err
		}
		return replacePassword(tx, user.ID, hashPassword(pw))
	})
	if err != nil {
		return "", err
	}
	return pw, nil
}

// 命令行清理永不删除用户。清理过期账号仅在管理页单独确认。
func cliClean(kind int, preview bool) (int64, error) {
	var q *gorm.DB
	switch kind {
	case 1:
		q = invalidRules(db)
	case 2:
		q = db.Model(&Node{}).Where("panel_weight <> ?", 0)
	default:
		return 0, fmt.Errorf("-clean 的取值为 1 清理失效规则，2 清理面板权重")
	}
	if preview {
		var n int64
		err := q.Count(&n).Error
		return n, err
	}
	if kind == 2 {
		q = q.Update("panel_weight", 0)
	} else {
		ids, e := cleanRules(db)
		return int64(len(ids)), e
	}
	return q.RowsAffected, q.Error
}

// 同名表可能属于别的程序。官方测试库的 users、forward_rules 与本项目不兼容。
func checkDatabaseLayout(conn *gorm.DB) error {
	m := conn.Migrator()
	if m.HasTable("forward_rules") && m.HasTable("kvs") && m.HasTable("users") && m.HasColumn("users", "password") {
		return fmt.Errorf("检测到其他面板的数据库结构，请给 fwdpanel 指定独立数据库。已取消迁移")
	}
	return nil
}

func sameDatabase(src, dst string) bool {
	if src == dst || (isPostgres(src) && isPostgres(dst) && postgresDSN(src) == postgresDSN(dst)) {
		return true
	}
	if !isSQLite(src) || !isSQLite(dst) {
		return false
	}
	abs := func(dsn string) string {
		p, _, _ := strings.Cut(strings.TrimPrefix(sqlitePath(dsn), "file:"), "?")
		a, err := filepath.Abs(p)
		if err != nil {
			return p
		}
		return a
	}
	a, b := abs(src), abs(dst)
	if a == b {
		return true
	}
	f1, err1 := os.Stat(a)
	f2, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(f1, f2)
}

func copyTable[T any](src, dst *gorm.DB) error {
	var rows []T
	if err := src.Find(&rows).Error; err != nil {
		return err
	}
	if err := dst.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(new(T)).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	return dst.CreateInBatches(rows, 200).Error
}

// 监控表按主键分批复制，避免将长期采样一次性载入内存。
func copyMonitorTable[T any](src, dst *gorm.DB) error {
	if err := dst.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(new(T)).Error; err != nil {
		return err
	}
	var batch []T
	return src.FindInBatches(&batch, 200, func(_ *gorm.DB, _ int) error {
		return dst.CreateInBatches(&batch, 100).Error
	}).Error
}

// 同名业务表在一个目标事务中覆盖。登录会话和挂起的卸载操作不能跨实例沿用。
func cliCopyDatabase(source, dsn string) error {
	if sameDatabase(source, dsn) {
		return errors.New("源数据库和目标数据库相同，已取消复制")
	}
	dst, err := openDB(dsn)
	if err != nil {
		return fmt.Errorf("打开目标数据库失败: %w", err)
	}
	sqlDB, err := dst.DB()
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	if managed, e := haManaged(dst); e != nil || managed {
		return errors.New("无法确认目标库为独立数据库，禁止向高可用集群覆盖数据")
	}
	if err := checkDatabaseLayout(dst); err != nil {
		return err
	}
	if err := dst.AutoMigrate(allModels...); err != nil {
		return fmt.Errorf("在目标数据库建表失败: %w", err)
	}
	steps := []struct {
		name string
		run  func(*gorm.DB, *gorm.DB) error
	}{
		{"用户", copyTable[User]}, {"用户组", copyTable[UserGroup]}, {"设备组", copyTable[DeviceGroup]},
		{"节点", copyTable[Node]}, {"规则", copyTable[Rule]}, {"规则分组", copyTable[RuleGroup]},
		{"设置", copyTable[KV]}, {"订单", copyTable[Order]}, {"设备组流量", copyTable[GroupTrafficDaily]}, {"用户流量", copyTable[TrafficDaily]},
		{"监控序列", copyMonitorTable[HistoryStream]}, {"监控历史", copyMonitorTable[HistoryPoint]}, {"故障事件", copyMonitorTable[Incident]}, {"调度决策", copyMonitorTable[ScheduleDecision]},
		{"运维状态", copyMonitorTable[OperationState]}, {"运维动作", copyMonitorTable[OperationEvent]}, {"质量日报", copyMonitorTable[QualityReport]},
		{"节点自愈策略", copyMonitorTable[ServicePolicy]}, {"节点运维任务", copyMonitorTable[ServiceJob]},
		{"节点批次计划", copyMonitorTable[RolloutPlan]}, {"批次节点明细", copyMonitorTable[RolloutItem]},
		{"流量回执", copyTable[TrafficReceipt]}, {"流量归属", copyTable[TrafficArchive]}, {"登记状态", copyTable[NodeRegistration]},
	}
	err = db.Transaction(func(src *gorm.DB) error {
		return dst.Transaction(func(tx *gorm.DB) error {
			for _, task := range steps {
				if err := task.run(src, tx); err != nil {
					return fmt.Errorf("复制「%s」失败: %w", task.name, err)
				}
			}
			// 两个实例不能各自把同一批未执行的任务下发一次。
			now := time.Now().Unix()
			if err := tx.Model(&RolloutPlan{}).Where("state = ?", "running").Updates(map[string]any{"state": "paused", "paused_at": now, "updated_at": now, "message": "数据库迁移后已暂停，请核对节点状态并手动继续"}).Error; err != nil {
				return err
			}
			for _, stale := range []any{&Session{}, &NodeUninstall{}} {
				if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(stale).Error; err != nil {
					return err
				}
			}
			return copyIdentityLimits(src, tx)
		})
	})
	if err != nil {
		return err
	}
	fmt.Println("复制完成。目标库原有会话与卸载任务已清除，运行中的批量计划已暂停，用户需要重新登录。")
	return nil
}

// 普通删除保留自增序列。只复制存活行到空库则可能复用已删除账号、规则和节点的编号，
// 让新记录继承旧订单、流量或运维任务。迁移时按源库序列与历史引用中更大者预留。
// 这里的表名与列名仅来自静态清单。
func copyIdentityLimits(src, dst *gorm.DB) error {
	ids := []struct {
		table   string
		history []string
	}{
		{"users", []string{"orders.user_id", "traffic_dailies.user_id", "traffic_archives.user_id", "rollout_plans.operator_id"}},
		{"rules", []string{"traffic_archives.rule_id"}},
		{"device_groups", []string{"group_traffic_dailies.group_id", "traffic_archives.group_id", "traffic_receipts.group_id"}},
		{"nodes", []string{"history_streams.source_id", "history_streams.target_id", "service_jobs.node_id", "rollout_items.node_id"}},
		{"user_groups", nil}, {"rule_groups", nil},
	}
	for _, id := range ids {
		var floor int64
		var query string
		switch src.Dialector.Name() {
		case "sqlite":
			query = "SELECT COALESCE(MAX(seq),0) FROM sqlite_sequence WHERE name = ?"
		case "postgres":
			query = "SELECT COALESCE(pg_sequence_last_value(pg_get_serial_sequence(?, 'id')::regclass),0)"
		case "mysql":
			query = "SELECT COALESCE(MAX(t.AUTO_INCREMENT),1)-1 FROM information_schema.tables t WHERE t.table_schema=DATABASE() AND t.table_name=?"
		default:
			return errors.New("无法识别源库的自增序列")
		}
		if err := src.Raw(query, id.table).Scan(&floor).Error; err != nil {
			return fmt.Errorf("读取 %s 的自增序列失败: %w", id.table, err)
		}
		for _, ref := range id.history {
			table, column, _ := strings.Cut(ref, ".")
			var high int64
			if err := dst.Table(table).Select("COALESCE(MAX(" + column + "),0)").Scan(&high).Error; err != nil {
				return err
			}
			floor = max(floor, high)
		}
		if err := reserveCopiedIDs(dst, id.table, floor); err != nil {
			return fmt.Errorf("保留 %s 的历史编号失败: %w", id.table, err)
		}
	}
	if dst.Dialector.Name() == "postgres" {
		for _, table := range []string{"orders", "history_streams", "history_points", "incidents", "schedule_decisions", "operation_states", "operation_events", "quality_reports", "service_jobs", "rollout_plans", "rollout_items"} {
			if err := reserveCopiedIDs(dst, table, 0); err != nil {
				return err
			}
		}
	}
	return nil
}

func reserveCopiedIDs(tx *gorm.DB, table string, floor int64) error {
	var current int64
	if err := tx.Table(table).Select("COALESCE(MAX(id),0)").Scan(&current).Error; err != nil {
		return err
	}
	if tx.Dialector.Name() == "postgres" {
		// 显式插入主键不会推进 PostgreSQL 的序列。setval 不随事务回滚，只向前调整。
		if floor = max(current, floor); floor == 0 {
			return nil
		}
		return tx.Exec("SELECT setval(s, GREATEST(COALESCE(pg_sequence_last_value(s),0), ?::bigint), true) FROM (SELECT pg_get_serial_sequence(?,'id')::regclass AS s) seq", floor, table).Error
	}
	if floor <= current {
		return nil
	}
	switch tx.Dialector.Name() {
	case "sqlite":
		if err := tx.Exec("UPDATE sqlite_sequence SET seq=? WHERE name=? AND seq<?", floor, table, floor).Error; err != nil {
			return err
		}
		return tx.Exec("INSERT INTO sqlite_sequence(name,seq) SELECT ?,? WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name=?)", table, floor, table).Error
	case "mysql":
		// ALTER TABLE 会隐式提交。只在同一迁移事务内占用空闲主键再释放，避免部分提交。
		if err := tx.Exec("INSERT INTO "+table+" (id) VALUES (?)", floor).Error; err != nil {
			return err
		}
		return tx.Exec("DELETE FROM "+table+" WHERE id=?", floor).Error
	default:
		return errors.New("无法识别目标库的自增序列")
	}
}

// ---------- 频率限制 ----------

// rateLimiter 是固定窗口计数：每个 key 在 window 内最多 limit 次。
type rateLimiter struct {
	limit  int
	window time.Duration
	mu     sync.Mutex
	m      map[string]*rateSlot
}

type rateSlot struct {
	start time.Time
	n     int
}

// parseRate 解析 "次数/秒数"，例如 "5/5"；空串或 "0" 表示不限制。
func parseRate(s string) *rateLimiter {
	a, b, ok := strings.Cut(s, "/")
	limit, err1 := strconv.Atoi(strings.TrimSpace(a))
	secs, err2 := strconv.Atoi(strings.TrimSpace(b))
	if !ok || err1 != nil || err2 != nil || limit <= 0 || secs <= 0 {
		return nil
	}
	rl := &rateLimiter{limit: limit, window: time.Duration(secs) * time.Second, m: map[string]*rateSlot{}}
	go func() {
		for range time.Tick(time.Minute) {
			rl.mu.Lock()
			for k, s := range rl.m {
				if time.Since(s.start) > rl.window {
					delete(rl.m, k)
				}
			}
			rl.mu.Unlock()
		}
	}()
	return rl
}

func (rl *rateLimiter) allow(key string) bool {
	if rl == nil {
		return true
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	s := rl.m[key]
	if s == nil || time.Since(s.start) > rl.window {
		rl.m[key] = &rateSlot{start: time.Now(), n: 1}
		return true
	}
	s.n++
	return s.n <= rl.limit
}

var loginLimiter, userLimiter *rateLimiter

// limitByIP 用在登录、注册这类不需要登录的接口上。
func limitByIP(c *gin.Context) {
	if !loginLimiter.allow(c.ClientIP()) {
		fail(c, 429, "操作太频繁，请稍后再试")
		return
	}
	c.Next()
}

// limitByUser 用在登录后的接口上（默认不限制）。
func limitByUser(c *gin.Context) {
	if u, ok := c.Get("user"); ok && !userLimiter.allow(strconv.Itoa(int(u.(*User).ID))) {
		fail(c, 429, "操作太频繁，请稍后再试")
		return
	}
	c.Next()
}

// 只清理直接引用已经不存在的设备组。查询出错时回滚，不能把查库失败解释为授权被删。
func invalidRules(tx *gorm.DB) *gorm.DB {
	groups := tx.Model(&DeviceGroup{}).Select("id")
	return tx.Model(&Rule{}).Where("in_group_id NOT IN (?) OR (out_group_id <> 0 AND out_group_id NOT IN (?))", groups, groups)
}

func cleanRules(conn *gorm.DB) ([]uint, error) {
	var ids []uint
	err := conn.Transaction(func(tx *gorm.DB) error {
		var rules []Rule
		if err := lockRow(invalidRules(tx)).Find(&rules).Error; err != nil {
			return err
		}
		if len(rules) == 0 {
			return nil
		}
		if err := archiveTraffic(tx, rules); err != nil {
			return err
		}
		for _, r := range rules {
			ids = append(ids, r.ID)
		}
		for chunk := range slices.Chunk(ids, 500) {
			if err := tx.Where("id IN ?", chunk).Delete(&Rule{}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

func (rl *rateLimiter) blocked(key string) bool {
	if rl == nil {
		return false
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	s := rl.m[key]
	return s != nil && time.Since(s.start) <= rl.window && s.n >= rl.limit
}
