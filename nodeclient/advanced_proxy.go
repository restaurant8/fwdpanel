package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/shadowsocks/go-shadowsocks2/socks"
	"golang.getoutline.org/sdk/transport"
	"golang.getoutline.org/sdk/transport/shadowsocks"
)

// These clients carry TCP connections to the panel only. The forwarding data
// path and its DNS / outbound interface selection are deliberately independent.
type advancedProxy struct {
	addr   string
	key    *shadowsocks.EncryptionKey
	secret string
	uuid   []byte
	tls    *tls.Config
}

var errAdvancedProxy = errors.New("代理链接中的地址、端口、凭据或参数无效")

func decodeSS(raw string) (string, error) {
	raw = strings.TrimRight(raw, "=")
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(raw)
	}
	if err != nil {
		return "", errAdvancedProxy
	}
	return string(decoded), nil
}

// Accept SIP002 (base64url or percent-encoded userinfo) and legacy full base64.
func parseSS(u *url.URL) (*advancedProxy, error) {
	if u.RawQuery != "" {
		return nil, errors.New("SS 暂不支持插件或附加参数")
	}
	addr := u.Host
	var method, secret string
	if u.User == nil {
		raw := u.Host + u.Path
		if u.Opaque != "" {
			raw = u.Opaque
		}
		decoded, err := decodeSS(raw)
		i := strings.LastIndexByte(decoded, '@')
		if err != nil || i < 1 {
			return nil, errAdvancedProxy
		}
		addr = decoded[i+1:]
		method, secret, _ = strings.Cut(decoded[:i], ":")
	} else {
		if u.Path != "" && u.Path != "/" {
			return nil, errAdvancedProxy
		}
		method = u.User.Username()
		if password, ok := u.User.Password(); ok {
			secret = password
		} else {
			decoded, err := decodeSS(method)
			if err != nil {
				return nil, err
			}
			method, secret, _ = strings.Cut(decoded, ":")
		}
	}
	if !validAdvancedAddr(addr) || secret == "" {
		return nil, errAdvancedProxy
	}
	key, err := shadowsocks.NewEncryptionKey(method, secret)
	if err != nil {
		return nil, errors.New("SS 仅支持 AES-GCM 和 ChaCha20-IETF-Poly1305")
	}
	return &advancedProxy{addr: addr, key: key}, nil
}

func validAdvancedAddr(raw string) bool {
	host, port, err := net.SplitHostPort(raw)
	n, e := strconv.ParseUint(port, 10, 16)
	return err == nil && e == nil && n > 0 && host != "" && !strings.ContainsAny(host, "@/\\ \r\n\t?#")
}

func parseAdvancedProxy(u *url.URL) (*advancedProxy, error) {
	if u == nil || len(u.String()) > 8192 {
		return nil, errAdvancedProxy
	}
	if u.Scheme == "ss" {
		return parseSS(u)
	}
	if (u.Scheme != "trojan" && u.Scheme != "tuic") || u.User == nil || (u.Path != "" && u.Path != "/") || u.Opaque != "" {
		return nil, errAdvancedProxy
	}
	addr := u.Host
	if u.Port() == "" && !strings.HasSuffix(addr, ":") {
		addr = net.JoinHostPort(u.Hostname(), "443")
	}
	if !validAdvancedAddr(addr) {
		return nil, errAdvancedProxy
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errAdvancedProxy
	}
	cfg := &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}
	p := &advancedProxy{addr: addr, tls: cfg}
	password, hasPassword := u.User.Password()
	if u.Scheme == "tuic" {
		id := u.User.Username()
		if len(id) == 36 && id[8] == '-' && id[13] == '-' && id[18] == '-' && id[23] == '-' {
			id = strings.ReplaceAll(id, "-", "")
		}
		p.uuid, err = hex.DecodeString(id)
		if err != nil || len(p.uuid) != 16 || !hasPassword {
			return nil, errAdvancedProxy
		}
		p.secret = password
		cfg.MinVersion = tls.VersionTLS13
		cfg.NextProtos = []string{"h3"}
	} else {
		p.secret = u.User.Username()
		if hasPassword {
			return nil, errAdvancedProxy
		}
	}
	if p.secret == "" {
		return nil, errAdvancedProxy
	}
	sni := false
	for k, values := range q {
		if len(values) != 1 {
			return nil, errAdvancedProxy
		}
		v := values[0]
		switch strings.ToLower(k) {
		case "sni", "servername":
			if sni || v == "" || strings.ContainsAny(v, " /@\t\r\n") {
				return nil, errAdvancedProxy
			}
			cfg.ServerName = v
			sni = true
		case "alpn":
			cfg.NextProtos = strings.Split(v, ",")
			for _, proto := range cfg.NextProtos {
				if len(proto) == 0 || len(proto) > 255 {
					return nil, errAdvancedProxy
				}
			}
		case "insecure", "allowinsecure", "skip_cert_verify", "disable_sni", "zero_rtt_handshake":
			if v != "0" && v != "false" {
				return nil, errors.New("通信代理必须校验证书且不启用 0-RTT")
			}
		case "security":
			if v != "tls" {
				return nil, errAdvancedProxy
			}
		case "type":
			if (u.Scheme == "trojan" && v != "tcp") || (u.Scheme == "tuic" && v != "quic") {
				return nil, errAdvancedProxy
			}
		case "udp_relay_mode", "udp_over_stream":
			if u.Scheme != "tuic" {
				return nil, errAdvancedProxy
			} // No UDP relay for panel requests.
		default:
			return nil, errors.New("代理链接包含不支持的参数")
		}
	}
	return p, nil
}

func validateAdvancedProxy(u *url.URL) error {
	_, err := parseAdvancedProxy(u)
	return err
}

func advancedProxyDial(ctx context.Context, u *url.URL, network, address string) (net.Conn, error) {
	p, err := parseAdvancedProxy(u)
	if err != nil {
		return nil, err
	}
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, errors.New("面板代理只支持 TCP")
	}
	return p.dial(ctx, address)
}

func (p *advancedProxy) dial(ctx context.Context, address string) (net.Conn, error) {
	target := socks.ParseAddr(address)
	if target == nil {
		return nil, errors.New("面板目标地址无效")
	}
	if p.key != nil {
		d, err := shadowsocks.NewStreamDialer(&transport.TCPEndpoint{Address: p.addr}, p.key)
		if err != nil {
			return nil, err
		}
		return d.DialStream(ctx, address)
	}
	if len(p.uuid) > 0 {
		return p.dialTUIC(ctx, target)
	}
	d := tls.Dialer{Config: p.tls}
	c, err := d.DialContext(ctx, "tcp", p.addr)
	if err != nil {
		return nil, err
	}
	// Trojan TCP CONNECT, inside the authenticated TLS connection.
	hash := sha256.Sum224([]byte(p.secret))
	header := hex.AppendEncode(nil, hash[:])
	header = append(header, '\r', '\n', 1)
	header = append(header, target...)
	header = append(header, '\r', '\n')
	stop := context.AfterFunc(ctx, func() { c.Close() })
	_, err = c.Write(header)
	if !stop() {
		err = ctx.Err()
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// A panel HTTP keep-alive connection or a control WebSocket owns one TUIC v5
// connection. No shared session survives credential changes or a failed dial.
type tuicPanelStream struct {
	*quic.Stream
	conn *quic.Conn
}

func (s *tuicPanelStream) LocalAddr() net.Addr  { return s.conn.LocalAddr() }
func (s *tuicPanelStream) RemoteAddr() net.Addr { return s.conn.RemoteAddr() }

// Connection close reasons are controlled by the remote proxy. Keep the wire
// error code for diagnosis but never forward its free-form text to node logs.
func tuicStreamErr(err error) error {
	var app *quic.ApplicationError
	var tr *quic.TransportError
	switch {
	case errors.As(err, &app):
		return fmt.Errorf("TUIC 代理关闭连接，应用错误码 %d", app.ErrorCode)
	case errors.As(err, &tr):
		return fmt.Errorf("TUIC 连接中断，传输错误码 %d", tr.ErrorCode)
	default:
		return err
	}
}
func (s *tuicPanelStream) Read(b []byte) (int, error) {
	n, err := s.Stream.Read(b)
	if err == nil {
		return n, nil
	}
	return n, tuicStreamErr(err)
}
func (s *tuicPanelStream) Write(b []byte) (int, error) {
	n, err := s.Stream.Write(b)
	if err == nil {
		return n, nil
	}
	return n, tuicStreamErr(err)
}
func (s *tuicPanelStream) Close() error {
	return s.conn.CloseWithError(0, "")
}

func (p *advancedProxy) dialTUIC(ctx context.Context, target socks.Addr) (net.Conn, error) {
	// Resolve only the proxy. The panel's hostname is sent in the Connect frame.
	ap, err := datagramAddress(ctx, p.addr)
	if err != nil {
		return nil, err
	}
	c, err := quic.DialAddr(ctx, ap.String(), p.tls, &quic.Config{
		HandshakeIdleTimeout: 8 * time.Second, MaxIdleTimeout: 45 * time.Second, KeepAlivePeriod: 12 * time.Second,
		MaxIncomingStreams: -1, MaxIncomingUniStreams: -1,
	})
	if err != nil {
		return nil, err
	}
	ok := false
	stop := context.AfterFunc(ctx, func() { c.CloseWithError(0, "") })
	defer func() {
		stop()
		if !ok {
			c.CloseWithError(0, "")
		}
	}()
	state := c.ConnectionState().TLS
	token, err := state.ExportKeyingMaterial(string(p.uuid), []byte(p.secret), 32)
	if err != nil {
		return nil, err
	}
	uni, err := c.OpenUniStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	auth := append([]byte{5, 0}, p.uuid...)
	if _, err = uni.Write(append(auth, token...)); err != nil {
		return nil, err
	}
	if err = uni.Close(); err != nil {
		return nil, err
	}
	stream, err := c.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	switch target[0] {
	case socks.AtypDomainName:
		target[0] = 0
	case socks.AtypIPv6:
		target[0] = 2
	}
	if _, err = stream.Write(append([]byte{5, 1}, target...)); err != nil {
		return nil, err
	}
	if !stop() {
		return nil, ctx.Err()
	}
	ok = true
	return &tuicPanelStream{Stream: stream, conn: c}, nil
}
