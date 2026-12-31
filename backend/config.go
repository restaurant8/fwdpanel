package main

import (
	"errors"
	"flag"
	"fmt"
	"gorm.io/gorm"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-yaml"
)

// 配置键与命令行选项共用 flag 的类型转换。命令行显式给出的值优先。
func loadPanelConfig(fs *flag.FlagSet, path string) error {
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && !explicit["config"] && !explicit["c"] {
		return nil
	}
	if err != nil {
		return err
	}
	var values map[string]any
	if err = yaml.Unmarshal(raw, &values); err != nil {
		// The YAML parser includes adjacent source lines in syntax errors.
		return errors.New("无法解析面板配置文件，请检查 YAML 语法和缩进")
	}
	aliases := map[string]string{
		"proxy-protocol-from": "proxy-protocol-from",
		"ha-id":               "ha-id",
		"database-path":       "db", "html-path": "web", "listen": "listen",
		"max-open-connection": "max-open-connection", "max-idle-connection": "max-idle-connection",
		"disable-queue": "disable-queue", "disable-gzip": "disable-gzip",
		"tls-cert": "tls-cert", "tls-key": "tls-key", "offline-node-time": "offline-node-time",
		"offline-node-retention-time": "offline-node-retention", "default-rate-limit": "login-rate",
		"user-rate-limit": "user-rate", "allow-register": "allow-register", "domain": "domain",
	}
	for k, v := range values {
		if k == "key" {
			continue
		} // 不使用外部授权码
		name, ok := aliases[k]
		if !ok {
			return fmt.Errorf("未知面板配置项 %q", k)
		}
		if explicit[name] {
			continue
		}
		value := fmt.Sprint(v)
		if name == "domain" {
			switch domains := v.(type) {
			case string:
				value = domains
			case []any:
				if len(domains) == 0 {
					return errors.New("domain 列表不能为空，禁用域名请移除此配置项")
				}
				names := make([]string, len(domains))
				for i, item := range domains {
					host, ok := item.(string)
					if !ok || host == "" || strings.Contains(host, ",") {
						return fmt.Errorf("domain 列表第 %d 项需填写一个域名", i+1)
					}
					names[i] = host
				}
				value = strings.Join(names, ",")
			default:
				return errors.New("domain 需填写域名列表或用英文逗号分隔的字符串")
			}
		}
		if name == "user-rate" || name == "login-rate" {
			m, ok := v.(map[string]any)
			if !ok {
				return fmt.Errorf("%s 需包含 rate 和 limit", k)
			}
			secs, e1 := strconv.Atoi(fmt.Sprint(m["rate"]))
			n, e2 := strconv.Atoi(fmt.Sprint(m["limit"]))
			if e1 != nil || e2 != nil || secs < 1 || n < 1 {
				return fmt.Errorf("%s 的 rate 和 limit 需为正整数", k)
			}
			value = fmt.Sprintf("%d/%d", n, secs)
		}
		if err = fs.Set(name, value); err != nil {
			return fmt.Errorf("配置项 %s 格式错误", k)
		}
	}
	return nil
}

func (p *pushConfig) retentionFor(group uint, fallback int) int {
	if o, ok := p.Overrides[fmt.Sprint(group)]; ok && o.KeepOn {
		fallback = o.Keep
	} else if p.KeepOn {
		fallback = p.Keep
	}
	if fallback <= 0 {
		return 0
	}
	return max(600, fallback)
}
func pruneOfflineNodes(retention int) {
	cfg := loadPush()
	var groups []uint
	db.Model(&Node{}).Distinct("group_id").Pluck("group_id", &groups)
	var removed int64
	for _, id := range groups {
		keep := cfg.retentionFor(id, retention)
		if keep <= 0 {
			continue
		}
		age := max(nodeOnlineWindow, time.Duration(keep)*time.Second)
		var n int64
		if err := db.Transaction(func(tx *gorm.DB) error {
			var err error
			n, err = pruneNodeRows(tx, time.Now().Add(-age), id, 0)
			return err
		}); err == nil {
			removed += n
		}
	}
	if removed > 0 {
		nudgeAll()
	}
}
