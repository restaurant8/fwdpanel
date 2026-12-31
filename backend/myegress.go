package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 个人出口只允许修改传输层选项。与管理员配置分开解码，新增加的管理字段不会自动对用户开放。
type personalConfig struct {
	Schedule   string         `json:"schedule,omitempty"`
	Mux        *bool          `json:"mux,omitempty"`
	UDPOverTCP *bool          `json:"udp_over_tcp,omitempty"`
	TLS        *tunnelOptions `json:"tls,omitempty"`
	WS         *struct {
		Host string `json:"host,omitempty"`
		Path string `json:"path,omitempty"`
	} `json:"ws,omitempty"`
}

type personalGroup struct {
	DeviceGroup
	Online  int    `json:"online"`
	Version string `json:"group_version"`
}

func personalRow(g DeviceGroup, online int) personalGroup {
	var cfg personalConfig
	_ = json.Unmarshal([]byte(g.Config), &cfg)
	raw, _ := json.Marshal(cfg)
	g.Config = string(raw)
	g.CatID, g.AllowGroups, g.AllowGroupIDs, g.InLimit = 0, "", []uint{}, ""
	return personalGroup{g, online, groupVersion(g)}
}

func parsePersonalConfig(raw json.RawMessage) (*personalConfig, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil, errors.New("高级设置 JSON 无效")
		}
		raw = []byte(strings.TrimSpace(s))
	}
	var cfg personalConfig
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) || dec.Decode(&cfg) != nil {
		return nil, errors.New("个人高级设置只支持 schedule、mux、udp_over_tcp、tls.sni、tls.alpn、ws.host 和 ws.path，请检查字段和类型")
	}
	if !validSchedule(cfg.Schedule) {
		return nil, errors.New("schedule 支持 least_load、latency、bandwidth、smart 或 global")
	}
	if opt := cfg.TLS; opt != nil {
		if opt.SNI != "" && !validProbeHost(strings.ToLower(opt.SNI)) {
			return nil, errors.New("TLS SNI 格式不正确")
		}
		for _, protocol := range opt.ALPN {
			if len(protocol) < 1 || len(protocol) > 255 || strings.IndexFunc(protocol, unicode.IsControl) >= 0 {
				return nil, errors.New("ALPN 需为 1 到 255 字节且不能含控制字符")
			}
		}
	}
	if ws := cfg.WS; ws != nil {
		if ws.Host != "" {
			h, err := url.Parse("http://" + ws.Host)
			if err != nil || h.Host != ws.Host || !validProbeHost(strings.ToLower(h.Hostname())) || strings.HasSuffix(ws.Host, ":") {
				return nil, errors.New("WS Host 应为域名或 IP，可带端口")
			}
			if h.Port() != "" {
				if port, err := strconv.ParseUint(h.Port(), 10, 16); err != nil || port == 0 {
					return nil, errors.New("WS Host 端口需在 1 到 65535 之间")
				}
			}
		}
		if p := ws.Path; p != "" {
			if _, err := url.ParseRequestURI(p); err != nil || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.ContainsAny(p, " #\\") {
				return nil, errors.New("WS 路径需以 / 开始，不能包含主机名、空格或片段")
			}
		}
	}
	return &cfg, nil
}

// 仅替换白名单中的键，保留管理员配置和未知的扩展字段。
func (cfg *personalConfig) apply(g *DeviceGroup) error {
	if cfg == nil {
		return nil
	}
	var stored map[string]json.RawMessage
	if g.Config != "" && json.Unmarshal([]byte(g.Config), &stored) != nil {
		return errors.New("原设备组配置无效，请联系管理员")
	}
	for _, k := range []string{"schedule", "mux", "udp_over_tcp", "tls", "ws"} {
		delete(stored, k)
	}
	raw, _ := json.Marshal(cfg)
	if err := json.Unmarshal(raw, &stored); err != nil {
		return err
	}
	merged, err := json.Marshal(stored)
	g.Config = string(merged)
	return err
}

func handleListMyEgress(c *gin.Context) {
	var groups []DeviceGroup
	if dbFail(c, db.Where("owner_id = ? AND type = ?", me(c).ID, GroupOut).Order("owner_position,id").Find(&groups).Error) {
		return
	}
	on := onlineCounts()
	out := make([]personalGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, personalRow(g, on[g.ID]))
	}
	c.JSON(200, out)
}

func ownedEgress(c *gin.Context) *DeviceGroup {
	var g DeviceGroup
	if err := db.First(&g, "id=? AND owner_id=? AND type=?", c.Param("id"), me(c).ID, GroupOut).Error; err != nil {
		fail(c, http.StatusNotFound, "出口不存在")
		return nil
	}
	return &g
}

type personalEdit struct {
	ID       uint            `json:"id"`
	Name     *string         `json:"name"`
	Note     *string         `json:"note"`
	Proto    *string         `json:"tunnel_proto"`
	Drain    *int            `json:"offline_drain"`
	Fallback *uint           `json:"failover_group_id"`
	Config   json.RawMessage `json:"config"`
}

func (r personalEdit) apply(g *DeviceGroup) string {
	if r.Name != nil {
		g.Name = strings.TrimSpace(*r.Name)
	}
	if r.Note != nil {
		g.Note = *r.Note
	}
	if g.Name == "" || len(g.Name) > 64 || len(g.Note) > 1024 {
		return "请填写有效的名称和备注"
	}
	if r.Drain != nil {
		if *r.Drain < 20 || *r.Drain > 2147483647 {
			return "负载下线至少 20 秒"
		}
		g.OfflineDrain = *r.Drain
	}
	if r.Proto != nil {
		switch *r.Proto {
		case "tls_simple", "ws", "http", "direct":
			g.TunnelProto = *r.Proto
		default:
			return "不支持的隧道协议"
		}
	}
	if r.Fallback != nil {
		g.FailoverGroupID = *r.Fallback
	}
	return ""
}

// 同一用户的新增、编辑和删除使用相同的锁顺序，防止并发保存形成环或悬空引用。
func lockedPersonalGroups(tx *gorm.DB, uid uint) (map[uint]*DeviceGroup, error) {
	lock := clause.Locking{Strength: "UPDATE"}
	if err := tx.Clauses(lock).Select("id").First(&User{}, "id=? AND enabled=?", uid, true).Error; err != nil {
		return nil, err
	}
	var rows []DeviceGroup
	if err := tx.Clauses(lock).Where("owner_id=? AND type=?", uid, GroupOut).Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	groups := make(map[uint]*DeviceGroup, len(rows))
	for i := range rows {
		groups[rows[i].ID] = &rows[i]
	}
	return groups, nil
}

func validatePersonalFailover(g *DeviceGroup, groups map[uint]*DeviceGroup) string {
	seen := map[uint]bool{g.ID: true}
	for id := g.FailoverGroupID; id != 0; id = groups[id].FailoverGroupID {
		if groups[id] == nil {
			return "故障转移组只能选择本人的其他出口设备组"
		}
		if seen[id] {
			return "故障转移组不能指向自身或形成循环"
		}
		seen[id] = true
	}
	return ""
}

type personalInputError string

func (e personalInputError) Error() string { return string(e) }

func personalWriteFailed(c *gin.Context, err error) bool {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(c, http.StatusNotFound, "出口不存在")
		return true
	}
	var input personalInputError
	if errors.As(err, &input) {
		fail(c, http.StatusBadRequest, input.Error())
		return true
	}
	return writeFailed(c, err, "出口不存在")
}

func handleCreateMyEgress(c *gin.Context) { savePersonalGroup(c, 0) }
func handleEditMyEgress(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, strconv.IntSize)
	if err != nil || id == 0 {
		fail(c, http.StatusNotFound, "出口不存在")
		return
	}
	savePersonalGroup(c, uint(id))
}

func savePersonalGroup(c *gin.Context, id uint) {
	u := me(c)
	if id == 0 && !u.Admin && !u.AllowDevice && !loadSite().AllowUserEgress {
		fail(c, 403, "本站没有开放用户自带出口")
		return
	}
	var req personalEdit
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.ID != 0 && req.ID != id {
		fail(c, 400, "请求格式错误")
		return
	}
	cfg, err := parsePersonalConfig(req.Config)
	if err != nil {
		fail(c, 400, err.Error())
		return
	}
	var g *DeviceGroup
	if id == 0 {
		g = &DeviceGroup{Type: GroupOut, OwnerID: u.ID, TunnelProto: "tls_simple", OfflineDrain: 60, HideInStatus: 1, Token: randHex(20), TunnelKey: randHex(24)}
	}
	err = sessionTransaction(c, func(tx *gorm.DB) error {
		groups, err := lockedPersonalGroups(tx, u.ID)
		if err != nil {
			return err
		}
		if id == 0 {
			if !u.Admin && !u.AllowDevice {
				var settings siteSettings
				if e := readKV(tx, "site", &settings); e != nil && !errors.Is(e, gorm.ErrRecordNotFound) {
					return e
				}
				if !settings.AllowUserEgress {
					return personalInputError("本站没有开放新增个人出口")
				}
			}
			if len(groups) >= maxUserEgress {
				return personalInputError("每个用户最多 5 个自带出口")
			}
			g.OwnerPosition = len(groups) + 1
			port, e := freeTunnelPort(tx)
			if e != nil {
				return e
			}
			g.TunnelPort = port
		} else {
			g = groups[id]
			if g == nil {
				return gorm.ErrRecordNotFound
			}
		}
		if v := c.Query("v"); id != 0 && v != "" && v != personalRow(*g, 0).Version {
			return writeError{409, "出口配置已变更，请刷新后重试"}
		}
		old := *g
		if msg := req.apply(g); msg != "" {
			return personalInputError(msg)
		}
		if msg := validatePersonalFailover(g, groups); msg != "" {
			return personalInputError(msg)
		}
		if err := cfg.apply(g); err != nil {
			return err
		}
		if id == 0 {
			return tx.Create(g).Error
		}
		if err := archiveGroupChanges(tx, &old, g); err != nil {
			return err
		}
		return tx.Model(g).Where("owner_id=? AND type=?", u.ID, GroupOut).
			Select("Name", "Note", "TunnelProto", "OfflineDrain", "FailoverGroupID", "Config").Updates(g).Error
	})
	if personalWriteFailed(c, err) {
		return
	}
	nudgeAll()
	c.JSON(200, personalRow(*g, onlineCounts()[g.ID]))
}

func handleDeleteMyEgress(c *gin.Context) {
	g := ownedEgress(c)
	if g == nil {
		return
	}
	err := sessionTransaction(c, func(tx *gorm.DB) error {
		groups, err := lockedPersonalGroups(tx, g.OwnerID)
		if err != nil {
			return err
		}
		if groups[g.ID] == nil {
			return gorm.ErrRecordNotFound
		}
		deps, err := groupReferences(tx, g, true)
		if err != nil {
			return err
		}
		if deps != "" {
			return personalInputError(deps)
		}
		if err := tx.Model(&DeviceGroup{}).Where("owner_id=? AND type=? AND failover_group_id=?", g.OwnerID, GroupOut, g.ID).Update("failover_group_id", 0).Error; err != nil {
			return err
		}
		if err := removeGroupNodes(tx, []uint{g.ID}); err != nil {
			return err
		}
		return tx.Where("owner_id=? AND type=?", g.OwnerID, GroupOut).Delete(g).Error
	})
	if personalWriteFailed(c, err) {
		return
	}
	kickGroup(g.ID)
	nudgeAll()
	c.JSON(200, gin.H{"ok": true})
}

func handlePersonalToken(c *gin.Context) {
	g := ownedEgress(c)
	if g == nil {
		return
	}
	if writeFailed(c, resetSessionCredentials(c, g), "出口不存在或凭据已变更") {
		return
	}
	kickGroup(g.ID)
	nudgeAll()
	c.JSON(200, gin.H{"token": g.Token})
}

// 在同一事务内核对所有权和更新。包含其他人的组时整批拒绝。
func handlePersonalBatch(c *gin.Context) {
	var req struct {
		IDs []uint `json:"ids"`
	}
	if c.ShouldBindJSON(&req) != nil || len(req.IDs) == 0 || len(req.IDs) > maxUserEgress {
		fail(c, 400, "请选择设备组")
		return
	}
	uid := me(c).ID
	invalid := errors.New("所选设备组已变更或不可用")
	err := sessionTransaction(c, func(tx *gorm.DB) error {
		owned := func() *gorm.DB { return tx.Model(&DeviceGroup{}).Where("owner_id=? AND type=?", uid, GroupOut) }
		var n int64
		if err := owned().Where("id IN ?", req.IDs).Count(&n).Error; err != nil {
			return err
		}
		if int(n) != len(req.IDs) {
			return invalid
		}
		if c.Param("action") == "reset_traffic" {
			return owned().Where("id IN ?", req.IDs).Update("traffic_used", 0).Error
		}
		if c.Param("action") != "reorder" {
			return invalid
		}
		if err := owned().Count(&n).Error; err != nil {
			return err
		}
		if int(n) != len(req.IDs) {
			return invalid
		}
		for i, id := range req.IDs {
			if err := owned().Where("id=?", id).Update("owner_position", i+1).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, invalid) {
		fail(c, 400, invalid.Error())
		return
	}
	if !writeFailed(c, err, "出口不存在") {
		c.JSON(200, gin.H{"ok": true})
	}
}
