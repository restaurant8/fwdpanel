package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var lbModes = map[string]bool{"roundrobin": true, "random": true, "failover": true, "ip_hash": true, "least_load": true}

// 规则同步状态只保存在内存里：规则 ID -> 节点 ID -> 该节点最近一次上报。
type nodeRuleStatus struct {
	OK  bool
	Msg string
	At  time.Time
}

var (
	statusMu   sync.Mutex
	ruleStatus = map[uint]map[uint]nodeRuleStatus{}
)

func setRuleStatus(ruleID, nodeID uint, ok bool, msg string) {
	statusMu.Lock()
	defer statusMu.Unlock()
	m := ruleStatus[ruleID]
	if m == nil {
		m = map[uint]nodeRuleStatus{}
		ruleStatus[ruleID] = m
	}
	m[nodeID] = nodeRuleStatus{ok, msg, time.Now()}
}

func clearRuleStatus(ruleID uint) {
	statusMu.Lock()
	delete(ruleStatus, ruleID)
	statusMu.Unlock()
}

// getRuleStatus 汇总各入口节点的上报：unsynced / ok / failed。
func getRuleStatus(ruleID uint) (string, string) {
	statusMu.Lock()
	defer statusMu.Unlock()
	status, msg := "unsynced", ""
	for _, s := range ruleStatus[ruleID] {
		if time.Since(s.At) > nodeOnlineWindow {
			continue
		}
		if !s.OK {
			return "failed", s.Msg
		}
		status = "ok"
	}
	return status, msg
}

type ruleDTO struct {
	Rule
	Username  string `json:"username"`
	Status    string `json:"status"`
	StatusMsg string `json:"status_msg"`
	GroupName string `json:"group_name,omitempty"`
}

type ruleReq struct {
	Version    *time.Time `json:"expected_updated_at"`
	Name       string     `json:"name"`
	InGroupID  uint       `json:"in_group_id"`
	OutGroupID uint       `json:"out_group_id"`
	ListenPort int        `json:"listen_port"`
	Targets    string     `json:"targets"`
	LB         string     `json:"lb"`
	Paused     bool       `json:"paused"`
	AcceptPP   bool       `json:"accept_pp"`
	SendPP     int        `json:"send_pp"`
	IPLimit    int        `json:"ip_limit"`
	ConnLimit  int        `json:"conn_limit"`
	SpeedLimit int64      `json:"speed_limit"`
	GroupID    uint       `json:"group_id"`
	GroupName  string     `json:"group_name,omitempty"`
	NeedsKey   bool       `json:"requires_tls_key,omitempty"`
	TLS        *ruleTLS   `json:"tls"`
}

func normalizeTargets(s string) (string, error) {
	if len(s) > 8192 {
		return "", fmt.Errorf("目标地址列表过长")
	}
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		host, port, err := net.SplitHostPort(line)
		if err != nil || host == "" || len(host) > 255 || strings.ContainsAny(host, " /@?#\\\r\n\t") {
			return "", fmt.Errorf("目标地址格式错误，应为 host:port")
		}
		if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("目标端口错误")
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return "", fmt.Errorf("至少需要一个目标地址")
	}
	if len(out) > 16 {
		return "", fmt.Errorf("目标地址最多 16 个")
	}
	return strings.Join(out, "\n"), nil
}

func portTaken(tx *gorm.DB, inGroup uint, port int, exceptID uint) bool {
	var n int64
	return tx.Model(&Rule{}).Where("in_group_id = ? AND listen_port = ? AND id <> ?", inGroup, port, exceptID).Count(&n).Error != nil || n > 0
}

func randomPort(tx *gorm.DB, in *DeviceGroup) (int, error) {
	spans, _ := parsePortRange(in.PortRange)
	for i := 0; i < 200 && len(spans) > 0; i++ {
		sp := spans[rand.IntN(len(spans))]
		p := sp.lo + rand.IntN(sp.hi-sp.lo+1)
		if !portTaken(tx, in.ID, p, 0) {
			return p, nil
		}
	}
	return 0, fmt.Errorf("无法在入口的端口范围内分配空闲端口")
}

const unsupportedTLSMessage = "旧版或无效 TLS 配置已停用，请改为独立 TLS 入站或删除这条规则"

// applyRuleReq 校验请求并写入 rule（不保存）。
func applyRuleReq(tx *gorm.DB, owner *User, r *Rule, req *ruleReq) error {
	if r.TLSUnsupported && (req.TLS == nil || req.TLS.Mode != tlsStandalone) {
		return fmt.Errorf("%s", unsupportedTLSMessage)
	}
	if req.NeedsKey {
		return fmt.Errorf("请补齐导出时省略的 TLS 证书和私钥")
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 64 {
		return fmt.Errorf("规则名称需为 1-64 个字符")
	}
	var in DeviceGroup
	if lockRow(tx).First(&in, "id = ? AND type = ?", req.InGroupID, GroupIn).Error != nil {
		return fmt.Errorf("入口设备组不存在")
	}
	var path []*DeviceGroup
	var out *DeviceGroup
	if req.OutGroupID != 0 {
		out = &DeviceGroup{}
		if lockRow(tx).First(out, "id = ? AND type IN ?", req.OutGroupID, []string{GroupOut, GroupChain}).Error != nil {
			return fmt.Errorf("出口设备组不存在")
		}
		path = outPath(out, func(id uint) *DeviceGroup {
			var g DeviceGroup
			if lockRow(tx).First(&g, id).Error != nil {
				return nil
			}
			return &g
		})
		if path == nil {
			return fmt.Errorf("链式出口「%s」的下一跳没有配置完整", out.Name)
		}
	}
	if err := checkRulePath(owner, &in, out, path); err != nil {
		return err
	}
	if req.SpeedLimit < 0 || req.IPLimit < 0 || req.ConnLimit < 0 {
		return fmt.Errorf("限制不能为负数")
	}
	if err := checkRuleTLS(req.TLS, &in, owner); err != nil {
		return err
	}
	if req.SendPP < 0 || req.SendPP > 3 {
		return fmt.Errorf("不支持的 Proxy Protocol 模式")
	}
	if req.GroupID != 0 && lockRow(tx).First(&RuleGroup{}, "id = ? AND user_id = ?", req.GroupID, r.UserID).Error != nil {
		return fmt.Errorf("规则分组不存在")
	}
	targets, err := normalizeTargets(req.Targets)
	if err != nil {
		return err
	}
	if err := checkTargetPolicy(tx, owner, r, targets); err != nil {
		return err
	}
	if req.LB == "" {
		req.LB = "random"
	}
	if !lbModes[req.LB] {
		return fmt.Errorf("不支持的负载均衡策略")
	}
	port := req.ListenPort
	if port == 0 {
		// 更新时保持原端口（同组内），新建或换组时随机分配
		if r.ID != 0 && r.InGroupID == req.InGroupID {
			port = r.ListenPort
		} else if port, err = randomPort(tx, &in); err != nil {
			return err
		}
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("监听端口需在 1-65535 之间")
	}
	if spans, _ := parsePortRange(in.PortRange); !owner.Admin && !portInRange(spans, port) {
		pr := in.PortRange
		if pr == "" {
			pr = defaultPortRange
		}
		return fmt.Errorf("端口 %d 不在入口允许的范围内（%s）", port, pr)
	}
	if (r.ID == 0 || r.InGroupID != req.InGroupID || r.ListenPort != port) && portTaken(tx, req.InGroupID, port, r.ID) {
		return fmt.Errorf("端口 %d 在该入口组已被占用", port)
	}
	r.Name, r.InGroupID, r.OutGroupID = req.Name, req.InGroupID, req.OutGroupID
	r.ListenPort, r.Targets, r.LB, r.Paused = port, targets, req.LB, req.Paused
	r.SpeedLimit, r.GroupID = req.SpeedLimit, req.GroupID
	r.AcceptPP, r.SendPP, r.IPLimit, r.ConnLimit = req.AcceptPP, req.SendPP, req.IPLimit, req.ConnLimit
	r.TLS, r.TLSConfig, r.TLSUnsupported = nil, "", false
	if req.TLS != nil && req.TLS.Mode != tlsOff {
		raw, _ := json.Marshal(req.TLS)
		r.TLS, r.TLSConfig = req.TLS, string(raw)
	}
	return nil
}

func checkQuota(tx *gorm.DB, u *User, adding int) error {
	if u.MaxRules <= 0 {
		return nil
	}
	var n int64
	if tx.Model(&Rule{}).Where("user_id = ?", u.ID).Count(&n).Error != nil {
		return fmt.Errorf("暂时无法验证规则配额")
	}
	if int(n)+adding > u.MaxRules {
		return fmt.Errorf("规则数量超出限制（最多 %d 条）", u.MaxRules)
	}
	return nil
}

func handleListRules(c *gin.Context) {
	u := me(c)
	all := u.Admin && c.Query("all") == "1"
	q := db.Order("id desc")
	groups := db.Select("id", "name", "user_id")
	names := map[uint]string{u.ID: u.Username}
	if !all {
		q = q.Where("user_id=?", u.ID)
		groups = groups.Where("user_id=?", u.ID)
	} else {
		var users []User
		if dbFail(c, db.Select("id", "username").Find(&users).Error) {
			return
		}
		for _, x := range users {
			names[x.ID] = x.Username
		}
	}
	var rules []Rule
	var categories []RuleGroup
	if dbFail(c, q.Find(&rules).Error) || dbFail(c, groups.Find(&categories).Error) {
		return
	}
	groupNames := map[[2]uint]string{}
	for _, g := range categories {
		groupNames[[2]uint{g.UserID, g.ID}] = g.Name
	}
	out := make([]ruleDTO, 0, len(rules))
	for _, r := range rules {
		st, msg := getRuleStatus(r.ID)
		if r.TLSUnsupported {
			st, msg = "paused", unsupportedTLSMessage
		} else if r.Paused {
			st, msg = "paused", ""
		}
		out = append(out, ruleDTO{r, names[r.UserID], st, msg, groupNames[[2]uint{r.UserID, r.GroupID}]})
	}
	c.JSON(200, out)
}

func handleCreateRule(c *gin.Context) {
	var req ruleReq
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 256<<10)
	if c.ShouldBindJSON(&req) != nil {
		fail(c, 400, "请求格式错误或内容过大")
		return
	}
	r := Rule{UserID: me(c).ID}
	if writeFailed(c, saveRule(c, &r, &req, ""), "用户不存在") {
		return
	}
	nudgeAll()
	c.JSON(200, r)
}

// loadOwnRule 读取规则并检查归属（管理员可操作所有规则）。
func loadOwnRule(c *gin.Context) *Rule {
	var r Rule
	if db.First(&r, "id=?", c.Param("id")).Error != nil {
		fail(c, 404, "规则不存在")
		return nil
	}
	if u := me(c); r.UserID != u.ID && !u.Admin {
		fail(c, 404, "规则不存在")
		return nil
	}
	return &r
}

func handleUpdateRule(c *gin.Context) {
	r := loadOwnRule(c)
	if r == nil {
		return
	}
	var req ruleReq
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 256<<10)
	if c.ShouldBindJSON(&req) != nil {
		fail(c, 400, "请求格式错误")
		return
	}
	if writeFailed(c, saveRule(c, r, &req, ""), "规则不存在") {
		return
	}
	clearRuleStatus(r.ID)
	nudgeAll()
	c.JSON(200, r)
}

func handleDeleteRule(c *gin.Context) {
	r := loadOwnRule(c)
	if r == nil {
		return
	}
	if writeFailed(c, deleteRule(c, r), "规则不存在") {
		return
	}
	clearRuleStatus(r.ID)
	nudgeAll()
	c.JSON(200, gin.H{"ok": true})
}

func currentSettings(r *Rule) ruleReq {
	return ruleReq{Name: r.Name, InGroupID: r.InGroupID, OutGroupID: r.OutGroupID, ListenPort: r.ListenPort,
		Targets: r.Targets, LB: r.LB, Paused: r.Paused, SpeedLimit: r.SpeedLimit, GroupID: r.GroupID,
		AcceptPP: r.AcceptPP, SendPP: r.SendPP, IPLimit: r.IPLimit, ConnLimit: r.ConnLimit, TLS: r.TLS}
}

type batchFields map[string]json.RawMessage

// 统一字段名称后再应用覆盖，避免同一字段出现两种拼写时使用旧值。
func importFields(line string, settings bool) (batchFields, error) {
	fields := batchFields{}
	if !strings.HasPrefix(line, "{") && !settings {
		parts := strings.Split(line, "#")
		if len(parts) != 4 {
			return nil, fmt.Errorf("应为 名称#监听端口#目标地址#目标端口 或一行一个 JSON 对象")
		}
		port := 0
		if parts[1] != "" {
			n, err := strconv.Atoi(parts[1])
			if err != nil || n < 1 {
				return nil, fmt.Errorf("监听端口错误")
			}
			port = n
		}
		fields["name"], _ = json.Marshal(parts[0])
		fields["listen_port"], _ = json.Marshal(port)
		fields["targets"], _ = json.Marshal(net.JoinHostPort(strings.Trim(parts[2], "[]"), parts[3]))
		return fields, nil
	}
	if json.Unmarshal([]byte(line), &fields) != nil || fields == nil {
		return nil, fmt.Errorf("JSON 规则格式错误")
	}
	if marker := fields["tls_unsupported"]; marker != nil && string(marker) != "false" {
		return nil, fmt.Errorf("%s", unsupportedTLSMessage)
	}
	// 在批量覆盖之前检查原始配置，避免用统一设置悄悄替换不支持的 TLS 模式。
	if raw := fields["tls"]; raw != nil && string(raw) != "null" {
		var cfg ruleTLS
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, err
		}
	}
	// 本站旧规则的 send_pp=2 只覆盖 TCP。导入时将官方枚举映射到本站的协议值。
	// 0.9.7 的逐行导出带有 accept_pp、conn_limit 和 lb，保留其旧行为。
	legacy := fields["accept_pp"] != nil && fields["conn_limit"] != nil && fields["lb"] != nil
	if v, ok := fields["proxy_protocol"]; ok && !legacy {
		switch string(v) {
		case "2":
			fields["proxy_protocol"] = json.RawMessage("3")
		case "3":
			fields["proxy_protocol"] = json.RawMessage("2")
		}
	}
	for alias, key := range map[string]string{"proxy_protocol": "send_pp", "dest_policy": "lb", "connection_limit": "conn_limit", "accept_proxy_protocol": "accept_pp"} {
		if val, ok := fields[alias]; ok {
			if _, exists := fields[key]; !exists {
				fields[key] = val
			}
			delete(fields, alias)
		}
	}
	if settings {
		for k := range fields {
			switch k {
			case "lb", "accept_pp", "send_pp", "conn_limit", "ip_limit", "speed_limit", "tls", "paused":
			default:
				return nil, fmt.Errorf("JSON 设置不能覆盖字段 %s", k)
			}
		}
	}
	if d, ok := fields["dest"]; ok {
		var targets []string
		if err := json.Unmarshal(d, &targets); err != nil {
			return nil, fmt.Errorf("dest 应为地址数组")
		}
		if _, exists := fields["targets"]; !exists {
			fields["targets"], _ = json.Marshal(strings.Join(targets, "\n"))
		}
		delete(fields, "dest")
	}
	if string(fields["lb"]) == `"round"` {
		fields["lb"] = json.RawMessage(`"roundrobin"`)
	}
	switch string(fields["accept_pp"]) {
	case "0":
		fields["accept_pp"] = json.RawMessage("false")
	case "1":
		fields["accept_pp"] = json.RawMessage("true")
	}
	return fields, nil
}

// handleBatchRules 支持导出的 JSON 数组、每行一个 JSON 对象和旧版 # 分隔格式。
func handleBatchRules(c *gin.Context) {
	var req struct {
		InGroupID  uint              `json:"in_group_id"`
		OutGroupID uint              `json:"out_group_id"`
		Lines      string            `json:"lines"`
		Mode       string            `json:"mode"`
		Defaults   json.RawMessage   `json:"defaults"`
		Rules      []json.RawMessage `json:"rules"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<20)
	if c.ShouldBindJSON(&req) != nil {
		fail(c, 400, "请求格式错误或超过 4 MiB")
		return
	}
	lines := strings.TrimSpace(strings.TrimPrefix(req.Lines, "\uFEFF"))
	count := len(req.Rules)
	if lines != "" {
		count += strings.Count(lines, "\n") + 1
	}
	if count > 1000 || len(req.Defaults) > 32<<10 || count*len(req.Defaults) > 4<<20 {
		fail(c, 400, "一次最多导入 1000 条，统一设置展开后不能超过 4 MiB")
		return
	}
	u := me(c)
	updating := req.Mode == "update"
	if (req.Mode != "" && req.Mode != "create" && !updating) || (updating && (req.InGroupID == 0 || len(req.Defaults) > 0)) {
		fail(c, 400, "修改模式必须选择入口，且不支持统一覆盖")
		return
	}
	var defaults batchFields
	if len(req.Defaults) > 0 {
		var err error
		defaults, err = importFields(string(req.Defaults), true)
		if err != nil {
			fail(c, 400, err.Error())
			return
		}
	}
	created, updated := 0, 0
	errs := []string{}
	type entry struct {
		rule     ruleReq
		raw      []byte
		location string
	}
	importRule := func(row entry) bool {
		rr, location := row.rule, row.location
		r := Rule{UserID: u.ID}
		if updating {
			if rr.ListenPort < 1 || rr.ListenPort > 65535 || (rr.InGroupID != 0 && rr.InGroupID != req.InGroupID) {
				errs = append(errs, location+": 请指定所选入口下的有效监听端口")
				return true
			}
			if db.Where("user_id=? AND in_group_id=? AND listen_port=?", u.ID, req.InGroupID, rr.ListenPort).First(&r).Error != nil {
				errs = append(errs, location+": 未匹配到当前用户的规则")
				return true
			}
			rr = currentSettings(&r)
			// 未列出的 TLS 字段也应保留，例如已有的回源校验与自有证书。
			if json.Unmarshal(row.raw, &rr) != nil {
				errs = append(errs, location+": 字段格式错误")
				return true
			}
			rr.InGroupID, rr.ListenPort = r.InGroupID, r.ListenPort
		} else {
			if err := checkQuota(db, u, 1); err != nil {
				errs = append(errs, location+": "+err.Error())
				return false
			}
			if rr.InGroupID == 0 {
				rr.InGroupID, rr.OutGroupID = req.InGroupID, req.OutGroupID
			}
		}
		if rr.NeedsKey {
			errs = append(errs, location+": 导出时已省略自有证书，请补齐证书和私钥并移除 requires_tls_key 后再导入")
			return true
		}
		rr.GroupName = strings.TrimSpace(rr.GroupName)
		if len(rr.GroupName) > 64 {
			errs = append(errs, location+": 规则分组名称过长")
			return true
		}
		if rr.GroupName != "" {
			rr.GroupID = 0
		} // 跨实例按当前用户名下的分组名称匹配
		if err := saveRule(c, &r, &rr, rr.GroupName); err != nil {
			errs = append(errs, location+": "+ruleWriteMessage(err))
		} else {
			if updating {
				updated++
				clearRuleStatus(r.ID)
			} else {
				created++
			}
		}
		return true
	}
	add := func(line, location string) bool {
		if len(line) > 256<<10 || c.Request.Context().Err() != nil {
			errs = append(errs, location+": 单条规则过大或导入已中断")
			return false
		}
		fields, err := importFields(line, false)
		if err != nil {
			errs = append(errs, location+": "+err.Error())
			return true
		}
		for k, v := range defaults {
			fields[k] = v
		}
		b, _ := json.Marshal(fields)
		var rr ruleReq
		if json.Unmarshal(b, &rr) != nil {
			errs = append(errs, location+": 字段格式错误")
			return true
		}
		return importRule(entry{rr, b, location})
	}
	more := true
	for i, item := range req.Rules {
		if more = add(strings.TrimSpace(string(item)), fmt.Sprintf("第 %d 条", i+1)); !more {
			break
		}
	}
	if more {
		for i, line := range strings.Split(lines, "\n") {
			if s := strings.TrimSpace(line); s != "" && !add(s, fmt.Sprintf("第 %d 行", i+1)) {
				break
			}
		}
	}
	nudgeAll()
	c.JSON(200, gin.H{"created": created, "updated": updated, "errors": errs})
}

// handleBatchAction 对选中的多条规则执行同一个操作。
//
//	pause / resume        暂停 / 恢复
//	delete                删除
//	reset_traffic         清空规则的已用流量统计（不退还用户已扣的流量）
//	set_in / set_out      切换入口 / 出口设备组（value 为设备组 ID，set_out 的 0 表示单端）
//	set_group             移动到规则分组（value 为分组 ID，0 表示未分组）
func handleBatchAction(c *gin.Context) {
	var req struct {
		IDs    []uint `json:"ids"`
		Action string `json:"action"`
		Value  uint   `json:"value"`
		// action = update 时使用：只更新出现的字段，没出现的保持每条规则原来的设置
		Fields struct {
			InGroupID  *uint   `json:"in_group_id"`
			OutGroupID *uint   `json:"out_group_id"`
			LB         *string `json:"lb"`
			AcceptPP   *bool   `json:"accept_pp"`
			SendPP     *int    `json:"send_pp"`
			SpeedLimit *int64  `json:"speed_limit"`
			IPLimit    *int    `json:"ip_limit"`
			ConnLimit  *int    `json:"conn_limit"`
			GroupID    *uint   `json:"group_id"`
		} `json:"fields"`
	}
	if c.ShouldBindJSON(&req) != nil || len(req.IDs) == 0 || len(req.IDs) > 1000 {
		fail(c, 400, "请求格式错误")
		return
	}
	u := me(c)
	done := 0
	errs := []string{}
	for _, id := range req.IDs {
		var r Rule
		if db.First(&r, "id=?", id).Error != nil || (r.UserID != u.ID && !u.Admin) {
			errs = append(errs, fmt.Sprintf("规则 #%d 不存在", id))
			continue
		}
		rr := currentSettings(&r)
		switch req.Action {
		case "delete":
			if err := deleteRule(c, &r); err != nil {
				errs = append(errs, ruleWriteMessage(err))
				continue
			}
			clearRuleStatus(r.ID)
			done++
			continue
		case "reset_traffic":
			if err := ruleTransaction(c, r.UserID, func(tx *gorm.DB) error {
				return tx.Model(&r).Where("user_id=?", r.UserID).UpdateColumn("traffic_used", 0).Error
			}); err != nil {
				errs = append(errs, "清空流量失败")
				continue
			}
			done++
			continue
		case "pause":
			rr.Paused = true
		case "resume":
			rr.Paused = false
		case "set_in":
			rr.InGroupID = req.Value
		case "set_out":
			rr.OutGroupID = req.Value
		case "set_group":
			rr.GroupID = req.Value
		case "update":
			f := req.Fields
			if f.InGroupID != nil {
				rr.InGroupID = *f.InGroupID
				// 换了入口组、端口在新入口组里可能已被占用：交给 applyRuleReq 检查
			}
			if f.OutGroupID != nil {
				rr.OutGroupID = *f.OutGroupID
			}
			if f.LB != nil {
				rr.LB = *f.LB
			}
			if f.AcceptPP != nil {
				rr.AcceptPP = *f.AcceptPP
			}
			if f.SendPP != nil {
				rr.SendPP = *f.SendPP
			}
			if f.SpeedLimit != nil {
				rr.SpeedLimit = *f.SpeedLimit
			}
			if f.IPLimit != nil {
				rr.IPLimit = *f.IPLimit
			}
			if f.ConnLimit != nil {
				rr.ConnLimit = *f.ConnLimit
			}
			if f.GroupID != nil {
				rr.GroupID = *f.GroupID
			}
		default:
			fail(c, 400, "不支持的操作")
			return
		}
		if err := saveRule(c, &r, &rr, ""); err != nil {
			errs = append(errs, fmt.Sprintf("规则「%s」: %s", r.Name, ruleWriteMessage(err)))
			continue
		}
		clearRuleStatus(r.ID)
		done++
	}
	nudgeAll()
	c.JSON(200, gin.H{"done": done, "errors": errs})
}

// ---------- 规则分组 ----------

func handleListRuleGroups(c *gin.Context) {
	groups := []RuleGroup{}
	db.Where("user_id = ?", me(c).ID).Order("id").Find(&groups)
	c.JSON(200, groups)
}

// handleSaveRuleGroup 同时处理新建 (POST) 和改名 (PUT)。
func handleSaveRuleGroup(c *gin.Context) {
	var req struct {
		Name string `json:"name"`
	}
	if c.ShouldBindJSON(&req) != nil {
		fail(c, 400, "请求格式错误")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 64 {
		fail(c, 400, "名称需为 1-64 个字符")
		return
	}
	g := RuleGroup{UserID: me(c).ID}
	if id := c.Param("id"); id != "" && db.First(&g, "id = ? AND user_id = ?", id, g.UserID).Error != nil {
		fail(c, 404, "分组不存在")
		return
	}
	g.Name = req.Name
	err := sessionTransaction(c, func(tx *gorm.DB) error {
		if err := lockRow(tx).Select("id").First(&User{}, g.UserID).Error; err != nil {
			return err
		}
		if g.ID == 0 {
			return tx.Create(&g).Error
		}
		return tx.Model(&g).Where("user_id=?", g.UserID).Update("name", g.Name).Error
	})
	if writeFailed(c, err, "分组不存在") {
		return
	}
	c.JSON(200, g)
}

func handleDeleteRuleGroup(c *gin.Context) {
	var g RuleGroup
	if db.First(&g, "id = ? AND user_id = ?", c.Param("id"), me(c).ID).Error != nil {
		fail(c, 404, "分组不存在")
		return
	}
	// 组内规则回到未分组
	err := sessionTransaction(c, func(tx *gorm.DB) error {
		if err := lockRow(tx).Select("id").First(&User{}, g.UserID).Error; err != nil {
			return err
		}
		if err := tx.Model(&Rule{}).Where("group_id = ? AND user_id=?", g.ID, g.UserID).Update("group_id", 0).Error; err != nil {
			return err
		}
		return tx.Where("user_id=?", g.UserID).Delete(&g).Error
	})
	if writeFailed(c, err, "分组不存在") {
		return
	}
	c.JSON(200, gin.H{"ok": true})
}
