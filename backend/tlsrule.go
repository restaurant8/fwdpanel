package main

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// TLS 入站：由入口终结 TLS，再把里面的明文流量按规则转发。
//
//	0 未开启
//	1 独立规则：这条规则自己的端口监听 TLS
const (
	tlsOff = iota
	tlsStandalone
)

type ruleTLS struct {
	Mode int `json:"mode"`
	// 独立规则：只接受带有这些 SNI 的连接，多个用逗号分隔
	SNI string `json:"sni,omitempty"`
	// 独立规则：不校验 SNI；force_empty_sni 再加上"拒绝带 SNI 的连接"
	EmptySNI      bool `json:"empty_sni,omitempty"`
	ForceEmptySNI bool `json:"force_empty_sni,omitempty"`
	// ALPN 不为空时，只接受支持其中之一的客户端
	ALPN []string `json:"alpn,omitempty"`
	// 证书和私钥（PEM）。留空则使用节点自动生成的自签证书
	Cert       string `json:"cert,omitempty"`
	Key        string `json:"key,omitempty"`
	OriginTLS  bool   `json:"origin_tls,omitempty"`
	OriginName string `json:"origin_name,omitempty"`
	Shape      []int  `json:"shape,omitempty"`
}

// 两种 PEM 表示均可导入，存储时归一为字符串。
func (t *ruleTLS) UnmarshalJSON(raw []byte) error {
	type plain ruleTLS
	var v struct {
		*plain
		tlsImportFields
		Cert json.RawMessage `json:"cert"`
		Key  json.RawMessage `json:"key"`
	}
	// 文档示例只含 tls.sni、cert 等字段。显式 mode:0 仍表示关闭。
	t.Mode = tlsStandalone
	v.plain = (*plain)(t)
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	if err := v.tlsImportFields.apply(t); err != nil {
		return err
	}
	for k, data := range map[*string]json.RawMessage{&t.Cert: v.Cert, &t.Key: v.Key} {
		if len(data) == 0 {
			continue
		}
		if err := json.Unmarshal(data, k); err != nil {
			var lines []string
			if json.Unmarshal(data, &lines) != nil {
				return fmt.Errorf("证书或私钥格式错误")
			}
			*k = strings.Join(lines, "\n")
		}
	}
	return nil
}

func (t *ruleTLS) sniList() []string {
	var out []string
	for _, s := range strings.Split(t.SNI, ",") {
		if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (r *Rule) AfterFind(*gorm.DB) error {
	r.TLS, r.TLSUnsupported = nil, false
	if r.TLSConfig != "" {
		var t ruleTLS
		// 读取时隔离旧规则，不改写原记录，不能把无法识别的 TLS 降级为普通转发。
		if json.Unmarshal([]byte(r.TLSConfig), &t) != nil || t.Mode != tlsStandalone || (!t.EmptySNI && len(t.sniList()) == 0) {
			r.TLSUnsupported, r.Paused = true, true
		} else {
			r.TLS = &t
		}
	}
	return nil
}

// checkRuleTLS 校验规则的 TLS 入站设置。in 是入口组，owner 是规则的主人。
func checkRuleTLS(t *ruleTLS, in *DeviceGroup, owner *User) error {
	policy := in.cfg().TLSInboundPolicy
	mode := tlsOff
	if t != nil {
		mode = t.Mode
	}
	if policy >= 1 && mode == tlsOff {
		return fmt.Errorf("入口「%s」只允许 TLS 入站规则", in.Name)
	}
	if policy == 2 && !owner.Admin {
		return fmt.Errorf("入口「%s」只允许管理员配置 TLS 入站", in.Name)
	}
	if t != nil {
		if t.OriginName != "" && !t.OriginTLS {
			return fmt.Errorf("请先启用 TLS 回源")
		}
		for _, v := range t.Shape {
			switch v {
			case 1, 2, 3, 4, 2000:
			default:
				return fmt.Errorf("未知整流选项 %d", v)
			}
		}
	}
	switch mode {
	case tlsOff:
		if t != nil && t.OriginTLS {
			return fmt.Errorf("TLS 回源需要独立 TLS 入站")
		}
		return nil
	case tlsStandalone:
		if !t.EmptySNI && len(t.sniList()) == 0 {
			return fmt.Errorf("TLS 入站: 请填写 SNI，或开启「不校验 SNI」")
		}
		if t.ForceEmptySNI && !t.EmptySNI {
			return fmt.Errorf("TLS 入站: 「拒绝带 SNI 的连接」需要同时开启「不校验 SNI」")
		}
	default:
		return fmt.Errorf("TLS 入站: 模式取值错误")
	}
	if (t.Cert == "") != (t.Key == "") {
		return fmt.Errorf("TLS 入站: 证书和私钥要么都填，要么都不填")
	}
	if t.Cert != "" {
		if _, err := tls.X509KeyPair([]byte(t.Cert), []byte(t.Key)); err != nil {
			return fmt.Errorf("TLS 入站: 证书或私钥无效: %v", err)
		}
	}
	return nil
}
