package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// A dedicated address changes newly generated commands. Only explicitly selected
// nodes are invited to move, even when the installer's second domain changes.
type nodeAddressPolicy struct {
	URL      string   `json:"url"`
	Backups  []string `json:"backups"`
	Nodes    []uint   `json:"nodes"`
	Revision uint64   `json:"revision"`
}

var addressPolicy atomic.Pointer[nodeAddressPolicy]
var addressWrite sync.Mutex

func loadNodeAddress() {
	if err := refreshNodeAddress(context.Background()); err != nil {
		addressPolicy.Store(&nodeAddressPolicy{})
	}
}

func refreshNodeAddress(ctx context.Context) error {
	var p nodeAddressPolicy
	var kv KV
	err := db.WithContext(ctx).Where(&KV{Key: "node_address"}).First(&kv).Error
	if err == nil {
		if err = json.Unmarshal([]byte(kv.Value), &p); err != nil {
			return err
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if p.URL != "" && cleanPanelOrigin(p.URL, false) != p.URL {
		return errors.New("节点通信地址异常")
	}
	var valid bool
	p.Backups, valid = cleanBackups(p.Backups, p.URL)
	if !valid {
		return errors.New("备用通信地址异常")
	}
	addressPolicy.Store(&p)
	return nil
}
func currentAddress() *nodeAddressPolicy {
	if p := addressPolicy.Load(); p != nil {
		return p
	}
	return &nodeAddressPolicy{}
}
func installOrigin() string {
	if target := currentAddress().URL; target != "" {
		return target
	}
	return defaultNodeBaseURL
}

func cleanPanelOrigin(raw string, allowHTTP bool) string {
	if len(raw) == 0 || len(raw) > 320 || strings.ContainsAny(raw, "@#?%\\,\r\n\t ") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.Path != "" && u.Path != "/" || strings.HasSuffix(u.Host, ":") {
		return ""
	}
	if u.Scheme != "https" && (!allowHTTP || u.Scheme != "http") {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if strings.HasPrefix(u.Host, "[") != strings.Contains(host, ":") {
		return ""
	}
	if net.ParseIP(host) == nil {
		last := host[strings.LastIndexByte(host, '.')+1:]
		if len(host) > 253 || strings.Trim(last, "0123456789") == "" ||
			strings.HasPrefix(last, "0x") && strings.Trim(last[2:], "0123456789abcdef") == "" {
			return ""
		}
		for _, part := range strings.Split(host, ".") {
			if len(part) > 63 || len(part) == 0 || part[0] == '-' || part[len(part)-1] == '-' {
				return ""
			}
			for _, ch := range part {
				if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
					return ""
				}
			}
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 || port[0] == '0' {
			return ""
		}
		if !(u.Scheme == "https" && port == "443" || u.Scheme == "http" && port == "80") {
			return u.Scheme + "://" + net.JoinHostPort(host, port)
		}
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return u.Scheme + "://" + host
}

type panelMove struct {
	URL       string `json:"url"`
	Challenge string `json:"challenge"`
	Proof     string `json:"proof"`
}

func moveTarget(p *nodeAddressPolicy, id uint, host string) bool {
	_, selected := slices.BinarySearch(p.Nodes, id)
	return selected && p.URL != "" && cleanPanelOrigin("https://"+host, false) == p.URL
}

// Fresh per-process challenges. Never use the group token as a probe key.
// A restart invalidates outstanding challenges. A normal sync can issue a new one.
var addressProofKey = func() []byte { key := make([]byte, 32); rand.Read(key); return key }()

func addressMAC(label string, p *nodeAddressPolicy, raw []byte) []byte {
	mac := hmac.New(sha256.New, addressProofKey)
	mac.Write([]byte(label + "\x00" + p.URL + "\x00"))
	mac.Write(binary.BigEndian.AppendUint64(nil, p.Revision))
	mac.Write(raw)
	return mac.Sum(nil)
}
func newPanelMove(p *nodeAddressPolicy, id uint, current, status string, now time.Time) *panelMove {
	if p.URL == "" || current == "" || current == p.URL || status == "manual" {
		return nil
	}
	if _, ok := slices.BinarySearch(p.Nodes, id); !ok {
		return nil
	}
	raw := make([]byte, 32)
	binary.BigEndian.PutUint64(raw, uint64(now.Unix()))
	rand.Read(raw[8:16])
	copy(raw[16:], addressMAC("request", p, raw[:16]))
	return &panelMove{URL: p.URL, Challenge: hex.EncodeToString(raw), Proof: hex.EncodeToString(addressMAC("response", p, raw))}
}

// A valid response may only be obtained once. Check the timestamp and MAC
// before allocating space, and bound memory even during large simultaneous moves.
var consumedProbes = struct {
	sync.Mutex
	seen      map[string]int64
	lastSweep int64
}{seen: make(map[string]int64)}

func consumeProbe(tag string, issued, now int64) bool {
	consumedProbes.Lock()
	defer consumedProbes.Unlock()
	if consumedProbes.lastSweep != now {
		consumedProbes.lastSweep = now
		for k, expiry := range consumedProbes.seen {
			if now > expiry {
				delete(consumedProbes.seen, k)
			}
		}
	}
	if _, used := consumedProbes.seen[tag]; used || len(consumedProbes.seen) >= 65536 {
		return false
	}
	consumedProbes.seen[tag] = issued + 60
	return true
}

// The node sends only a short-lived challenge to the new address. A wrong
// server receives neither credentials nor the expected proof. No redirects.
func handleCheckOrigin(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	p := currentAddress()
	var probe struct {
		Challenge string `json:"challenge"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 512)
	if p.URL == "" || cleanPanelOrigin("https://"+c.Request.Host, false) != p.URL || c.ShouldBindJSON(&probe) != nil || len(probe.Challenge) != 64 {
		c.Status(403)
		return
	}
	raw, err := hex.DecodeString(probe.Challenge)
	if err != nil || len(raw) != 32 || !hmac.Equal(raw[16:], addressMAC("request", p, raw[:16])[:16]) {
		c.Status(403)
		return
	}
	issued := int64(binary.BigEndian.Uint64(raw))
	if now := time.Now().Unix(); issued > now || now-issued > 60 || !consumeProbe(string(raw), issued, now) {
		c.Status(403)
		return
	}
	c.JSON(200, gin.H{"proof": hex.EncodeToString(addressMAC("response", p, raw))})
}

func cleanMoveStatus(s string) string {
	switch s {
	case "moved", "manual", "pending", "failed":
		return s
	}
	return ""
}

type nodeAddressRow struct {
	ID        uint          `json:"id"`
	Group     uint          `json:"group_id"`
	Name      string        `json:"name"`
	Online    bool          `json:"online"`
	Connected bool          `json:"connected"`
	URL       string        `json:"url"`
	Status    string        `json:"status"`
	Backup    *backupReport `json:"backup,omitempty"`
}

func handleAdminNodeAddress(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if c.Request.Method == http.MethodPut {
		var p nodeAddressPolicy
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 128<<10)
		if c.ShouldBindJSON(&p) != nil || len(p.Nodes) > 5000 {
			fail(c, 400, "请选择至多 5000 台节点")
			return
		}
		raw := strings.TrimSpace(p.URL)
		p.URL = cleanPanelOrigin(raw, false)
		if p.URL == "" && (raw != "" || len(p.Nodes) != 0) {
			fail(c, 400, "请填写完整 HTTPS 地址，可带端口，不含凭据、路径或参数")
			return
		}
		slices.Sort(p.Nodes)
		p.Nodes = slices.Compact(p.Nodes)
		for i := 0; i < len(p.Nodes); i += 400 {
			ids := p.Nodes[i:min(i+400, len(p.Nodes))]
			var n int64
			if dbFail(c, db.Model(&Node{}).Where("id IN ?", ids).Count(&n).Error) {
				return
			}
			if n != int64(len(ids)) {
				fail(c, 400, "所选节点已变化，请刷新")
				return
			}
		}
		previous := currentAddress()
		if p.Backups == nil {
			// Older management clients did not send this field.
			p.Backups = previous.Backups
		}
		primary := p.URL
		if primary == "" {
			primary = defaultNodeBaseURL
		}
		var ok bool
		p.Backups, ok = cleanBackups(p.Backups, primary)
		if !ok {
			fail(c, 400, "最多填写 5 个不同的 HTTPS 备用地址，不可重复主地址，不能包含路径、凭据或参数")
			return
		}
		addressWrite.Lock()
		if p.Revision != currentAddress().Revision || p.Revision != previous.Revision {
			addressWrite.Unlock()
			fail(c, 409, "设置已变更，请刷新后重新选择")
			return
		}
		p.Revision++
		body, _ := json.Marshal(p)
		err := db.Save(&KV{Key: "node_address", Value: string(body)}).Error
		if err == nil {
			addressPolicy.Store(&p)
		}
		addressWrite.Unlock()
		if dbFail(c, err) {
			return
		}
		if len(p.Nodes) > 0 || len(previous.Backups) > 0 || len(p.Backups) > 0 {
			nudgeAll()
		}
	}
	var nodes []Node
	if dbFail(c, db.Select("id", "name", "group_id", "last_seen").Order("group_id, id").Find(&nodes).Error) {
		return
	}
	rows := make([]nodeAddressRow, 0, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		live := getLive(n.ID)
		conn := getNodeConnection(n.ID)
		connected := conn != nil
		if connected && strings.HasPrefix(live.PanelURL, "https://") {
			connected = cleanPanelOrigin("https://"+conn.panelHost, false) == live.PanelURL
		}
		rows = append(rows, nodeAddressRow{ID: n.ID, Group: n.GroupID, Name: n.Name, Online: n.online(), Connected: connected, URL: live.PanelURL, Status: live.PanelMoveStatus, Backup: live.Backup})
	}
	c.JSON(200, gin.H{"policy": currentAddress(), "default_url": defaultNodeBaseURL, "devices": rows})
}
