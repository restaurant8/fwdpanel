package main

import (
	"crypto/rand"
	"encoding/hex"
	"log"
	"os"
	"regexp"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

// receipt 只沿原地重启传给新进程。重连不会更换 boot，也不会产生新的完成回执。
const receiptEnv = "FWDPANEL_RESTART_RECEIPT"
const serviceWindow = 30 * time.Second

var serviceID = regexp.MustCompile("^[a-f0-9]{32}$")

type serviceReport struct {
	HotBlock         string `json:"hot_block,omitempty"`
	UninstallEnabled bool   `json:"uninstall_enabled"`
	HotUpgrade       bool   `json:"hot_upgrade,omitempty"`
	Draining         int64  `json:"draining,omitempty"`
	Arch             string `json:"arch"`
	UpgradeEnabled   bool   `json:"upgrade_enabled"`
	UpgradeID        string `json:"upgrade_id,omitempty"`
	UpgradeState     string `json:"upgrade_state,omitempty"`
	UpgradeReason    string `json:"upgrade_reason,omitempty"`
	Boot             string `json:"boot"`
	UptimeSec        int64  `json:"uptime_sec"`
	Faults           int    `json:"faults"`
	Active           int64  `json:"active"`
	Generation       int64  `json:"generation"`
	RestartEnabled   bool   `json:"restart_enabled"`
	Receipt          string `json:"receipt,omitempty"`
	SyncAgeSec       int64  `json:"sync_age_sec"`
}

type serviceJob struct {
	upgrade              *upgradeTrial
	ws                   *websocket.Conn
	sid                  string
	restart, force, auto bool
	deadline             time.Time
}

type serviceState struct {
	previous       atomic.Pointer[oldGeneration]
	last           *syncResp
	auth           [32]byte
	invalidate     func()
	upgradeEnabled bool
	worker         *upgradeWorker
	upgrade        upgradeResult
	boot, receipt  string
	started        time.Time
	restartEnabled bool
	executable     string
	image          os.FileInfo
	out            *egress
	requests       chan *serviceJob
	updates        chan struct{}
	repairs        chan struct{}

	repairMu   sync.Mutex
	mu         sync.Mutex
	generation int64
	applied    time.Time
	// 每个进程只保留最近 64 个命令的结果，断开重连后重复的任务不会再次执行。
	recent  map[string]string
	order   []string
	pending string
}

func newService(in *ingress, out *egress, enable bool) *serviceState {
	var id [16]byte
	rand.Read(id[:])
	s := &serviceState{boot: hex.EncodeToString(id[:]), started: time.Now(), out: out,
		requests: make(chan *serviceJob, 1), updates: make(chan struct{}, 1), repairs: make(chan struct{}, 1),
		recent: make(map[string]string)}
	if sid := os.Getenv(receiptEnv); serviceID.MatchString(sid) {
		s.receipt = sid
	}
	os.Unsetenv(receiptEnv)
	if enable && !env.disableExec {
		s.executable, _ = os.Executable()
		if image, err := os.Stat(s.executable); err == nil && image.Mode().IsRegular() {
			s.image, s.restartEnabled = image, true
		}
	}
	in.repair, out.repair = s.repairs, s.repairs
	return s
}

func notifyService(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// 由主同步循环在成功拉取并应用配置后调用。监听重试与控制通道心跳都不推进代次。
func (s *serviceState) synced() {
	s.mu.Lock()
	s.generation++
	s.applied = time.Now()
	s.mu.Unlock()
	notifyService(s.updates)
}

func (c *control) reportService() *serviceReport {
	s := c.service
	block := c.hotBlock()
	trusted := trustedIdentitySource(c.panelURL())
	if !trusted {
		block = "无法验证面板身份，不能远程升级"
	}
	draining := s.draining()
	s.mu.Lock()
	defer s.mu.Unlock()
	return &serviceReport{
		HotUpgrade: block == "", HotBlock: block, Draining: draining,
		UninstallEnabled: c.enableUninstall && !blockSystemCommands() && trusted,
		Arch:             buildArch, UpgradeEnabled: s.upgradeEnabled && !blockSystemCommands() && trusted,
		UpgradeID: s.upgrade.ID, UpgradeState: s.upgrade.State, UpgradeReason: s.upgrade.Reason,
		Boot: s.boot, Receipt: s.receipt, RestartEnabled: s.restartEnabled && !env.disableExec && trusted,
		UptimeSec: int64(time.Since(s.started) / time.Second), SyncAgeSec: int64(time.Since(s.applied) / time.Second),
		Faults: c.in.failureCount() + s.out.failureCount(), Active: tcpConns.Load() + udpConns.Load() + draining, Generation: s.generation,
	}
}

func (c *control) sendService(ws *websocket.Conn) {
	r := c.reportService()
	if c.writeTo(ws, ctlMsg{T: "service", Service: r}) && r.UpgradeState == "verifying" {
		c.service.worker.heartbeat(r)
	}
}

func (c *control) serviceAck(j *serviceJob, result string) bool {
	m := ctlMsg{T: "service_ack", SID: j.sid, Boot: c.service.boot, D: result}
	if result == "refreshed" || result == "recovered" {
		m.Service = c.reportService()
	}
	return c.writeTo(j.ws, m)
}

func (s *serviceState) remember(sid, result string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == sid {
		s.pending = ""
	}
	if len(s.order) >= 64 {
		delete(s.recent, s.order[0])
		s.order = s.order[1:]
	}
	s.order = append(s.order, sid)
	s.recent[sid] = result
}

// 仅接受当前控制连接上、明确指向本进程的固定操作。整个任务与升级、卸载互斥。
// 不在 WS 读循环里等待同步，主循环领取后重新采集流量并发起一次全新请求。
func (c *control) queueService(m ctlMsg) {
	s := c.service
	if s == nil || !serviceID.MatchString(m.SID) {
		return
	}
	c.wmu.Lock()
	ws := c.ws
	c.wmu.Unlock()
	if ws == nil {
		return
	}
	j := &serviceJob{ws: ws, sid: m.SID, restart: m.D == "restart", force: m.Force, auto: m.Auto, deadline: time.Now().Add(serviceWindow)}
	if m.Boot != s.boot {
		c.serviceAck(j, "stale")
		return
	}
	s.mu.Lock()
	prev, pending := s.recent[m.SID], s.pending == m.SID
	s.mu.Unlock()
	if pending {
		return
	}
	if prev != "" {
		c.serviceAck(j, prev)
		return
	}
	result := ""
	switch {
	case j.auto && j.force, !j.restart && (m.D != "refresh" || j.force):
		result = "invalid"
	case j.restart && (!s.restartEnabled || env.disableExec || !trustedIdentitySource(c.panelURL())):
		result = "disabled"
	case j.restart && !j.force && (tcpConns.Load() != 0 || udpConns.Load() != 0):
		result = "active"
	case !c.maintenance.TryLock():
		result = "busy"
	case j.restart && s.previous.Load() != nil, c.uninstallInProgress():
		c.maintenance.Unlock()
		result = "busy"
	}
	if result != "" {
		s.remember(j.sid, result)
		c.serviceAck(j, result)
		return
	}
	s.mu.Lock()
	s.pending = j.sid
	s.mu.Unlock()
	s.requests <- j
}

// 成功的重启不会在旧进程返回。由新进程通过带有原任务编号的首次上报确认。
func (c *control) finishService(j *serviceJob, synced bool) {
	if j == nil {
		return
	}
	defer c.maintenance.Unlock()
	if j.upgrade != nil {
		c.finishUpgrade(j, synced)
		return
	}
	result := "failed"
	switch {
	case !time.Now().Before(j.deadline):
		result = "stale"
	case !synced:
	case !j.restart:
		result = "refreshed"
	default:
		result = c.restartService(j, syscall.Exec)
	}
	c.service.remember(j.sid, result)
	c.serviceAck(j, result)
}

// 新会话的计数与最后一次检查串行。此锁不覆盖 HTTP 同步过程。
var admissionMu sync.Mutex

// 重启只能执行启动时的同一个程序。禁止从控制消息接收程序路径、参数或环境。
func (c *control) restartService(j *serviceJob, replace func(string, []string, []string) error) string {
	s := c.service
	if !s.restartEnabled || env.disableExec {
		return "disabled"
	}
	image, err := os.Stat(s.executable)
	if err != nil || !os.SameFile(image, s.image) || image.ModTime() != s.image.ModTime() || image.Size() != s.image.Size() {
		return "failed"
	}
	// 先等待 WS 写入权，避免慢连接在排队阶段阻止新业务。与本地补绑串行，
	// 确认修复已经完成时不再重启。主循环在执行此函数时不会应用新的规则。
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.ws == nil || c.ws != j.ws || !time.Now().Before(j.deadline) {
		return "stale"
	}
	if !trustedIdentitySource(c.url) {
		return "disabled"
	}
	s.repairMu.Lock()
	defer s.repairMu.Unlock()
	if j.auto && c.in.failureCount()+s.out.failureCount() == 0 {
		return "recovered"
	}
	admissionMu.Lock()
	defer admissionMu.Unlock()
	if !j.force {
		// 同步期间刚结束的短连接也可能留下还没有上报的流量。
		if hasUnreportedTraffic() || tcpConns.Load() != 0 || udpConns.Load() != 0 {
			return "active"
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	if j.deadline.Before(deadline) {
		deadline = j.deadline
	}
	ack := ctlMsg{T: "service_ack", SID: j.sid, Boot: s.boot, D: "accepted"}
	if !c.writeLocked(j.ws, ack, deadline) || !time.Now().Before(j.deadline) {
		return "stale"
	}
	if s.worker != nil {
		s.worker.replace("restart " + j.sid)
		return "failed"
	}
	if err := replace(s.executable, os.Args, append(os.Environ(), receiptEnv+"="+j.sid)); err != nil {
		log.Printf("节点进程重启失败: %v", err)
	}
	return "failed"
}
