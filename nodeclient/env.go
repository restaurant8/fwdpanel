package main

import (
	"context"
	"errors"
	"net"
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
//	NYA_PROXY=url          显式指定面板通信代理，优先于标准 HTTP(S)_PROXY 与 NO_PROXY
var env struct {
	ech         string
	disableExec bool
	bindInbound []string
	bind4       net.IP
	bind6       net.IP
	fwmark      int
	countIfaces []string
	healthCheck bool
	uuid        string
	proxy       proxyFunc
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
	d := net.Dialer{Control: markControl(env.fwmark)}
	if env.bind4 == nil && env.bind6 == nil {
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
