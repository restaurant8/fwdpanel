package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/acme/autocert"
	"golang.org/x/net/idna"
)

// 同一套服务的别名。首项为管理入口，第二项给节点，后续项允许旧地址平滑过渡。
// 只在进程启动时赋值。没有独立节点域名时由前端继续使用当前访问地址。
var defaultNodeBaseURL string

type panelDomains []string

const maxPanelDomains = 8

func parsePanelDomains(raw string) (panelDomains, error) {
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) > maxPanelDomains {
		return nil, fmt.Errorf("domain 最多可设置 %d 个域名", maxPanelDomains)
	}
	domains := make(panelDomains, 0, len(parts))
	for i, part := range parts {
		name, err := idna.Lookup.ToASCII(strings.Trim(part, " \t"))
		labels := strings.Split(name, ".")
		last := labels[len(labels)-1]
		// 浏览器也会把十六进制和缩写的地址解释成 IP。
		numeric := strings.Trim(last, "0123456789") == "" ||
			strings.HasPrefix(last, "0x") && strings.Trim(last[2:], "0123456789abcdef") == ""
		if err != nil || len(name) > 253 || len(labels) < 2 || last == "localhost" || numeric {
			return nil, fmt.Errorf("domain 第 %d 项需要完整 DNS 域名，如 panel.example.com，不能使用 IP 或空项", i+1)
		}
		for _, label := range labels {
			if !domainPart.MatchString(label) {
				return nil, fmt.Errorf("domain 第 %d 项格式无效，请仅填写域名，去掉协议、端口、路径和通配符", i+1)
			}
		}
		if slices.Contains(domains, name) {
			return nil, fmt.Errorf("domain 第 %d 项与前面域名重复", i+1)
		}
		domains = append(domains, name)
	}
	return domains, nil
}

func (d panelDomains) nodeURL(listen string, manual bool) (string, error) {
	if len(d) < 2 {
		return "", nil
	}
	host := d[1]
	if manual {
		_, port, err := net.SplitHostPort(listen)
		n, parseErr := strconv.ParseUint(port, 10, 16)
		if err != nil || parseErr != nil || n == 0 {
			return "", errors.New("使用手工证书和多个域名时，listen 需包含有效端口，例如 :443")
		}
		if n != 443 {
			host = net.JoinHostPort(host, strconv.FormatUint(n, 10))
		}
	}
	return "https://" + host, nil
}

func (d panelDomains) manager(cache autocert.Cache) *autocert.Manager {
	return &autocert.Manager{
		Prompt: autocert.AcceptTOS, HostPolicy: autocert.HostWhitelist(d...), Cache: cache,
	}
}

// 对 TLS 握手（含已缓存证书和 ACME 的 TLS-ALPN 挑战）以及每一次 HTTP
// 请求分别限制域名。旧域名从列表移除后，已有的证书不能使它继续提供服务。
func (d panelDomains) restrictTLS(cfg *tls.Config) *tls.Config {
	return restrictPanelTLS(cfg, func() panelDomains { return d })
}

func restrictPanelTLS(cfg *tls.Config, current func() panelDomains) *tls.Config {
	cfg.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if !slices.Contains(current(), strings.ToLower(hello.ServerName)) {
			return nil, errors.New("未配置此面板 TLS 域名")
		}
		return nil, nil
	}
	return cfg
}

func (d panelDomains) manualTLS(certFile, keyFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("无法加载面板 tls-cert 和 tls-key: %w", err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("面板 tls-cert 证书格式错误: %w", err)
	}
	if now := time.Now(); now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		return nil, errors.New("手工证书 tls-cert 尚未生效或已过期，请检查系统时间和证书有效期")
	}
	if len(leaf.ExtKeyUsage)+len(leaf.UnknownExtKeyUsage) > 0 &&
		!slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageAny) &&
		!slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
		return nil, errors.New("手工证书 tls-cert 未授权用于 TLS 服务端")
	}
	for _, host := range d {
		if leaf.VerifyHostname(host) != nil {
			return nil, fmt.Errorf("手工证书 tls-cert 未覆盖域名 %s，请先更新证书或调整 domain 列表", host)
		}
	}
	return d.restrictTLS(&tls.Config{Certificates: []tls.Certificate{cert}}), nil
}

// autocert 的 HTTP 跳转不会自行检查 HostPolicy。先验证 Host，再让它处理
// 挑战或同域 HTTPS 跳转；不采用客户端提供的转发头、外部主机或端口。
func (d panelDomains) guard(next http.Handler) http.Handler {
	return guardPanelHosts(next, func() panelDomains { return d })
}

func guardPanelHosts(next http.Handler, current func() panelDomains) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, port, hasPort := strings.Cut(r.Host, ":")
		host = strings.ToLower(host)
		if hasPort {
			n, err := strconv.ParseUint(port, 10, 16)
			if err != nil || n == 0 {
				http.Error(w, "请求端口无效", http.StatusBadRequest)
				return
			}
		}
		if !slices.Contains(current(), host) {
			http.Error(w, "未配置此面板域名", http.StatusMisdirectedRequest)
			return
		}
		if r.TLS == nil {
			if r.URL.Opaque != "" || !strings.HasPrefix(r.URL.EscapedPath(), "/") {
				http.Error(w, "请求路径无效", http.StatusBadRequest)
				return
			}
			r = r.WithContext(r.Context())
			r.Host = host
		}
		next.ServeHTTP(w, r)
	})
}
