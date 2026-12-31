package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

// 节点指纹的信任来源必须是已校验证书的面板，或本机回环面板。
func trustedPanelURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return u.Scheme == "https" || (u.Scheme == "http" && (strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback()))
}

// 显式使用代理时，即便写的是回环地址，也不能假定明文响应来自本机。
func trustedIdentitySource(raw string) bool {
	if !trustedPanelURL(raw) {
		return false
	}
	if env.proxy == nil || strings.HasPrefix(strings.ToLower(raw), "https://") {
		return true
	}
	req, err := http.NewRequest(http.MethodPost, raw, nil)
	if err != nil {
		return false
	}
	proxy, err := env.proxy(req)
	return err == nil && proxy == nil
}

func configurePanel(raw string, enable bool, query string, legacy bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("面板地址应为 http 或 https 的完整 URL，不含账号、参数或锚点")
	}
	env.ech = ""
	if enable {
		if u.Scheme != "https" || net.ParseIP(u.Hostname()) != nil {
			return errors.New("ECH 需要使用 HTTPS 面板域名")
		}
		if query == "" {
			query = u.Hostname()
		}
		if _, ok := dns.IsDomainName(query); !ok || net.ParseIP(query) != nil || strings.ContainsAny(query, " /:@?#") || query == "." {
			return errors.New("ECH 查询域名无效")
		}
		env.ech = dns.Fqdn(query)
	}
	if u.Scheme == "http" && !strings.EqualFold(u.Hostname(), "localhost") && !net.ParseIP(u.Hostname()).IsLoopback() && os.Getenv("INSECURE") != "1" {
		if !legacy {
			return errors.New("非本机面板默认要求 HTTPS，HTTP 会明文发送对接凭据")
		}
		log.Print("旧版 -panel 正使用明文 HTTP，建议将面板升级至 HTTPS")
	}
	return nil
}

// 仅在同一面板内跟随跳转。不能将节点凭据和流量明细重发到明文地址或其他主机。
func newPanelClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout, Transport: panelTransport(env.proxy, env.ech),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("面板重定向次数过多")
			}
			prev := via[len(via)-1].URL
			if (prev.Scheme == "https" && req.URL.Scheme != "https") || !strings.EqualFold(prev.Host, req.URL.Host) || req.URL.User != nil {
				return errors.New("面板重定向修改了主机、端口、凭据或降低了安全性")
			}
			return nil
		},
	}
}

type proxyFunc = func(*http.Request) (*url.URL, error)

// HTTPS 记录的 ech 参数直接交给标准库。保持证书和主机名验证，拒绝静默降级。
func echTLS(ctx context.Context, name string) (*tls.Config, time.Duration, error) {
	if name == "" {
		return nil, 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cfg, err := dns.ClientConfigFromFile("/etc/resolv.conf")
	if err != nil {
		return nil, 0, err
	}
	var servers []string
	for _, host := range cfg.Servers {
		servers = append(servers, net.JoinHostPort(host, cfg.Port))
	}
	return resolveECH(ctx, servers, name)
}

func resolveECH(ctx context.Context, servers []string, name string) (*tls.Config, time.Duration, error) {
	var last error
	for _, server := range servers {
		data, ttl, err := lookupECH(ctx, server, name)
		if err == nil {
			return &tls.Config{MinVersion: tls.VersionTLS13, EncryptedClientHelloConfigList: data}, ttl, nil
		}
		last = err
		if ctx.Err() != nil {
			break
		}
	}
	if last == nil {
		last = errors.New("无系统 DNS 服务器")
	}
	return nil, 0, fmt.Errorf("查询 %s 的 ECH 配置失败: %w", name, last)
}

func lookupECH(ctx context.Context, server, name string) ([]byte, time.Duration, error) {
	client := dns.Client{Timeout: 2 * time.Second}
	seen := map[string]bool{}
	ttl := time.Hour
	for depth := 0; depth < 6; depth++ {
		name = dns.CanonicalName(name)
		if seen[name] {
			return nil, 0, errors.New("DNS 别名循环")
		}
		seen[name] = true
		query := new(dns.Msg)
		query.SetQuestion(name, dns.TypeHTTPS)
		query.SetEdns0(1232, false)
		msg, _, err := client.ExchangeContext(ctx, query, server)
		if err == nil && msg.Truncated {
			tcp := dns.Client{Net: "tcp", Timeout: 2 * time.Second}
			msg, _, err = tcp.ExchangeContext(ctx, query, server)
		}
		if err != nil {
			return nil, 0, err
		}
		if msg.Rcode != dns.RcodeSuccess || msg.Truncated {
			return nil, 0, fmt.Errorf("DNS 响应不可用，返回码 %d", msg.Rcode)
		}
		var alias string
		priority := 65536
		var data []byte
		for _, rr := range msg.Answer {
			if dns.CanonicalName(rr.Header().Name) != name || rr.Header().Class != dns.ClassINET {
				continue
			}
			ttl = min(ttl, time.Duration(rr.Header().Ttl)*time.Second)
			switch r := rr.(type) {
			case *dns.CNAME:
				alias = r.Target
			case *dns.HTTPS:
				if r.Priority == 0 {
					alias = r.Target
					continue
				}
				if int(r.Priority) >= priority {
					continue
				}
				for _, v := range r.Value {
					if ech, ok := v.(*dns.SVCBECHConfig); ok && len(ech.ECH) > 2 {
						data = ech.ECH
						priority = int(r.Priority)
					}
				}
			}
		}
		if len(data) > 0 {
			return data, ttl, nil
		}
		if alias == "" || alias == "." {
			return nil, 0, errors.New("HTTPS 记录未提供 ECH 参数")
		}
		name = alias
	}
	return nil, 0, errors.New("DNS 别名层数过多")
}

type panelRoundTripper struct {
	proxy    proxyFunc
	query    string
	mu       sync.Mutex
	selected *url.URL
	plain    bool
	expires  time.Time
	current  *http.Transport
}

func panelTransport(proxy proxyFunc, query string) http.RoundTripper {
	return &panelRoundTripper{proxy: proxy, query: query}
}

// 每个客户端只服务一个面板。代理变化、HTTP 升级到 HTTPS 或 ECH 到期
// 时更换连接池，避免借用另一路由的连接。
func (t *panelRoundTripper) get(r *http.Request) (*http.Transport, error) {
	plain := r.URL.Scheme == "http"
	if t.query != "" && r.URL.Scheme != "https" {
		return nil, errors.New("ECH 不允许明文请求")
	}
	var p *url.URL
	if t.proxy != nil {
		var err error
		if p, err = t.proxy(r); err != nil {
			return nil, err
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.current == nil || p != t.selected || plain != t.plain || t.query != "" && !time.Now().Before(t.expires) {
		cfg, ttl, err := echTLS(r.Context(), t.query)
		if err != nil {
			return nil, err
		}
		if t.current != nil {
			t.current.CloseIdleConnections()
		}
		t.current = (panelRoute{proxy: p, tlsConfig: cfg}).transport(plain)
		t.selected, t.plain = p, plain
		t.expires = time.Now().Add(ttl)
	}
	return t.current, nil
}
func (t *panelRoundTripper) CloseIdleConnections() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.current != nil {
		t.current.CloseIdleConnections()
	}
}
func (t *panelRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	rt, err := t.get(r)
	if err != nil {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, err
	}
	res, err := rt.RoundTrip(r)
	if err != nil && rt.Proxy != nil {
		// 普通 HTTP 的正向代理由标准库处理。错误中可能包含未受信的代理响应。
		return nil, sanitizeProxyError(r.Context(), "HTTP", err)
	}
	return res, err
}
