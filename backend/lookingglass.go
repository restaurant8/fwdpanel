package main

import (
	"encoding/json"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

var lookingGlassRate = parseRate("4/30")
var domainPart = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func validProbeHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == "" && (ip.IsGlobalUnicast() || ip.IsLoopback())
	}
	for _, label := range strings.Split(host, ".") {
		if !domainPart.MatchString(label) {
			return false
		}
	}
	return true
}

func handleLookingGlass(c *gin.Context) {
	u := me(c)
	if !loadSite().AllowLookingGlass || (!u.Admin && !u.usable()) {
		fail(c, 403, "本站未开放此功能或账户不可用")
		return
	}
	var req struct {
		NodeID uint   `json:"node_id"`
		Host   string `json:"host"`
	}
	if c.ShouldBindJSON(&req) != nil || req.NodeID == 0 {
		fail(c, 400, "请指定在线节点")
		return
	}
	host := strings.ToLower(strings.TrimSpace(req.Host))
	if !validProbeHost(host) {
		fail(c, 400, "请输入单个 IP 地址或域名")
		return
	}
	if !lookingGlassRate.allow(strconv.FormatUint(uint64(u.ID), 10)) {
		fail(c, 429, "操作过于频繁，请稍后再试")
		return
	}
	var n Node
	if db.First(&n, req.NodeID).Error != nil {
		fail(c, 404, "节点不可用")
		return
	}
	g := loadGroup(n.GroupID)
	if g == nil || !statusVisible(g, u) {
		fail(c, 404, "节点不可用")
		return
	}
	nc := getNodeConnection(n.ID)
	if !n.online() || nc == nil || nc.groupID != n.GroupID {
		fail(c, 409, "节点不在线")
		return
	}
	sid, ch := randHex(16), make(chan string, 1)
	diagMu.Lock()
	diagWait[sid] = ch
	diagMu.Unlock()
	defer func() { diagMu.Lock(); delete(diagWait, sid); diagMu.Unlock() }()
	if nc.send(ctlMsg{T: "looking_glass", SID: sid, D: host}) != nil {
		fail(c, 502, "节点通讯失败")
		return
	}
	select {
	case <-c.Request.Context().Done():
		return
	case raw := <-ch:
		var res struct {
			Result string `json:"result"`
			Error  string `json:"error"`
		}
		if len(raw) > 8192 || json.Unmarshal([]byte(raw), &res) != nil {
			fail(c, 502, "节点响应无效")
			return
		}
		if res.Error != "" {
			fail(c, 400, res.Error)
			return
		}
		c.JSON(200, res)
	case <-time.After(8 * time.Second):
		fail(c, 504, "测试超时，请检查节点版本和网络")
	}
}
