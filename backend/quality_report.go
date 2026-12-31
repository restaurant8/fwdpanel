package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const qualityDays = 30

// QualityReport 按主机、物理线路分开保存，查询时才按当前可见性合并。
// SourceID=0 是当日进度，空白日也能结算。StartAt、EndAt 为左闭右开区间。
type QualityReport struct {
	ID          uint64 `gorm:"primaryKey"`
	StartAt     int64  `gorm:"uniqueIndex:idx_quality_day"`
	SourceID    uint   `gorm:"uniqueIndex:idx_quality_day"`
	GroupID     uint   `gorm:"uniqueIndex:idx_quality_day"`
	TargetID    uint   `gorm:"uniqueIndex:idx_quality_day"`
	Transport   string `gorm:"size:4;uniqueIndex:idx_quality_day"`
	EndAt       int64
	GeneratedAt int64
	Data        string `gorm:"type:text"`
}

type qualityEntry struct {
	monitorValue
	// 节点换组后不把原组的故障计到新组名下。
	Incidents  map[uint]int `json:"incidents,omitempty"`
	Actions    int          `json:"actions,omitempty"`
	Recoveries int          `json:"recoveries,omitempty"`
}

type qualityEntries map[HistoryStream]*qualityEntry

func (entries qualityEntries) get(key HistoryStream) *qualityEntry {
	if entries[key] == nil {
		entries[key] = &qualityEntry{}
	}
	return entries[key]
}

// 先用 (span, at) 索引找出最细的采样间隔。按每批约一条线路全天原始点
// 的上限使用 (stream_id, at) 流式扫描，让 SQLite 单连接也能穿插处理其他请求。
func (entries qualityEntries) history(tx *gorm.DB, from, to int64) error {
	var point HistoryPoint
	q := tx.Select("span").Where("span IN ? AND at >= ? AND at < ?", []int{historyInterval, 60, 300}, from, to).
		Order("span").Limit(1).Find(&point)
	if q.Error != nil || q.RowsAffected == 0 {
		return q.Error
	}
	span := int64(point.Span)
	perStream := (to - from + span - 1) / span
	batchSize := min(32, max(1, int(18000/perStream)))
	var streams []HistoryStream
	if err := tx.Find(&streams).Error; err != nil {
		return err
	}
	for len(streams) > 0 {
		n := min(batchSize, len(streams))
		keys := make(map[uint]HistoryStream, n)
		ids := make([]uint, 0, n)
		for _, key := range streams[:n] {
			id := key.ID
			key.ID = 0
			keys[id] = key
			ids = append(ids, id)
		}
		rows, err := tx.Model(&HistoryPoint{}).Select("id, stream_id, span, state, data").
			Where("stream_id IN ? AND at >= ? AND at < ?", ids, from, to).Rows()
		if err != nil {
			return err
		}
		for rows.Next() {
			var p HistoryPoint
			if err := rows.Scan(&p.ID, &p.StreamID, &p.Span, &p.State, &p.Data); err != nil {
				rows.Close()
				return err
			}
			if err := entries.get(keys[p.StreamID]).merge(p); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		streams = streams[n:]
	}
	return nil
}

// 与当日有交集的故障每条计一次。跨日未恢复的事件如果已失去观测，
// 截止到最后一次确认，不能只因 ended_at 为 0 就在随后每天继续计数。
func (entries qualityEntries) events(tx *gorm.DB, from, to, now int64) error {
	incidents, err := tx.Model(&Incident{}).
		Select("node_id, source_group_id, group_id, target_id, transport, COUNT(*)").
		Where("started_at < ? AND (ended_at > ? OR (ended_at = 0 AND (last_seen_at >= ? OR started_at >= ? OR (stale = ? AND last_seen_at >= ?))))",
			to, from, from, from, false, now-20).
		Group("node_id, source_group_id, group_id, target_id, transport").Rows()
	if err != nil {
		return err
	}
	defer incidents.Close()
	for incidents.Next() {
		var key HistoryStream
		var gid uint
		var n int
		if err := incidents.Scan(&key.SourceID, &gid, &key.GroupID, &key.TargetID, &key.Transport, &n); err != nil {
			return err
		}
		entry := entries.get(key)
		if entry.Incidents == nil {
			entry.Incidents = make(map[uint]int)
		}
		entry.Incidents[gid] = n
	}
	if err := incidents.Err(); err != nil {
		return err
	}
	actions, err := tx.Model(&OperationEvent{}).
		Select("source_id, group_id, node_id, transport, stage, COUNT(*)").
		Where("at >= ? AND at < ? AND stage IN ?", from, to, []string{"reduced", "normal"}).
		Group("source_id, group_id, node_id, transport, stage").Rows()
	if err != nil {
		return err
	}
	defer actions.Close()
	for actions.Next() {
		var key HistoryStream
		var stage string
		var n int
		if err := actions.Scan(&key.SourceID, &key.GroupID, &key.TargetID, &key.Transport, &stage, &n); err != nil {
			return err
		}
		entry := entries.get(key)
		if stage == "reduced" {
			entry.Actions = n
		} else {
			entry.Recoveries = n
		}
	}
	return actions.Err()
}

// 日内只保存已完成时段的采样小计。事件在查询时或正式结算时按全天读取，
// 避免跨过多个小时的同一条故障重复计数。
func loadQualityEntries(tx *gorm.DB, from, to, now int64, partial bool) (qualityEntries, int64, error) {
	rows, err := tx.Model(&QualityReport{}).Select("source_id, group_id, target_id, transport, end_at, generated_at, data").
		Where("start_at = ? AND end_at <= ?", from, to).Rows()
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	entries := qualityEntries{}
	cursor, generated := from, now
	for rows.Next() {
		var key HistoryStream
		var data string
		if err := rows.Scan(&key.SourceID, &key.GroupID, &key.TargetID, &key.Transport, &cursor, &generated, &data); err != nil {
			return nil, 0, err
		}
		if key.SourceID != 0 {
			if err := json.Unmarshal([]byte(data), entries.get(key)); err != nil {
				return nil, 0, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if cursor >= to {
		return entries, generated, nil
	}
	if err := entries.history(tx, cursor, to); err != nil {
		return nil, 0, err
	}
	if !partial {
		if err := entries.events(tx, from, to, now); err != nil {
			return nil, 0, err
		}
	}
	return entries, now, nil
}

func (entries qualityEntries) store(tx *gorm.DB, start, end, now int64) error {
	// 在进入写事务前完成编码，进度与所有线路仍在同一事务内替换。
	rows := make([]QualityReport, 1, len(entries)+1)
	rows[0] = QualityReport{StartAt: start, EndAt: end, GeneratedAt: now}
	for key, entry := range entries {
		data, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		r := rows[0]
		r.SourceID, r.GroupID, r.TargetID, r.Transport = key.SourceID, key.GroupID, key.TargetID, key.Transport
		r.Data = string(data)
		rows = append(rows, r)
	}
	return tx.Transaction(func(t *gorm.DB) error {
		if err := t.Where("start_at = ?", start).Delete(&QualityReport{}).Error; err != nil {
			return err
		}
		return t.CreateInBatches(rows, 100).Error
	})
}

func qualityMidnight(now time.Time) time.Time {
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
}

// 启动和每小时运行。优先结算昨天，再更新今日小计、补齐保留期内的缺口。
// 小计对齐到五分钟边界，重启时即使原始样本已压缩，也不会重算半个桶。
func maintainQualityReports(tx *gorm.DB, now time.Time) error {
	today := qualityMidnight(now)
	first := today.AddDate(0, 0, 1-qualityDays)
	if err := tx.Where("start_at < ?", first.Unix()).Delete(&QualityReport{}).Error; err != nil {
		return err
	}
	var progress []QualityReport
	if err := tx.Select("start_at, end_at").Where("source_id = 0").Find(&progress).Error; err != nil {
		return err
	}
	done := make(map[int64]int64, len(progress))
	for _, p := range progress {
		done[p.StartAt] = p.EndAt
	}
	for i := range qualityDays {
		offset := i
		if i < 2 {
			offset = 1 - i
		}
		start := today.AddDate(0, 0, -offset)
		from, to := start.Unix(), start.AddDate(0, 0, 1).Unix()
		partial := offset == 0
		if partial {
			to = historyFloor(now.Add(-time.Minute).Unix(), 300)
		}
		if to <= from || done[from] >= to {
			continue
		}
		entries, _, err := loadQualityEntries(tx, from, to, now.Unix(), partial)
		if err != nil {
			return err
		}
		if err := entries.store(tx, from, to, now.Unix()); err != nil {
			return err
		}
	}
	return nil
}

type qualityNode struct {
	NodeID         uint     `json:"node_id"`
	NodeName       string   `json:"node_name"`
	GroupID        uint     `json:"group_id"`
	GroupName      string   `json:"group_name"`
	CoveragePct    *float64 `json:"coverage_pct"`
	OnlinePct      *float64 `json:"online_pct"`
	OfflineSec     *int64   `json:"offline_sec"`
	LatencyMS      *float64 `json:"latency_ms"`
	JitterMS       *float64 `json:"jitter_ms"`
	LossPct        *float64 `json:"loss_pct"`
	FailurePct     *float64 `json:"failure_pct"`
	Score          *float64 `json:"score"`
	Incidents      int      `json:"incidents"`
	NodeIncidents  int      `json:"node_incidents"`
	RouteIncidents int      `json:"route_incidents"`
	Actions        int      `json:"actions"`
	Recoveries     int      `json:"recoveries"`
}

type qualityDay struct {
	Date        string        `json:"date"`
	Today       string        `json:"today"`
	MinDate     string        `json:"min_date"`
	Timezone    string        `json:"timezone"`
	From        int64         `json:"from"`
	To          int64         `json:"to"`
	GeneratedAt int64         `json:"generated_at"`
	InProgress  bool          `json:"in_progress"`
	Nodes       []qualityNode `json:"nodes"`
}

func qualityWindow(date string, now time.Time) (qualityDay, error) {
	today := qualityMidnight(now)
	first := today.AddDate(0, 0, 1-qualityDays)
	day, err := time.ParseInLocation(time.DateOnly, date, now.Location())
	if err != nil || day.Before(first) || day.After(today) || date != day.Format(time.DateOnly) {
		return qualityDay{}, fmt.Errorf("请指定 %s 至 %s 的日期，格式为 YYYY-MM-DD", first.Format(time.DateOnly), today.Format(time.DateOnly))
	}
	return qualityDay{
		Date: date, Today: today.Format(time.DateOnly), MinDate: first.Format(time.DateOnly),
		Timezone: day.Format("MST -07:00"), InProgress: day.Equal(today),
		From: day.Unix(), To: min(day.AddDate(0, 0, 1).Unix(), now.Unix()+1),
	}, nil
}

func (d *qualityDay) read(tx *gorm.DB, u *User, now time.Time) error {
	entries, generated, err := loadQualityEntries(tx, d.From, d.To, now.Unix(), false)
	if err != nil {
		return err
	}
	nodes, groups, err := visibleHistoryNodes(tx, u)
	if err != nil {
		return err
	}
	d.GeneratedAt = generated
	d.Nodes = make([]qualityNode, 0, len(nodes))
	type total struct {
		host, routes observations
		qualityNode
	}
	totals := make(map[uint]*total, len(nodes))
	for id, node := range nodes {
		totals[id] = &total{qualityNode: qualityNode{
			NodeID: id, NodeName: node.Name, GroupID: node.GroupID, GroupName: groups[node.GroupID].Name,
		}}
	}
	for key, entry := range entries {
		if !visibleHistoryStream(key, nodes, groups) {
			continue
		}
		t := totals[key.SourceID]
		if key.Transport == "" {
			t.host.add(entry.observations)
			t.NodeIncidents += entry.Incidents[t.GroupID]
		} else {
			t.routes.add(entry.observations)
			t.RouteIncidents += entry.Incidents[t.GroupID]
			t.Actions += entry.Actions
			t.Recoveries += entry.Recoveries
		}
	}
	expected := (d.To - d.From + historyInterval - 1) / historyInterval
	for _, t := range totals {
		r := t.qualityNode
		if count := t.host.Online + t.host.Offline; count > 0 {
			coverage := min(100, math.Round(10000*float64(count)/float64(expected))/100)
			online := math.Round(10000*float64(t.host.Online)/float64(count)) / 100
			offline := min(d.To-d.From, int64(t.host.Offline)*historyInterval)
			r.CoveragePct, r.OnlinePct, r.OfflineSec = &coverage, &online, &offline
		}
		r.LatencyMS, r.JitterMS = t.routes.mean(0), t.routes.mean(1)
		r.LossPct, r.FailurePct, r.Score = t.routes.mean(2), t.routes.mean(3), t.routes.mean(6)
		r.Incidents = r.NodeIncidents + r.RouteIncidents
		d.Nodes = append(d.Nodes, r)
	}
	sort.Slice(d.Nodes, func(i, j int) bool { return d.Nodes[i].NodeID < d.Nodes[j].NodeID })
	return nil
}

// CSV 引号只能保护分隔符。另行处理可能被表格程序识别为公式的名称。
func qualityCSVName(s string) string {
	trimmed := strings.TrimLeftFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	})
	if strings.ContainsAny(s, "\r\n\t") || strings.IndexAny(trimmed, "=+-@＝＋－＠") == 0 {
		return "'" + s
	}
	return s
}

func (d *qualityDay) csv(c *gin.Context) {
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", `attachment; filename="quality-`+d.Date+`.csv"`)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Writer.WriteString("\uFEFF")
	w := csv.NewWriter(c.Writer)
	w.UseCRLF = true
	w.Write([]string{"日期", "面板时区", "状态", "节点编号", "节点名称", "设备组编号", "设备组名称", "状态采样覆盖率(%)",
		"采样在线率(%)", "采样离线时长(秒)", "平均延迟(ms)", "平均抖动(ms)", "UDP 丢包率(%)", "握手失败率(%)", "平均线路健康分",
		"故障总数", "节点故障", "线路故障", "降权次数", "恢复完成次数"})
	metric := func(x *float64) string {
		if x == nil {
			return ""
		}
		return strconv.FormatFloat(*x, 'f', -1, 64)
	}
	state := "已结束"
	if d.InProgress {
		state = "进行中"
	}
	for _, r := range d.Nodes {
		offline := ""
		if r.OfflineSec != nil {
			offline = strconv.FormatInt(*r.OfflineSec, 10)
		}
		err := w.Write([]string{d.Date, d.Timezone, state, strconv.FormatUint(uint64(r.NodeID), 10), qualityCSVName(r.NodeName),
			strconv.FormatUint(uint64(r.GroupID), 10), qualityCSVName(r.GroupName), metric(r.CoveragePct), metric(r.OnlinePct), offline,
			metric(r.LatencyMS), metric(r.JitterMS), metric(r.LossPct), metric(r.FailurePct), metric(r.Score),
			strconv.Itoa(r.Incidents), strconv.Itoa(r.NodeIncidents), strconv.Itoa(r.RouteIncidents), strconv.Itoa(r.Actions), strconv.Itoa(r.Recoveries)})
		if err != nil {
			break
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		log.Printf("导出质量日报失败: %v", err)
	}
}

func handleQualityReport(c *gin.Context) {
	if !monitorAdmin(c) {
		return
	}
	now := time.Now()
	d, err := qualityWindow(c.DefaultQuery("date", now.Format(time.DateOnly)), now)
	if err != nil {
		fail(c, http.StatusBadRequest, err.Error())
		return
	}
	format := c.DefaultQuery("format", "json")
	if format != "json" && format != "csv" {
		fail(c, http.StatusBadRequest, "日报格式仅支持 json 或 csv")
		return
	}
	if err := d.read(db.WithContext(c.Request.Context()), me(c), now); err != nil {
		log.Printf("读取质量日报失败: %v", err)
		fail(c, http.StatusInternalServerError, "读取质量日报失败")
		return
	}
	if format == "csv" {
		d.csv(c)
		return
	}
	c.JSON(http.StatusOK, d)
}
