package main

import (
	"errors"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"net/http"
	"sort"
	"strconv"
	"time"
)

func visibleHistoryNodes(tx *gorm.DB, u *User) (map[uint]Node, map[uint]DeviceGroup, error) {
	var groups []DeviceGroup
	var nodes []Node
	if err := tx.Select("id", "name", "type", "hide_in_status", "allow_groups", "owner_id").Find(&groups).Error; err != nil {
		return nil, nil, err
	}
	if err := tx.Select("id", "name", "group_id", "last_seen", "version").Find(&nodes).Error; err != nil {
		return nil, nil, err
	}
	visible := map[uint]DeviceGroup{}
	for _, g := range groups {
		if statusVisible(&g, u) {
			visible[g.ID] = g
		}
	}
	allowed := map[uint]Node{}
	for _, n := range nodes {
		if _, ok := visible[n.GroupID]; ok {
			allowed[n.ID] = n
		}
	}
	return allowed, visible, nil
}

func visibleHistoryStream(key HistoryStream, nodes map[uint]Node, groups map[uint]DeviceGroup) bool {
	if _, ok := nodes[key.SourceID]; !ok {
		return false
	}
	if key.Transport == "" {
		return key.GroupID == 0 && key.TargetID == 0
	}
	if g, ok := groups[key.GroupID]; !ok || g.Type != GroupOut {
		return false
	}
	if key.TargetID == 0 {
		return true
	}
	target, ok := nodes[key.TargetID]
	return ok && target.GroupID == key.GroupID
}

func monitorAdmin(c *gin.Context) bool {
	c.Header("Cache-Control", "no-store")
	if u := me(c); u == nil || !u.Admin {
		fail(c, http.StatusForbidden, "需要管理员权限")
		return false
	}
	return true
}

func handleHistoryCatalog(c *gin.Context) {
	if !monitorAdmin(c) {
		return
	}
	tx := db.WithContext(c.Request.Context())
	nodes, groups, err := visibleHistoryNodes(tx, me(c))
	if dbFail(c, err) {
		return
	}
	var streams []HistoryStream
	// 历史可查的线路和刚接入、尚未产生第一个采样点的在线线路。
	if dbFail(c, tx.Where("transport <> ? AND EXISTS (SELECT 1 FROM history_points AS hp WHERE hp.stream_id=history_streams.id AND hp.at>=?)", "", time.Now().Add(-historyRetention).Unix()).Find(&streams).Error) {
		return
	}
	seen := map[HistoryStream]bool{}
	add := func(s HistoryStream) {
		s.ID = 0
		if visibleHistoryStream(s, nodes, groups) {
			seen[s] = true
		}
	}
	for _, s := range streams {
		add(s)
	}
	ids := make([]uint, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
		if live := getLive(id).Routes; live != nil {
			for _, m := range live.metrics {
				add(HistoryStream{SourceID: id, GroupID: m.GroupID, TargetID: m.NodeID, Transport: m.Transport})
			}
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	hosts := make([]gin.H, 0, len(ids))
	for _, id := range ids {
		n := nodes[id]
		g := groups[n.GroupID]
		hosts = append(hosts, gin.H{"id": id, "name": n.Name, "group_id": g.ID, "group_name": g.Name, "type": g.Type, "online": n.online()})
	}
	keys := make([]HistoryStream, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.SourceID != b.SourceID {
			return a.SourceID < b.SourceID
		}
		if a.GroupID != b.GroupID {
			return a.GroupID < b.GroupID
		}
		if a.TargetID != b.TargetID {
			return a.TargetID < b.TargetID
		}
		return a.Transport < b.Transport
	})
	routes := make([]gin.H, 0, len(keys))
	for _, s := range keys {
		name := "固定地址"
		if s.TargetID != 0 {
			name = nodes[s.TargetID].Name
		}
		routes = append(routes, gin.H{"source_id": s.SourceID, "group_id": s.GroupID, "group_name": groups[s.GroupID].Name,
			"target_id": s.TargetID, "target_name": name, "transport": s.Transport})
	}
	c.JSON(200, gin.H{"now": time.Now().Unix(), "nodes": hosts, "routes": routes})
}

type historyWindow struct {
	from, to int64
	step     int
}

var historyPresets = map[string]int64{"15m": 900, "1h": 3600, "6h": 21600, "24h": 86400, "7d": 604800, "30d": 2592000}

func historyWindowFor(c *gin.Context, now time.Time) (historyWindow, error) {
	var win historyWindow
	last := now.Unix()
	if c.Request.URL.Query().Has("from") || c.Request.URL.Query().Has("to") {
		a, ea := strconv.ParseInt(c.Query("from"), 10, 64)
		b, eb := strconv.ParseInt(c.Query("to"), 10, 64)
		if c.Query("range") != "" || ea != nil || eb != nil || a <= 0 || b <= a || b-a > historyPresets["30d"] || a > last {
			return win, errors.New("请指定有效的起止时间，跨度最多 30 天")
		}
		win.from, win.to = max(a, last-historyPresets["30d"]), min(b, last)
		if win.from >= win.to {
			return win, errors.New("该时间范围已超出历史保留期")
		}
	} else {
		span, ok := historyPresets[c.DefaultQuery("range", "1h")]
		if !ok {
			return win, errors.New("不支持的历史范围")
		}
		win.from, win.to = last-span, last
	}
	span := win.to - win.from
	switch {
	case span <= 900:
		win.step = 5
	case span <= 3600:
		win.step = 10
	case span <= 21600:
		win.step = 60
	case span <= 86400:
		win.step = 300
	case span <= 604800:
		win.step = 1800
	default:
		win.step = 7200
	}
	if win.from < now.Add(-detailRetention).Unix() {
		win.step = max(win.step, 60)
	}
	if win.from < now.Add(-minuteRetention).Unix() {
		win.step = max(win.step, 300)
	}
	return win, nil
}

func historySelection(c *gin.Context) (HistoryStream, error) {
	parse := func(k string) (uint, error) {
		num, err := strconv.ParseUint(c.Query(k), 10, 63)
		return uint(num), err
	}
	id, err := parse("node_id")
	if err != nil || id == 0 {
		return HistoryStream{}, errors.New("节点编号无效")
	}
	key := HistoryStream{SourceID: id}
	q := c.Request.URL.Query()
	if q.Has("group_id") || q.Has("target_id") || q.Has("transport") {
		gid, eg := parse("group_id")
		tid, et := parse("target_id")
		transport := c.Query("transport")
		if eg != nil || et != nil || gid == 0 || (transport != "tcp" && transport != "udp") {
			return key, errors.New("请指定有效的出口组、出口和协议")
		}
		key.GroupID, key.TargetID, key.Transport = gid, tid, transport
	}
	return key, nil
}

func historySeries(tx *gorm.DB, key HistoryStream, w historyWindow) ([]gin.H, error) {
	output := []gin.H{}
	var stream HistoryStream
	q := historyStreamQuery(tx, key).Limit(1).Find(&stream)
	if q.Error != nil || q.RowsAffected == 0 {
		return output, q.Error
	}
	// 对齐首个时间桶。流式读取，单次只累加当前桶，避免将 30 天明细装入内存。
	rows, err := tx.Model(&HistoryPoint{}).Select("id", "at", "state", "data").
		Where("stream_id=? AND at>=? AND at<=? AND at+span>?", stream.ID, historyFloor(w.from, w.step), w.to, w.from).
		Order("at").Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var start int64
	var current monitorValue
	appendBucket := func() {
		if current.state == "" {
			return
		}
		var pt gin.H
		if key.Transport == "" {
			pt = gin.H{"at": start, "online": current.state == "online", "tcp": current.mean(0), "udp": current.mean(1), "rx_bps": current.mean(2), "tx_bps": current.mean(3), "cpu": current.mean(4), "memory": current.mean(5), "disk": current.mean(6)}
		} else {
			pt = gin.H{"at": start, "state": current.state, "latency_ms": current.mean(0), "jitter_ms": current.mean(1), "loss_pct": current.mean(2), "failure_pct": current.mean(3), "rate_bps": current.mean(4), "active": current.mean(5), "score": current.mean(6)}
		}
		output = append(output, pt)
	}
	for rows.Next() {
		var pt HistoryPoint
		if err := rows.Scan(&pt.ID, &pt.At, &pt.State, &pt.Data); err != nil {
			return nil, err
		}
		bucket := historyFloor(pt.At, w.step)
		if start != bucket {
			appendBucket()
			start = bucket
			current = monitorValue{}
		}
		if err := current.merge(pt); err != nil {
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	appendBucket()
	return output, nil
}

func handleAdminHistory(c *gin.Context) {
	if !monitorAdmin(c) {
		return
	}
	now := time.Now()
	key, err := historySelection(c)
	if err != nil {
		fail(c, 400, err.Error())
		return
	}
	w, err := historyWindowFor(c, now)
	if err != nil {
		fail(c, 400, err.Error())
		return
	}
	tx := db.WithContext(c.Request.Context())
	nodes, groups, err := visibleHistoryNodes(tx, me(c))
	if dbFail(c, err) {
		return
	}
	if !visibleHistoryStream(key, nodes, groups) {
		fail(c, 404, "节点或线路不可见")
		return
	}
	host, err := historySeries(tx, HistoryStream{SourceID: key.SourceID}, w)
	if dbFail(c, err) {
		return
	}
	routes := []gin.H{}
	if key.Transport != "" {
		routes, err = historySeries(tx, key, w)
		if dbFail(c, err) {
			return
		}
	}
	c.JSON(200, gin.H{"now": now.Unix(), "from": w.from, "to": w.to, "step": w.step, "node_id": key.SourceID, "nodes": host, "routes": routes})
}
