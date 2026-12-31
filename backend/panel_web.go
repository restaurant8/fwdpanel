package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const panelDomainsKey = "panel_extra_domains"

// 安装时的域名始终保留。网页只能为单机自动 HTTPS 增减附加入口，
// 不改监听端口、默认节点地址、服务文件和手工证书。不同主机不能共享入口策略。
type webDomainList struct {
	Base     panelDomains `json:"base"`
	Extra    panelDomains `json:"extra"`
	Revision uint64       `json:"revision"`
	hosts    panelDomains
}

type panelWebsite struct {
	access  string
	cluster bool
	start   time.Time
	active  atomic.Pointer[webDomainList]
}

var panelWeb *panelWebsite

func newPanelWeb(base panelDomains, manual, cluster bool) *panelWebsite {
	w := &panelWebsite{start: time.Now(), cluster: cluster, access: "http"}
	if manual {
		w.access = "manual"
	} else if len(base) > 0 {
		w.access = "auto"
	}
	w.active.Store(&webDomainList{Base: base, Extra: panelDomains{}, hosts: base})
	if !w.canEdit() {
		return w
	}
	var row KV
	if err := db.Where(&KV{Key: panelDomainsKey}).Take(&row).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			log.Print("暂时无法读取网页附加域名，保留安装入口")
		}
		return w
	}
	var saved webDomainList
	if json.Unmarshal([]byte(row.Value), &saved) != nil || !saved.validate() {
		log.Print("附加域名配置异常或安装域名已变更，仅启用安装入口")
		return w
	}
	if !slices.Equal(saved.Base, base) {
		// -admin 保留所有原安装域名。完整替换部署时不继承不相关的附加入口。
		for _, host := range saved.Base {
			if !slices.Contains(base, host) {
				return w
			}
		}
		saved.Base = base
		saved.Extra = slices.DeleteFunc(saved.Extra, func(host string) bool { return slices.Contains(base, host) })
		if !saved.validate() {
			log.Print("安装域名与网页附加域名合计超过上限，请核对备用地址")
			return w
		}
	}
	w.active.Store(&saved)
	return w
}

func (w *panelWebsite) canEdit() bool { return w.access == "auto" && !w.cluster }

func (d *webDomainList) validate() bool {
	// 换管理域名后，保留原有域名可能暂时超过新增上限。两组都独立校验，
	// 只允许继续移除，合计低于上限后才能再添加。
	if len(d.Base) == 0 || len(d.Extra) >= maxPanelDomains {
		return false
	}
	for _, list := range []panelDomains{d.Base, d.Extra} {
		names, err := parsePanelDomains(strings.Join(list, ","))
		if err != nil || !slices.Equal(names, list) {
			return false
		}
	}
	for _, host := range d.Extra {
		if slices.Contains(d.Base, host) {
			return false
		}
	}
	d.hosts = append(slices.Clone(d.Base), d.Extra...)
	return true
}

func (w *panelWebsite) domains() panelDomains { return w.active.Load().hosts }

func (w *panelWebsite) checkCertificateHost(_ context.Context, host string) error {
	if !slices.Contains(w.domains(), strings.ToLower(host)) {
		return errors.New("未配置此面板证书域名")
	}
	return nil
}

// 当前请求、已下发的通信地址和在线节点都优先于撤销入口。
// 这无法覆盖已离线且从未上报的节点，网页会在删除前再次提示。
func panelHostBusy(host, current string) bool {
	same := func(raw string) bool {
		// 仅比较已经标准化的站点和 Host，不在节点锁内解析 URL 或查库。
		if _, rest, ok := strings.Cut(raw, "://"); ok {
			raw = rest
		}
		name, _, _ := strings.Cut(raw, ":")
		return strings.EqualFold(name, host)
	}
	p := currentAddress()
	if same(current) || same(installOrigin()) || slices.ContainsFunc(p.Backups, same) {
		return true
	}
	hubMu.Lock()
	for _, n := range hub {
		if same(n.panelHost) {
			hubMu.Unlock()
			return true
		}
	}
	hubMu.Unlock()
	liveMu.Lock()
	defer liveMu.Unlock()
	for _, n := range live {
		if same(n.PanelURL) || n.Backup != nil && same(n.Backup.Primary) {
			return true
		}
	}
	return false
}

func (w *panelWebsite) edit(c *gin.Context) bool {
	if !w.canEdit() {
		fail(c, 409, "仅支持单机自动 HTTPS 面板在线管理附加域名")
		return false
	}
	var req struct {
		Action   string  `json:"action"`
		Name     string  `json:"name"`
		Revision *uint64 `json:"revision"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 2048))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.Revision == nil || req.Action != "add" && req.Action != "remove" {
		fail(c, 400, "请指定要添加或移除的域名")
		return false
	}
	names, err := parsePanelDomains(req.Name)
	if err != nil || len(names) != 1 {
		fail(c, 400, "请只填写一个完整域名，不含协议、端口、路径或通配符")
		return false
	}
	name := names[0]
	addressWrite.Lock()
	defer addressWrite.Unlock()
	next := *w.active.Load()
	if *req.Revision != next.Revision {
		fail(c, 409, "入口已变更，请刷新后重新操作")
		return false
	}
	next.Extra = slices.Clone(next.Extra)
	if req.Action == "add" {
		if len(next.Base)+len(next.Extra) >= maxPanelDomains {
			fail(c, 400, "面板入口已达上限。原有入口继续有效，请先移除闲置的网页附加域名")
			return false
		}
		next.Extra = append(next.Extra, name)
	} else {
		i := slices.Index(next.Extra, name)
		if i < 0 {
			fail(c, 400, "只能移除网页添加的域名")
			return false
		}
		if panelHostBusy(name, c.Request.Host) {
			fail(c, 409, "当前网页或节点仍在使用该域名。请先从其他入口登录，并核对主备地址和节点迁移状态")
			return false
		}
		next.Extra = slices.Delete(next.Extra, i, i+1)
	}
	if !next.validate() {
		fail(c, 400, "域名重复或超出面板允许的域名数量")
		return false
	}
	next.Revision++
	body, _ := json.Marshal(next)
	if err := adminWrite(c, func(tx *gorm.DB) error { return tx.Save(&KV{Key: panelDomainsKey, Value: string(body)}).Error }); err != nil {
		var input writeError
		if errors.As(err, &input) {
			fail(c, input.code, input.message)
		} else {
			fail(c, 503, "保存域名失败，原入口保持不变")
		}
		return false
	}
	w.active.Store(&next)
	return true
}

func handlePanelWeb(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	w := panelWeb
	if w == nil {
		fail(c, 503, "暂时无法读取面板入口")
		return
	}
	if c.Request.Method == http.MethodPut && !w.edit(c) {
		return
	}
	d := w.active.Load()
	c.JSON(200, gin.H{
		"access": w.access, "ha": w.cluster, "started_at": w.start, "database": db.Dialector.Name(),
		"editable": w.canEdit(), "base": d.Base, "extra": d.Extra, "revision": d.Revision, "limit": maxPanelDomains,
	})
}
