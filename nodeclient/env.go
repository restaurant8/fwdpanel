package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

// 通过环境变量调整的行为。安装脚本生成的 start.sh 会先加载同目录的 env.sh，
// 所以在 env.sh 里写 export XXX=... 然后重启服务即可。
//
//	DISABLE_EXECUTE=1      禁止面板在本机执行命令：关闭在线终端、远程升级、重启和卸载
//	BIND_INBOUND=ip[,ip]   入口只在这些本机 IP 上监听（默认监听所有地址）
//	BIND_OUTBOUND_4=ip     出站 IPv4 连接使用这个本机 IP
//	BIND_OUTBOUND_6=ip     出站 IPv6 连接使用这个本机 IP
//	OUTBOUND_FWMARK=n      给出站连接打 fwmark，配合策略路由选择出口（仅 Linux，设置失败不报错）
//	COUNT_INTERFACE=a[,b]  探针只统计这些网卡的流量（默认统计除 lo 外的全部）
//	HEALTH_CHECK=0         关闭对出口的主动健康检查
//	NO_PUBLIC_IP=1         跳过公网 IP 探测（内网、测试环境）
//	UUID=xxx               指定节点 ID（同一台机器多开时每个实例用不同的值）
//	NYA_TRUSTED_PROXIES=ip[,cidr]    只采信这些直接上游的 Proxy Protocol 来源，默认仅回环
//	NYA_REQUIRE_NONCE=1    已完成整组升级后，拒绝旧版明文握手
//	NYA_PROXY=url          显式指定面板通信代理，优先于标准 HTTP(S)_PROXY 与 NO_PROXY
var env struct {
	ech            string
	disableExec    bool
	bindInbound    []string
	bind4          net.IP
	bind6          net.IP
	fwmark         int
	countIfaces    []string
	healthCheck    bool
	uuid           string
	trustedProxies []netip.Prefix
	requireNonce   bool
	proxy          proxyFunc
}

// 回环演示可显式启用本进程重启，但不能顺带开放终端、升级或系统服务卸载。
// 卸载的独立工作进程在 loadEnv 之前就启动，也要检查环境变量。
func blockSystemCommands() bool {
	return env.disableExec || os.Getenv("DISABLE_EXECUTE") == "1" || os.Getenv("LOCAL_DEMO") == "1"
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func loadEnv() error {
	env.disableExec = os.Getenv("DISABLE_EXECUTE") == "1"
	env.bindInbound = splitList(os.Getenv("BIND_INBOUND"))
	env.bind4 = net.ParseIP(os.Getenv("BIND_OUTBOUND_4"))
	env.bind6 = net.ParseIP(os.Getenv("BIND_OUTBOUND_6"))
	env.fwmark, _ = strconv.Atoi(os.Getenv("OUTBOUND_FWMARK"))
	env.countIfaces = splitList(os.Getenv("COUNT_INTERFACE"))
	env.healthCheck = os.Getenv("HEALTH_CHECK") != "0"
	env.uuid = strings.TrimSpace(os.Getenv("UUID"))
	var err error

	env.trustedProxies = nil
	for _, item := range splitList(os.Getenv("NYA_TRUSTED_PROXIES")) {
		prefix, err := netip.ParsePrefix(item)
		if err != nil {
			addr, err := netip.ParseAddr(item)
			if err != nil || addr.Zone() != "" {
				return errors.New("NYA_TRUSTED_PROXIES 只能包含 IP 或 CIDR")
			}
			addr = addr.Unmap()
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		env.trustedProxies = append(env.trustedProxies, prefix.Masked())
	}
	env.requireNonce = os.Getenv("NYA_REQUIRE_NONCE") == "1"
	env.proxy, err = panelProxyFromEnv()
	return err
}

// dialOut 建立出站连接，应用 BIND_OUTBOUND 和 OUTBOUND_FWMARK。
func dialOut(network, addr string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return dialOutContext(ctx, network, addr)
}

func dialOutContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return dialDestination(ctx, network, addr, false)
}

// 仅对受限规则的业务目标生效。用同一次解析的地址拨号，避免二次解析绕开检查。
// 入口与出口的控制连接、出口地址和反向隧道不受此策略影响。
func dialRuleTarget(ctx context.Context, network, addr string, publicOnly bool) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	return dialDestination(ctx, network, addr, publicOnly)
}
func publicAddress(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	a = a.Unmap()
	if !ok || !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range reservedRanges {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

var reservedRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("::/96"), netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("fec0::/10"),
}

func dialDestination(ctx context.Context, network, addr string, publicOnly bool) (net.Conn, error) {
	d := net.Dialer{Control: markControl(env.fwmark)}
	if !publicOnly && env.bind4 == nil && env.bind6 == nil {
		return d.DialContext(ctx, network, addr)
	}
	// 需要按地址族选择本机 IP，所以先自己解析域名
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	lastErr := errors.New("域名没有解析出地址")
	for _, ip := range ips {
		if publicOnly && !publicAddress(ip) {
			lastErr = errors.New("受限规则禁止访问非公网地址")
			continue
		}
		local := env.bind6
		if ip.To4() != nil {
			local = env.bind4
		}
		dd := d
		if local != nil {
			if strings.HasPrefix(network, "udp") {
				dd.LocalAddr = &net.UDPAddr{IP: local}
			} else {
				dd.LocalAddr = &net.TCPAddr{IP: local}
			}
		}
		c, err := dd.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return c, nil
		}
		lastErr = err
	}
	return nil, lastErr
}
