package main

import (
	"encoding/json"
	"fmt"
	"net"
	"strings"
)

// 只接收可以明确转换为独立 TLS 的导出字段。也用于识别存量的共享端口配置。
type tlsImportFields struct {
	SharedType  *int            `json:"shared_type"`
	ParentPort  json.RawMessage `json:"parent_port"`
	SharedUID   json.RawMessage `json:"shared_uid"`
	SharePort   json.RawMessage `json:"share_port"`
	UID         json.RawMessage `json:"uid"`
	OriginFetch *int            `json:"origin_fetch"`
	Shaping     []int           `json:"shaping"`
}

func (v tlsImportFields) apply(t *ruleTLS) error {
	if (t.Mode != tlsOff && t.Mode != tlsStandalone) ||
		(v.SharedType != nil && (*v.SharedType != 0 || t.Mode != tlsStandalone)) ||
		v.ParentPort != nil || v.SharedUID != nil || v.SharePort != nil || v.UID != nil {
		return fmt.Errorf("不支持共享 TLS 端口或未知模式，请改为独立 TLS 入站")
	}
	if v.Shaping != nil {
		if t.Shape != nil || t.Mode != tlsStandalone {
			return fmt.Errorf("请在独立 TLS 规则中仅指定 shape 或 shaping 之一")
		}
		t.Shape = v.Shaping
	}
	if v.OriginFetch == nil {
		return nil
	}
	if t.Mode != tlsStandalone || t.OriginTLS || t.OriginName != "" {
		return fmt.Errorf("tls.origin_fetch 与当前 TLS 配置冲突")
	}
	switch *v.OriginFetch {
	case 0:
	case 3:
		names := t.sniList()
		if t.EmptySNI || t.ForceEmptySNI || len(names) != 1 || strings.ContainsAny(names[0], "* /\\:") || net.ParseIP(names[0]) != nil {
			return fmt.Errorf("tls.origin_fetch=3 需要单一固定 SNI，请核对回源证书域名后指定 origin_tls 和 origin_name")
		}
		t.OriginTLS, t.OriginName = true, names[0]
	case 1, 2:
		return fmt.Errorf("tls.origin_fetch=%d 需要跳过回源证书校验，请改为校验证书的 TLS 回源", *v.OriginFetch)
	default:
		return fmt.Errorf("不支持的 tls.origin_fetch")
	}
	return nil
}
