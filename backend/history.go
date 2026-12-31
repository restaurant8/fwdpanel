package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	historyRetention  = 30 * 24 * time.Hour
	detailRetention   = 6 * time.Hour
	minuteRetention   = 48 * time.Hour
	incidentRetention = 90 * 24 * time.Hour
	historyInterval   = 5
)

// 监控仅保存数字、状态及稳定的线路标识。展示名称由当前可见设备组解析。
// Transport 为空表示主机。主备切换仍是同一条物理线路，避免重复计入。
type HistoryStream struct {
	ID        uint   `gorm:"primaryKey"`
	SourceID  uint   `gorm:"uniqueIndex:idx_mon_stream"`
	GroupID   uint   `gorm:"uniqueIndex:idx_mon_stream"`
	TargetID  uint   `gorm:"uniqueIndex:idx_mon_stream"`
	Transport string `gorm:"size:4;uniqueIndex:idx_mon_stream"`
}

// 每一时段只保存一个分辨率。压缩时同一事务以粗粒度记录原地替换原始数据。
type HistoryPoint struct {
	ID       uint64 `gorm:"primaryKey"`
	StreamID uint   `gorm:"uniqueIndex:idx_mon_time"`
	At       int64  `gorm:"uniqueIndex:idx_mon_time;index:idx_mon_roll,priority:2;index:idx_mon_expire"`
	Span     int    `gorm:"index:idx_mon_roll,priority:1"`
	State    string `gorm:"size:16"`
	Data     string `gorm:"type:text"`
}

// 两类时序共用定长的数值列，布局由 hostObservation 和 routeObservation 固定。
// 每个指标独立持有计数，逐级合并不会将缺失值当成 0，也不会把均值等权相加。
type observations struct {
	Sum     [7]float64 `json:"s"`
	Count   [7]uint32  `json:"n"`
	Online  uint32     `json:"on,omitempty"`
	Offline uint32     `json:"off,omitempty"`
}

func (v *observations) put(i int, value float64) {
	if value >= 0 && !math.IsInf(value, 0) {
		v.Sum[i] = value
		v.Count[i] = 1
	}
}
func (v *observations) percent(i int, value float64) {
	if value <= 100 {
		v.put(i, value)
	}
}
func (v *observations) add(b observations) {
	v.Online += b.Online
	v.Offline += b.Offline
	for i, n := range b.Count {
		v.Count[i] += n
		v.Sum[i] += b.Sum[i]
	}
}
func (v *observations) mean(i int) *float64 {
	if v.Count[i] == 0 {
		return nil
	}
	x := math.Round(v.Sum[i]*100/float64(v.Count[i])) / 100
	return &x
}

type monitorValue struct {
	state string
	observations
}

func (p monitorValue) point(stream uint, at int64, span int) (HistoryPoint, error) {
	b, err := json.Marshal(p.observations)
	return HistoryPoint{StreamID: stream, At: at, Span: span, State: p.state, Data: string(b)}, err
}

func historyRouteFresh(now time.Time, r *routeLive) bool {
	return r != nil && !r.updated.IsZero() && now.Sub(r.updated) <= 20*time.Second && r.updated.Unix() <= now.Unix()
}

func historyProbeFresh(now time.Time, m routeMetric) bool {
	return m.LastCheck > 0 && now.Unix()-m.LastCheck <= 45 && m.LastCheck <= now.Unix()
}

type historyStats struct {
	OS          string   `json:"os"`
	CPU         *float64 `json:"cpu"`
	MemoryUsed  *uint64  `json:"mem_used"`
	MemoryTotal uint64   `json:"mem_total"`
	DiskUsed    *uint64  `json:"disk_used"`
	DiskTotal   uint64   `json:"disk_total"`
	RX          *uint64  `json:"net_rx"`
	TX          *uint64  `json:"net_tx"`
	Available   *struct {
		CPU     bool `json:"cpu"`
		Network bool `json:"network"`
		Memory  bool `json:"memory"`
	} `json:"available"`
}

func hostObservation(now time.Time, n Node, l nodeLive) monitorValue {
	if now.Sub(n.LastSeen) >= nodeOnlineWindow {
		return monitorValue{state: "offline", observations: observations{Offline: 1}}
	}
	p := monitorValue{state: "online", observations: observations{Online: 1}}
	// WebSocket 心跳能确认在线，但不延长过期的系统指标。
	if l.lastSync.IsZero() || now.Sub(l.lastSync) > 45*time.Second {
		return p
	}
	p.put(0, float64(n.Conns-n.ConnsUDP))
	p.put(1, float64(n.ConnsUDP))
	var s historyStats
	if len(l.Status) == 0 || json.Unmarshal(l.Status, &s) != nil {
		return p
	}
	// 旧非 Linux 节点用占位 0 上报不支持的 CPU、内存和网速。
	linux := strings.HasPrefix(s.OS, "linux/")
	cpu, network, memory := linux, linux, linux
	if a := s.Available; a != nil {
		cpu, network, memory = a.CPU, a.Network, a.Memory
	}
	if network && s.RX != nil {
		p.put(2, float64(*s.RX))
	}
	if network && s.TX != nil {
		p.put(3, float64(*s.TX))
	}
	if cpu && s.CPU != nil {
		p.percent(4, *s.CPU)
	}
	if memory && s.MemoryUsed != nil && s.MemoryTotal > 0 {
		p.percent(5, 100*float64(*s.MemoryUsed)/float64(s.MemoryTotal))
	}
	if s.DiskUsed != nil && s.DiskTotal > 0 {
		p.percent(6, 100*float64(*s.DiskUsed)/float64(s.DiskTotal))
	}
	return p
}

func routeObservation(now time.Time, m routeMetric, active bool) monitorValue {
	p := monitorValue{state: m.State}
	if active && historyProbeFresh(now, m) {
		// 握手失败时节点可能还保留上次 EWMA，不将其当作本次测得的延迟。
		if m.LatencyMS > 0 && m.ConsecutiveFailures == 0 && m.State != "down" {
			p.put(0, m.LatencyMS)
			p.put(1, m.JitterMS)
		}
		if m.Transport == "udp" && m.LossSamples > 0 {
			p.percent(2, m.LossPct)
		}
		if m.Samples > 0 {
			p.percent(3, m.FailurePct)
		}
	}
	p.put(4, float64(m.RateBPS))
	p.put(5, float64(m.Active))
	if m.State != "unknown" {
		p.percent(6, float64(m.Score))
	}
	return p
}

// 聚合桶保留最严重的观测状态，短故障不会被最后一个健康样本覆盖。
func monitorRank(state string) int {
	switch state {
	case "offline", "down":
		return 5
	case "recovering":
		return 4
	case "degraded":
		return 3
	case "unknown":
		return 2
	default:
		return 1
	}
}
func (v *monitorValue) merge(p HistoryPoint) error {
	var obs observations
	if err := json.Unmarshal([]byte(p.Data), &obs); err != nil {
		return fmt.Errorf("历史点 %d 解码失败: %w", p.ID, err)
	}
	// 升级前的原始点能确定一次在线或离线。旧压缩桶仅保留最坏状态，
	// 无法反推采样数，日报不将整个桶视作在线或离线。
	if p.Span == historyInterval && obs.Online == 0 && obs.Offline == 0 {
		switch p.State {
		case "online":
			obs.Online = 1
		case "offline":
			obs.Offline = 1
		}
	}
	if v.state == "" || monitorRank(p.State) > monitorRank(v.state) {
		v.state = p.State
	}
	v.add(obs)
	return nil
}

func historyFloor(t int64, step int) int64 { return t - t%int64(step) }
func historyStreamQuery(tx *gorm.DB, key HistoryStream) *gorm.DB {
	return tx.Where("source_id=? AND group_id=? AND target_id=? AND transport=?", key.SourceID, key.GroupID, key.TargetID, key.Transport)
}

type monitor struct {
	scheduling scheduleHistory
	streams    map[HistoryStream]uint
	written    int64
	nextSweep  int64
}

func (m *monitor) save(tx *gorm.DB, at int64, readings map[HistoryStream]monitorValue) error {
	if m.streams == nil {
		m.streams = make(map[HistoryStream]uint)
	}
	if len(readings) == 0 {
		return nil
	}
	points := make([]HistoryPoint, 0, len(readings))
	for key, value := range readings {
		sid := m.streams[key]
		if sid == 0 {
			stream := key
			if err := historyStreamQuery(tx, key).FirstOrCreate(&stream).Error; err != nil {
				return err
			}
			sid = stream.ID
			m.streams[key] = sid
		}
		p, err := value.point(sid, at, historyInterval)
		if err != nil {
			return err
		}
		points = append(points, p)
	}
	// 失败时重试同一时段也不会重复插入。重启不覆盖同一桶中此前已收集的有效数据。
	return tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&points, 100).Error
}

// 清除最后一个样本也过期的序列。与采集串行执行，避免删除新建但尚未落点的序列。
func (m *monitor) sweep(tx *gorm.DB) error {
	var ids []uint
	if err := tx.Model(&HistoryStream{}).Where("NOT EXISTS (SELECT 1 FROM history_points AS hp WHERE hp.stream_id=history_streams.id)").Pluck("id", &ids).Error; err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	removed := map[uint]bool{}
	for len(ids) > 0 {
		end := min(len(ids), 500)
		if err := tx.Delete(&HistoryStream{}, ids[:end]).Error; err != nil {
			m.streams = nil
			return err
		}
		for _, id := range ids[:end] {
			removed[id] = true
		}
		ids = ids[end:]
	}
	for k, id := range m.streams {
		if removed[id] {
			delete(m.streams, k)
		}
	}
	return nil
}

func (m *monitor) collect(tx *gorm.DB, now time.Time) error {
	var nodes []Node
	if err := tx.Select("id", "group_id", "last_seen", "conns", "conns_udp", "capacity_mbps").Find(&nodes).Error; err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now()
	}
	at := historyFloor(now.Unix(), historyInterval)
	write := m.written != at
	current := make(map[uint]*routeLive, len(nodes))
	readings := make(map[HistoryStream]monitorValue)
	for _, n := range nodes {
		l := getLive(n.ID)
		if l.Routes != nil {
			current[n.ID] = l.Routes
		}
		if !write {
			continue
		}
		host := hostObservation(now, n, l)
		readings[HistoryStream{SourceID: n.ID}] = host
		if host.state != "online" || !historyRouteFresh(now, l.Routes) {
			continue
		}
		for _, row := range l.Routes.metrics {
			key := HistoryStream{SourceID: n.ID, GroupID: row.GroupID, TargetID: row.NodeID, Transport: row.Transport}
			if _, ok := readings[key]; ok && row.Backup {
				continue
			}
			readings[key] = routeObservation(now, row, l.Routes.active)
		}
	}
	var opsErr error
	if write && m.scheduling != nil {
		opsErr=publishScheduling(tx,m.scheduling.view(now,nodes,current,readings),current)
	}
	eventErr := errors.Join(opsErr,trackIncidents(tx, now, nodes, current))
	if !write {
		return eventErr
	}
	if err := m.save(tx, at, readings); err != nil {
		return errors.Join(eventErr, err)
	}
	m.written = at
	if at >= m.nextSweep {
		m.nextSweep = at + 3600
		return errors.Join(eventErr, m.sweep(tx))
	}
	return eventErr
}

func monitorLoop(tx *gorm.DB) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	m := monitor{scheduling: scheduleHistory{}}
	if err := m.scheduling.restore(tx, time.Now()); err != nil {
		log.Printf("恢复调度趋势失败，使用实时采样: %v", err)
	}
	for range ticker.C {
		if err := decisions.flush(tx); err != nil {
			log.Printf("保存调度记录失败: %v", err)
		}
		if err := m.collect(tx, time.Time{}); err != nil {
			log.Printf("记录监控数据失败: %v", err)
		}
	}
}
