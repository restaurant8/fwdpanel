package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Assigned once, before starting HTTP and background workers. nil = standalone.
var panelCluster *panelHA

type panelHA struct {
	id, owner string
	elector   *sql.DB
	until     atomic.Pointer[time.Time]
	observed  atomic.Pointer[time.Time]
	uncertain atomic.Bool
}

func fresh(deadline *atomic.Pointer[time.Time]) bool {
	t := deadline.Load()
	return t != nil && time.Now().Before(*t)
}

func (h *panelHA) ready() bool {
	return h == nil || !h.uncertain.Load() && fresh(&h.until)
}

func (h *panelHA) run(startWorkers func()) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	active, healthy := false, true
	for {
		start := time.Now()
		if active && !fresh(&h.until) {
			break
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2100*time.Millisecond)
		term, err := h.tick(ctx, active)
		if err != nil {
			h.discardReadOnly(err)
		}
		cancel()
		// Never publish a delayed success after the local safety window.
		deadline := start.Add(haSafety)
		if active && (!fresh(&h.until) || errors.Is(err, errLostLease)) {
			break
		}
		if err != nil || !time.Now().Before(deadline) {
			h.uncertain.Store(true)
			if healthy {
				log.Printf("面板 %s 无法确认主控权，请核对数据库连接和 ha-id 是否重复", h.id)
			}
			healthy = false
			h.observed.Store(nil)
		} else {
			healthy = true
			h.uncertain.Store(false)
			if term.number == 0 {
				// 备用只由选举循环刷新一次。外部探测使用已发布的只读快照，无法挤占接管锁。
				ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
				refreshErr := refreshNodeAddress(ctx)
				cancel()
				if refreshErr == nil {
					h.observed.Store(&deadline)
				} else {
					h.observed.Store(nil)
				}
			}
			if term.number > 0 {
				if !active {
					addressWrite.Lock()
					ctx, cancel := context.WithDeadline(context.Background(), deadline)
					err = refreshNodeAddress(ctx)
					if err == nil {
						err = loadTakeoverMode(ctx)
					}
					cancel()
					if err == nil && time.Now().Before(deadline) {
						now := time.Now()
						if term.lastBeat.Valid {
							beginRouteRecovery(now.Add(term.lastBeat.Time.Sub(term.epoch)), now)
						}
						h.until.Store(&deadline)
						active = true
					}
					addressWrite.Unlock()
					if !active {
						break
					}
					log.Printf("面板 %s 已接管，任期 %d", h.id, term.number)
					startWorkers()
				} else {
					h.until.Store(&deadline)
				}
			}
		}
		<-tick.C
	}
	// An expired process must not reuse its worker goroutines, websocket hub,
	// or cached policies for a new term. systemd / the container restarts it.
	h.until.Store(nil)
	log.Printf("面板 %s 无法续任，停止控制服务，等待进程管理器重启", h.id)
	os.Exit(1)
}

func standbyProbe(c *gin.Context) bool {
	switch c.FullPath() {
	case "/api/v1/node/check-backup":
		return c.Request.Method == http.MethodPost
	case "/api/v1/node/ws":
		return c.Request.Method == http.MethodGet && c.GetHeader("X-Node-Check-UID") != "" && c.GetHeader("X-Node-UID") == ""
	}
	return false
}

func (h *panelHA) gate(c *gin.Context) {
	switch c.FullPath() {
	case "/livez", "/readyz":
		c.Header("Cache-Control", "no-store")
		required := c.GetHeader("X-Fwdpanel-HA") == "required"
		if c.FullPath() == "/livez" || h.ready() && (!required || h != nil) {
			c.AbortWithStatus(http.StatusOK)
			return
		}
	default:
		if h.ready() {
			c.Next()
			return
		}
		// An inactive replica can prove its identity and test WSS, but may
		// never register a control connection or send a configuration.
		if standbyProbe(c) && h.until.Load() == nil && fresh(&h.observed) {
			c.Next()
			return
		}
	}
	c.Header("Retry-After", "2")
	c.Header("Cache-Control", "no-store")
	fail(c, http.StatusServiceUnavailable, "面板正在切换，请稍后重试")
}

type haMember struct {
	ID       string    `json:"id"`
	Version  string    `json:"version"`
	LastSeen time.Time `json:"last_seen"`
	Alive    bool      `json:"alive"`
}

// This is what the current database exposes to the application role. A
// managed cluster may hide its replicas. Never equate a row count with a
// configured failover policy or a zero data-loss guarantee.
type haReplication struct {
	Visible   bool `json:"visible"`
	Streaming int  `json:"streaming"`
	Sync      int  `json:"sync"`
}

func replicationStatus(g *gorm.DB) haReplication {
	var stats haReplication
	if g.Raw(`SELECT count(*)=count(state) AND count(*)=count(sync_state) AS visible,
        count(*) FILTER (WHERE state='streaming') AS streaming,
        count(*) FILTER (WHERE state='streaming' AND sync_state IN ('sync','quorum')) AS sync
        FROM pg_catalog.pg_stat_replication`).Scan(&stats).Error != nil {
		return haReplication{}
	}
	return stats
}

func handleAdminHA(c *gin.Context) {
	h := panelCluster
	c.Header("Cache-Control", "no-store")
	if h == nil {
		c.JSON(200, gin.H{"enabled": false})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	var row struct {
		Leader    string
		Term      int64
		ElectedAt time.Time
	}
	var members []haMember
	g := db.WithContext(ctx)
	ttl := int(haTTL / time.Second)
	if g.Raw(`SELECT leader,term,elected_at FROM fwdpanel_ha_lease
          WHERE slot=1 AND owner=? AND expires_at>clock_timestamp()`, h.owner).Scan(&row).Error != nil ||
		row.Term == 0 ||
		g.Raw(`SELECT name AS id,version,last_seen,last_seen>clock_timestamp()-?*interval '1 second' AS alive
            FROM fwdpanel_ha_members WHERE last_seen>clock_timestamp()-interval '24 hours'
            ORDER BY name`, ttl).Scan(&members).Error != nil {
		fail(c, 503, "无法确认面板主备状态")
		return
	}
	c.JSON(200, gin.H{
		"enabled": true, "leader": row.Leader, "term": row.Term, "elected_at": row.ElectedAt,
		"members": members, "lease_seconds": ttl, "replication": replicationStatus(g),
	})
}
