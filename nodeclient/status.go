package main

import (
	"math"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// 区分真实零值、初次采样和系统不支持的指标。
type availableMetrics struct {
	CPU     bool `json:"cpu"`
	Network bool `json:"network"`
	Memory  bool `json:"memory"`
}

// sysStatus 是随每次同步上报给面板的探针数据。
type sysStatus struct {
	PanelSyncMS float64          `json:"panel_sync_ms,omitempty"` // 上一次完整同步耗时，包含代理和面板处理
	Available   availableMetrics `json:"available"`
	OS          string           `json:"os"`
	Platform    string           `json:"platform,omitempty"`
	CPUModel    string           `json:"cpu_model,omitempty"`
	CPUs        int              `json:"cpus"`
	CPU         float64          `json:"cpu"` // 使用率 0-100
	Load        *float64         `json:"load,omitempty"`
	Load5       *float64         `json:"load5,omitempty"`
	Load15      *float64         `json:"load15,omitempty"`
	Processes   int              `json:"process_count,omitempty"`
	SwapUsed    *uint64          `json:"swap_used,omitempty"`
	SwapTotal   uint64           `json:"swap_total,omitempty"`
	BootTime    int64            `json:"boot_time,omitempty"` // Unix 秒
	MemUsed     uint64           `json:"mem_used"`
	MemTotal    uint64           `json:"mem_total"`
	DiskUsed    uint64           `json:"disk_used"`
	DiskTotal   uint64           `json:"disk_total"`
	NetRx       uint64           `json:"net_rx"` // 字节/秒
	NetTx       uint64           `json:"net_tx"`
	NetRxTot    uint64           `json:"net_rx_total"` // 开机以来累计字节
	NetTxTot    uint64           `json:"net_tx_total"`
	Uptime      int64            `json:"uptime"` // 秒
}

// sampler 记住上一次采样，用来算 CPU 使用率和网速这类"两次之差"的指标。
type sampler struct {
	at                 time.Time
	busy, total        uint64
	rx, tx             uint64
	netValid           bool
	platform, cpuModel string
	processes          int
	processesAt        time.Time
}

// 保留旧版的一分钟负载字段，缺测时省略，避免把零负载当成缺测。
func (st *sysStatus) parseLoads(text string) {
	fields := strings.Fields(text)
	var loads [3]*float64
	for i := range loads {
		if i >= len(fields) {
			break
		}
		v, err := strconv.ParseFloat(fields[i], 64)
		if err == nil && v >= 0 && !math.IsInf(v, 0) {
			loads[i] = &v
		}
	}
	st.Load, st.Load5, st.Load15 = loads[0], loads[1], loads[2]
}

func (s *sampler) collect() sysStatus {
	st := sysStatus{OS: runtime.GOOS + "/" + runtime.GOARCH, CPUs: runtime.NumCPU()}
	s.readSystem(&st)
	st.Available.Memory = st.MemTotal > 0 && st.MemUsed <= st.MemTotal
	st.DiskUsed, st.DiskTotal = readDisk()

	now := time.Now()
	busy, total := st.readCPUTimes()
	rx, tx, ok := readNet()
	st.NetRxTot, st.NetTxTot = rx, tx
	if !s.at.IsZero() {
		if s.total != 0 && total > s.total && busy >= s.busy && busy-s.busy <= total-s.total {
			st.Available.CPU = true
			st.CPU = float64(busy-s.busy) / float64(total-s.total) * 100
		}
		if sec := now.Sub(s.at).Seconds(); ok && s.netValid && sec > 0 && rx >= s.rx && tx >= s.tx {
			st.Available.Network = true
			st.NetRx = uint64(float64(rx-s.rx) / sec)
			st.NetTx = uint64(float64(tx-s.tx) / sec)
		}
	}
	if runtime.GOOS == "darwin" {
		st.CPU, st.Available.CPU = darwinCPU()
	}
	s.at, s.busy, s.total, s.rx, s.tx, s.netValid = now, busy, total, rx, tx, ok
	return st
}
