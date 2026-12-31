package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

func maintenanceDB(t *testing.T, name string) *gorm.DB {
	t.Helper()
	conn, err := openDB(name)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := conn.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { handle.Close() })
	if err := conn.AutoMigrate(allModels...); err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestMigrateAdminOnlyOnce(t *testing.T) {
	dir := t.TempDir()
	db = maintenanceDB(t, filepath.Join(dir, "admin.db"))
	t.Setenv("PANEL_ADMIN_PASSWORD", "only-test-1")
	if err := ensureAdmin(dir, "two words", true); err == nil {
		t.Fatal("invalid username")
	}
	if err := ensureAdmin(dir, "first-admin", true); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANEL_ADMIN_PASSWORD", "only-test-2")
	if err := ensureAdmin(dir, "replacement", true); err != nil {
		t.Fatal(err)
	}
	var users []User
	if err := db.Find(&users).Error; err != nil || len(users) != 1 {
		t.Fatal("expected exactly one admin", err)
	}
	u := users[0]
	if u.Username != "first-admin" || !u.Admin || !u.Enabled || u.GroupID != 1 || u.MaxRules != 999 || u.TrafficLimit != 1073741822926258200 || bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte("only-test-1")) != nil {
		t.Fatal("unexpected new defaults or password change")
	}
	var group UserGroup
	if db.First(&group, u.GroupID).Error != nil || group.Name != "普通用户" {
		t.Fatal("missing default group")
	}
	if _, err := os.Stat(filepath.Join(dir, "admin-password.txt")); !os.IsNotExist(err) {
		t.Fatal("should not persist environment password")
	}
}

func TestResetRevokesSessionsAtomically(t *testing.T) {
	u := sampleDB(t)
	if err := db.Create(&Session{Token: "fixture", UserID: u.ID, ExpireAt: time.Now().Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	if e := db.Exec("CREATE TRIGGER reject_revoke BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT,'test failure'); END").Error; e != nil {
		t.Fatal(e)
	}
	if pw, e := cliResetPassword(u.Username); e == nil || pw != "" {
		t.Fatal("unexpected password returned on failure")
	}
	var check User
	if db.First(&check, u.ID).Error != nil || check.PasswordHash != u.PasswordHash {
		t.Fatal("partial password change")
	}
	if e := db.Exec("DROP TRIGGER reject_revoke").Error; e != nil {
		t.Fatal(e)
	}
	pw, err := cliResetPassword(u.Username)
	var count int64
	if err != nil || db.Model(&Session{}).Count(&count).Error != nil || count != 0 || db.First(&check, u.ID).Error != nil || bcrypt.CompareHashAndPassword([]byte(check.PasswordHash), []byte(pw)) != nil {
		t.Fatal("password or session still valid", err)
	}
}

func TestCopyDatabaseIsolation(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.db"), filepath.Join(dir, "dst.db")
	db = maintenanceDB(t, src)
	to := maintenanceDB(t, dst)
	if e := db.Create(&User{Username: "new-data"}).Error; e != nil {
		t.Fatal(e)
	}
	if e := db.Create(&DeviceGroup{Name: "new-group", Type: "in", Token: "fixture"}).Error; e != nil {
		t.Fatal(e)
	}
	for _, obj := range []any{&User{Username: "old-data"}, &Session{Token: "oldsession", UserID: 1}, &NodeUninstall{NodeID: 1, TokenHash: "stale"}} {
		if e := to.Create(obj).Error; e != nil {
			t.Fatal(e)
		}
	}
	if err := cliCopyDatabase(src, "sqlite3://"+src); err == nil {
		t.Fatal("same file allowed")
	}
	link := filepath.Join(dir, "alias.db")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	if !sameDatabase(src, link) {
		t.Fatal("link to source treated as separate database")
	}
	if err := to.Exec("CREATE TRIGGER fail_copy BEFORE INSERT ON device_groups BEGIN SELECT RAISE(ABORT,'test failure'); END").Error; err != nil {
		t.Fatal(err)
	}
	if err := cliCopyDatabase(src, dst); err == nil || !strings.Contains(err.Error(), "test failure") {
		t.Fatal("expected transaction failure", err)
	}
	var user User
	if to.First(&user).Error != nil || user.Username != "old-data" {
		t.Fatal("copy did not roll back")
	}
	if e := to.Exec("DROP TRIGGER fail_copy").Error; e != nil {
		t.Fatal(e)
	}
	if err := cliCopyDatabase(src, dst); err != nil {
		t.Fatal(err)
	}
	if to.First(&user).Error != nil || user.Username != "new-data" {
		t.Fatal("copy unfinished")
	}
	for _, obj := range []any{&Session{}, &NodeUninstall{}} {
		var n int64
		if err := to.Model(obj).Count(&n).Error; err != nil || n != 0 {
			t.Fatal("stale state survived", err)
		}
	}
}

func TestRefuseForeignSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "separate.db")
	conn, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	h, _ := conn.DB()
	defer h.Close()
	for _, sql := range []string{"create table users (id integer primary key, password text)", "create table kvs (key text primary key)", "create table forward_rules (id integer primary key)"} {
		if err := conn.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	if checkDatabaseLayout(conn) == nil {
		t.Fatal("foreign schema accepted")
	}
	if conn.Migrator().HasColumn("users", "password_hash") {
		t.Fatal("schema was modified")
	}
}
