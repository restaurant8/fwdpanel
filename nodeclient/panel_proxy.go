package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/proxy"
)

// 显式代理也覆盖回环地址。标准变量保留 NO_PROXY、回环和 CGI 语义。
// httpproxy 会忽略格式错误的值；只让它匹配是否应走代理，按实际使用的协议
// 返回已校验地址或错误。避免错误配置静默直连，也不让闲置变量阻止节点启动。
func panelProxyFromEnv() (proxyFunc, error) {
	if raw := os.Getenv("NYA_PROXY"); raw != "" {
		p, err := parsePanelProxy(raw, true)
		if err != nil {
			return nil, errors.New("NYA_PROXY 无效，请检查代理地址、端口和协议参数")
		}
		return http.ProxyURL(p), nil
	}
	cfg := httpproxy.FromEnvironment()
	route := func(value *string, key string) (*url.URL, error) {
		if *value == "" {
			return nil, nil
		}
		raw := *value
		*value = "http://proxy.invalid"
		if !strings.Contains(raw, "://") {
			raw = "http://" + raw
		}
		p, err := parsePanelProxy(raw, false)
		if err != nil {
			return nil, fmt.Errorf("%s 代理地址无效", key)
		}
		return p, nil
	}
	plain, plainErr := route(&cfg.HTTPProxy, "HTTP_PROXY")
	secure, secureErr := route(&cfg.HTTPSProxy, "HTTPS_PROXY")
	selectProxy := cfg.ProxyFunc()
	return func(r *http.Request) (*url.URL, error) {
		use, err := selectProxy(r.URL)
		if use == nil || err != nil {
			return nil, err
		}
		if r.URL.Scheme == "https" {
			return secure, secureErr
		}
		return plain, plainErr
	}, nil
}

func parsePanelProxy(raw string, advanced bool) (*url.URL, error) {
	invalid := errors.New("代理地址无效")
	u, err := url.Parse(raw)
	if err != nil {
		return nil, invalid
	}
	switch u.Scheme {
	case "ss", "trojan", "tuic":
		if !advanced || validateAdvancedProxy(u) != nil {
			return nil, invalid
		}
		return u, nil
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, invalid
	}
	if u.Hostname() == "" || strings.HasSuffix(u.Host, ":") ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return nil, invalid
	}
	if u.Port() != "" {
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return nil, invalid
		}
	} else if u.Scheme == "socks5" || u.Scheme == "socks5h" {
		u.Host = net.JoinHostPort(u.Hostname(), "1080")
	}
	return u, nil
}

type panelRoute struct {
	proxy     *url.URL
	tlsConfig *tls.Config // 面板 TLS，代理服务器单独校验证书
}

// 普通 HTTP 请求保留正向代理的 absolute-form 语义。HTTPS、WS/WSS 和高级
// 代理统一由 dialContext 建立到目标的字节流，不把代理认证头带给面板。
func (r panelRoute) transport(plain bool) *http.Transport {
	t := &http.Transport{
		TLSClientConfig: r.tlsConfig, TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout: 90 * time.Second, DialContext: r.dialContext,
	}
	if plain && r.proxy != nil && (r.proxy.Scheme == "http" || r.proxy.Scheme == "https") {
		t.Proxy = http.ProxyURL(r.proxy)
		t.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	}
	return t
}

// 仅公开错误类别和状态码。第三方协议错误和代理响应可能包含凭据。
type panelProxyError string

func (e panelProxyError) Error() string { return string(e) }

// 只对明确的网络故障启用失联恢复。证书、身份校验、代理配置和协议错误
// 均保留为不可恢复错误，避免把代理拒绝访问当成短时断网。
var errPanelProxyUnavailable error = panelProxyError("通信代理或其上游暂时不可达")

func (r panelRoute) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p := r.proxy
	if p == nil {
		return new(net.Dialer).DialContext(ctx, network, address)
	}
	var c net.Conn
	var err error
	switch p.Scheme {
	case "http", "https":
		c, err = r.connectHTTP(ctx, network, address)
	case "socks5", "socks5h":
		var auth *proxy.Auth
		if p.User != nil {
			password, _ := p.User.Password()
			auth = &proxy.Auth{User: p.User.Username(), Password: password}
		}
		var d proxy.Dialer
		d, err = proxy.SOCKS5(network, p.Host, auth, nil)
		if err == nil {
			c, err = d.(proxy.ContextDialer).DialContext(ctx, network, address)
		}
	case "ss", "trojan", "tuic":
		c, err = advancedProxyDial(ctx, p, network, address)
	default:
		return nil, panelProxyError("不支持的面板代理类型")
	}
	if err == nil {
		return c, nil
	}
	return nil, sanitizeProxyError(ctx, p.Scheme, err)
}

func sanitizeProxyError(ctx context.Context, scheme string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var detail panelProxyError
	var cert *tls.CertificateVerificationError
	var ne net.Error
	var dns *net.DNSError
	var op *net.OpError
	switch {
	case errors.As(err, &detail):
		return detail
	case errors.As(err, &cert):
		return panelProxyError("面板代理 TLS 证书校验失败")
	case errors.As(err, &ne) && ne.Timeout():
		return context.DeadlineExceeded
	case errors.As(err, &dns), errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.EPIPE):
		return errPanelProxyUnavailable
	case (scheme == "socks5" || scheme == "socks5h") && errors.As(err, &op) && op.Op == "socks connect":
		// x/net/proxy 不暴露 SOCKS5 应答码，只提供内部生成的固定错误串。
		// 严格匹配 RFC 1928 的 03–06，其他情况（包含认证、策略拒绝）不启用失联恢复。
		switch op.Err.Error() {
		case "unknown error network unreachable", "unknown error host unreachable",
			"unknown error connection refused", "unknown error TTL expired":
			return errPanelProxyUnavailable
		}
	}
	return panelProxyError(scheme + " 面板代理连接失败，请检查代理连通性及认证参数")
}

// HTTPS 代理使用独立的外层 TLS。CONNECT 成功后，面板的 TLS 或 ECH
// 仍由 http.Transport / websocket.Dialer 各自完成。
func (r panelRoute) connectHTTP(ctx context.Context, network, address string) (net.Conn, error) {
	p := r.proxy
	endpoint := p.Host
	if p.Port() == "" {
		port := "80"
		if p.Scheme == "https" {
			port = "443"
		}
		endpoint = net.JoinHostPort(p.Hostname(), port)
	}
	raw, err := new(net.Dialer).DialContext(ctx, network, endpoint)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	ready := false
	defer func() {
		if !ready {
			stop()
			raw.Close()
		}
	}()
	conn := raw
	if p.Scheme == "https" {
		cfg := &tls.Config{ServerName: p.Hostname(), MinVersion: tls.VersionTLS12}
		if r.tlsConfig != nil {
			cfg.RootCAs = r.tlsConfig.RootCAs
		}
		secure := tls.Client(conn, cfg)
		if err := secure.HandshakeContext(ctx); err != nil {
			return nil, err
		}
		conn = secure
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: address}, Host: address, Header: make(http.Header)}
	if p.User != nil {
		password, _ := p.User.Password()
		auth := base64.StdEncoding.EncodeToString([]byte(p.User.Username() + ":" + password))
		req.Header.Set("Proxy-Authorization", "Basic "+auth)
	}
	if err := req.Write(conn); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(io.LimitReader(conn, 64<<10))
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return nil, errPanelProxyUnavailable
	default:
		return nil, panelProxyError(fmt.Sprintf("面板代理拒绝 CONNECT（HTTP %d）", resp.StatusCode))
	}
	// 面板握手总由客户端先发，拒绝代理在 CONNECT 响应后夹带其他数据。
	if reader.Buffered() != 0 {
		return nil, panelProxyError("面板代理 CONNECT 响应异常")
	}
	if !stop() {
		return nil, ctx.Err()
	}
	ready = true
	return conn, nil
}
