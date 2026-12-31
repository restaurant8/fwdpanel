package main

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"

	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	haSchema = 2 // Bump when changing the HA business schema or its write fence.
	haTTL    = 6 * time.Second
	haSafety = 3 * time.Second
)

var haName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// Each process gets a fresh owner, including restarts with the same public name.
// Election has a separate pool so a slow business query cannot starve renewals.
func openHA(dsn, id string) (*gorm.DB, *panelHA, error) {
	if !haName.MatchString(id) || !isPostgres(dsn) {
		return nil, nil, errors.New("高可用模式要求 PostgreSQL 可写库和独立的 ha-id（1 至 63 位，首位字母或数字，可含 . _ -）")
	}
	cfg, err := pgx.ParseConfig(postgresDSN(dsn))
	if err != nil {
		return nil, nil, errors.New("请检查 PostgreSQL 连接串")
	}
	cfg.ValidateConnect = pgconn.ValidateConnectTargetSessionAttrsReadWrite
	// pgx applies this limit per target. Keep time to try the next two
	// hosts within one election poll, including a silent first host.
	cfg.ConnectTimeout = 2 * time.Second
	if len(cfg.Fallbacks) > 0 {
		cfg.ConnectTimeout = 650 * time.Millisecond
	}
	owner := randHex(20)
	cfg.RuntimeParams["fwdpanel.owner"] = owner
	cfg.RuntimeParams["application_name"] = "fwdpanel-" + id
	cfg.RuntimeParams["idle_in_transaction_session_timeout"] = "6000"
	cfg.RuntimeParams["statement_timeout"] = "15000"
	pool := stdlib.OpenDB(*cfg)
	// Do not expose DSNs or bound parameters in API errors or statement logs.
	g, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.New(log.Default(), logger.Config{LogLevel: logger.Warn, ParameterizedQueries: true, IgnoreRecordNotFoundError: true, SlowThreshold: time.Second}),
	})
	if err == nil {
		err = pool.Ping()
	}
	if err != nil {
		pool.Close()
		return nil, nil, errors.New("无法连接 PostgreSQL 可写主库，请检查网络、证书及数据库权限")
	}
	elector := stdlib.OpenDB(*cfg)
	elector.SetMaxOpenConns(2)
	elector.SetConnMaxLifetime(45 * time.Second)
	elector.SetConnMaxIdleTime(15 * time.Second)
	pool.SetConnMaxLifetime(5 * time.Minute)
	pool.SetConnMaxIdleTime(time.Minute)
	return g, &panelHA{id: id, owner: owner, elector: elector}, nil
}

func haManaged(g *gorm.DB) (bool, error) {
	if g.Dialector.Name() != "postgres" {
		return false, nil
	}
	var managed bool
	err := g.Raw("SELECT to_regclass('fwdpanel_ha_lease') IS NOT NULL").Row().Scan(&managed)
	return managed, err
}

// Bootstrap is all-or-nothing. A second panel never migrates active tables,
// generates a second admin, or creates a different backup verification key.
func prepareHA(g *gorm.DB, dataDir string) (ed25519.PrivateKey, error) {
	var signer ed25519.PrivateKey
	err := g.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(174945317,1)").Error; err != nil {
			return err
		}
		managed, err := haManaged(tx)
		if err != nil {
			return err
		}
		if managed {
			var schema int
			if err = tx.Raw("SELECT schema_version FROM fwdpanel_ha_lease WHERE slot=1").Row().Scan(&schema); err != nil {
				return err
			}
			if schema == 1 {
				if err = migrateHA1(tx); err != nil {
					return err
				}
				schema = haSchema
			}
			if schema != haSchema {
				return errors.New("高可用数据库版本不匹配，请先按版本说明迁移")
			}
		} else {
			if err = checkDatabaseLayout(tx); err != nil {
				return err
			}
			if err = tx.AutoMigrate(allModels...); err != nil {
				return err
			}
			if err = ensureAdminOn(tx, dataDir, "admin", false); err != nil {
				return err
			}
		}
		signer, err = loadBackupSigner(tx)
		if err != nil {
			return err
		}
		if managed {
			return verifyHAFences(tx)
		}
		return installHAFences(tx)
	})
	return signer, err
}

// The lock is held until the business transaction commits. Heartbeats update
// only non-key columns. A takeover explicitly locks FOR UPDATE and cannot
// pass an in-flight write. The stale owner also fails on a resumed connection.
const haFenceSQL = `CREATE FUNCTION fwdpanel_ha_check() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
  PERFORM 1 FROM fwdpanel_ha_lease
    WHERE slot = 1 AND owner = current_setting('fwdpanel.owner',true)
      AND expires_at > clock_timestamp() FOR KEY SHARE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'fwdpanel writer lease unavailable' USING ERRCODE = '55000';
  END IF;
  RETURN NULL;
END
$$`

func haTables(tx *gorm.DB) ([]string, error) {
	var names []string
	for _, model := range allModels {
		st := &gorm.Statement{DB: tx}
		if err := st.Parse(model); err != nil {
			return nil, err
		}
		names = append(names, st.Schema.Table)
	}
	return names, nil
}

func installHAFences(tx *gorm.DB) error {
	for _, query := range []string{
		`CREATE TABLE fwdpanel_ha_lease (
        slot integer PRIMARY KEY CHECK(slot=1), schema_version integer NOT NULL,
        term bigint NOT NULL DEFAULT 0, leader text NOT NULL DEFAULT '', owner text NOT NULL DEFAULT '',
        elected_at timestamptz, last_beat timestamptz, expires_at timestamptz NOT NULL DEFAULT '-infinity')`,
		`CREATE TABLE fwdpanel_ha_members (
        name text PRIMARY KEY, owner text NOT NULL, version text NOT NULL, last_seen timestamptz NOT NULL)`,
		haFenceSQL,
	} {
		if err := tx.Exec(query).Error; err != nil {
			return err
		}
	}
	if err := tx.Exec("INSERT INTO fwdpanel_ha_lease(slot,schema_version) VALUES (1,?)", haSchema).Error; err != nil {
		return err
	}
	names, err := haTables(tx)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := tx.Exec("CREATE TRIGGER fwdpanel_ha_write BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON " + pgx.Identifier{name}.Sanitize() +
			" FOR EACH STATEMENT EXECUTE FUNCTION fwdpanel_ha_check()").Error; err != nil {
			return err
		}
	}
	return verifyHAFences(tx)
}

func verifyHAFences(tx *gorm.DB) error {
	names, err := haTables(tx)
	if err != nil {
		return err
	}
	var count int64
	err = tx.Raw(`SELECT count(*) FROM pg_trigger t JOIN pg_class c ON t.tgrelid=c.oid
        WHERE t.tgname='fwdpanel_ha_write' AND t.tgenabled IN ('O','A') AND pg_table_is_visible(c.oid)
        AND t.tgfoid='fwdpanel_ha_check()'::regprocedure AND c.relname IN ?`, names).Row().Scan(&count)
	if err != nil {
		return err
	}
	if count != int64(len(names)) {
		return fmt.Errorf("高可用数据库缺少写入保护，已停止启动（%d/%d）", count, len(names))
	}
	return nil
}

type haTerm struct {
	number   int64
	lastBeat sql.NullTime
	epoch    time.Time
}

var errLostLease = errors.New("主控权已失效")

// Only the database clock determines ownership. A contender cannot extend an
// expired lease on behalf of a paused leader. SKIP LOCKED avoids a wait queue.
func (h *panelHA) tick(ctx context.Context, active bool) (haTerm, error) {
	var term haTerm
	tx, err := h.elector.BeginTx(ctx, nil)
	if err != nil {
		return term, err
	}
	defer tx.Rollback()
	ttl := int(haTTL / time.Second)
	member, err := tx.ExecContext(ctx, `INSERT INTO fwdpanel_ha_members(name,owner,version,last_seen)
        VALUES($1,$2,$3,clock_timestamp()) ON CONFLICT(name) DO UPDATE SET
        owner=EXCLUDED.owner,version=EXCLUDED.version,last_seen=EXCLUDED.last_seen
        WHERE fwdpanel_ha_members.owner=$2 OR fwdpanel_ha_members.last_seen < clock_timestamp()-$4*interval '1 second'`,
		h.id, h.owner, panelVersion, ttl)
	if err != nil {
		return term, err
	}
	if n, err := member.RowsAffected(); err != nil || n != 1 {
		return term, errors.New("ha-id 已在使用或上次心跳尚未过期")
	}
	if active {
		err = tx.QueryRowContext(ctx, `UPDATE fwdpanel_ha_lease SET last_beat=clock_timestamp(),
            expires_at=clock_timestamp()+$2*interval '1 second'
            WHERE slot=1 AND schema_version=$3 AND owner=$1 AND expires_at>clock_timestamp() RETURNING term`, h.owner, ttl, haSchema).Scan(&term.number)
		if errors.Is(err, sql.ErrNoRows) {
			return haTerm{}, errLostLease
		}
	} else {
		err = tx.QueryRowContext(ctx, `WITH old AS (
            SELECT slot,last_beat FROM fwdpanel_ha_lease
            WHERE slot=1 AND schema_version=$4 AND expires_at<=clock_timestamp() FOR UPDATE SKIP LOCKED)
            UPDATE fwdpanel_ha_lease l SET owner=$1,leader=$2,term=term+1,
            elected_at=clock_timestamp(),last_beat=clock_timestamp(),expires_at=clock_timestamp()+$3*interval '1 second'
            FROM old WHERE old.slot=l.slot RETURNING l.term,old.last_beat,l.elected_at`,
			h.owner, h.id, ttl, haSchema).Scan(&term.number, &term.lastBeat, &term.epoch)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
	}
	if err != nil {
		return haTerm{}, err
	}
	if err = tx.Commit(); err != nil {
		return haTerm{}, err
	}
	return term, nil
}

func (h *panelHA) discardReadOnly(err error) {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "25006" {
		return
	}
	h.elector.SetMaxIdleConns(0)
	h.elector.SetMaxIdleConns(2)
}

// 只允许在旧副本全部停机且租约过期后升级。新增表的围栏与版本号同事务提交。
func migrateHA1(tx *gorm.DB) error {
	var inactive bool
	if err := tx.Raw(`SELECT expires_at <= clock_timestamp() AND NOT EXISTS (
 SELECT 1 FROM fwdpanel_ha_members WHERE last_seen > clock_timestamp() - interval '6 seconds')
 FROM fwdpanel_ha_lease WHERE slot=1 AND schema_version=1 FOR UPDATE`).Row().Scan(&inactive); err != nil {
		return err
	}
	if !inactive {
		return errors.New("升级高可用数据库前请停掉全部旧面板，等待租约过期后重试")
	}
	if err := tx.AutoMigrate(&TrafficArchive{}, &NodeRegistration{}); err != nil {
		return err
	}
	for _, name := range []string{"traffic_archives", "node_registrations"} {
		if err := tx.Exec("CREATE TRIGGER fwdpanel_ha_write BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON " + pgx.Identifier{name}.Sanitize() + " FOR EACH STATEMENT EXECUTE FUNCTION fwdpanel_ha_check()").Error; err != nil {
			return err
		}
	}
	m := tx.Migrator()
	for _, change := range []struct {
		model any
		field string
	}{
		{&Rule{}, "PublicOnly"}, {&Order{}, "Hidden"}, {&Order{}, "Currency"},
		{&RolloutPlan{}, "OperatorID"}, {&RolloutPlan{}, "OperatorKeyHash"},
	} {
		if !m.HasColumn(change.model, change.field) {
			if err := m.AddColumn(change.model, change.field); err != nil {
				return err
			}
		}
	}
	if err := verifyHAFences(tx); err != nil {
		return err
	}
	return tx.Exec("UPDATE fwdpanel_ha_lease SET schema_version=? WHERE slot=1", haSchema).Error
}
