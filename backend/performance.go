package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// 独立于 site 的整份 JSON，避免旧版设置页面覆盖模式。通用 KV 接口不开放此键。
const performanceKey = "panel_performance"

type performanceSetting struct {
	Mode string `json:"mode"`
}

func (p performanceSetting) valid() bool {
	return p.Mode == "performance" || p.Mode == "light"
}

var performance struct {
	mu         sync.Mutex // 串行化持久化和应用，避免较早的请求覆盖后一次保存
	light      atomic.Bool
	previousGC int
	adjustedGC bool
}

func lightMode() bool { return performance.light.Load() }

// 调用方持有 performance.mu。运行模式只影响面板，不通知节点重新同步配置。
func applyPerformanceMode(light bool) {
	if lightMode() == light {
		return
	}
	if light {
		// 尊重部署时的 GC 设置。避免强制 GC、限制整个进程的并行度或给大站点
		// 设置固定的内存上限，以免影响心跳、调度与主备续租。
		if _, explicit := os.LookupEnv("GOGC"); !explicit {
			performance.previousGC = debug.SetGCPercent(60)
			performance.adjustedGC = true
		}
	} else if performance.adjustedGC {
		debug.SetGCPercent(performance.previousGC)
		performance.adjustedGC = false
	}
	performance.light.Store(light)
	wakeMaintenance()
}

func restorePerformanceMode() {
	performance.mu.Lock()
	defer performance.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var row KV
	err := db.WithContext(ctx).Where(&KV{Key: performanceKey}).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		applyPerformanceMode(false)
		return
	}
	var p performanceSetting
	if err != nil || json.Unmarshal([]byte(row.Value), &p) != nil || !p.valid() {
		log.Print("无法读取面板运行模式，继续使用当前策略")
		return
	}
	applyPerformanceMode(p.Mode == "light")
}

func handlePerformanceMode(c *gin.Context) {
	p := performanceSetting{Mode: "performance"}
	if lightMode() {
		p.Mode = "light"
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, p)
}

func handleSetPerformanceMode(c *gin.Context) {
	var p performanceSetting
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1024))
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil || !p.valid() || dec.Decode(new(any)) != io.EOF {
		fail(c, http.StatusBadRequest, "请选择轻量模式或高性能模式")
		return
	}
	data, _ := json.Marshal(p)
	performance.mu.Lock()
	err := db.WithContext(c.Request.Context()).Save(&KV{Key: performanceKey, Value: string(data)}).Error
	if err == nil {
		applyPerformanceMode(p.Mode == "light")
	}
	performance.mu.Unlock()
	if err != nil {
		fail(c, http.StatusServiceUnavailable, "运行模式保存失败，请稍后重试")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, p)
}

func loadTakeoverMode(ctx context.Context) error {
	p := performanceSetting{Mode: "performance"}
	err := readKV(db.WithContext(ctx), performanceKey, &p)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if !p.valid() {
		return errors.New("运行模式无效")
	}
	performance.mu.Lock()
	applyPerformanceMode(p.Mode == "light")
	performance.mu.Unlock()
	return nil
}
