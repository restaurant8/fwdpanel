package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

var pingSlots = make(chan struct{}, 2)

// 节点自行控制可测试的目标。演示模式下不解析外部名称。
func probeIP(ctx context.Context, host string) (net.IP, error) {
	if host == "localhost" || host == "127.0.0.1" {
		return net.IPv4(127, 0, 0, 1), nil
	}
	if host == "::1" {
		return net.IPv6loopback, nil
	}
	if host != "" && os.Getenv("LOCAL_DEMO") != "1" {
		for _, allowed := range strings.Split(os.Getenv("LOOKING_GLASS_HOSTS"), ",") {
			if strings.EqualFold(strings.TrimSpace(allowed), host) {
				ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, errors.New("目标地址解析失败")
				}
				for _, ip := range ips {
					if ip.IP.IsGlobalUnicast() && !ip.IP.IsPrivate() {
						return ip.IP, nil
					}
				}
			}
		}
	}
	return nil, errors.New("该节点未允许此目标，请选择节点管理员配置的地址")
}

func lookingGlassPing(host string) (string, error) {
	select {
	case pingSlots <- struct{}{}:
		defer func() { <-pingSlots }()
	default:
		return "", errors.New("节点忙，请稍后重试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ip, err := probeIP(ctx, host)
	if err != nil {
		return "", err
	}
	network, bind, proto := "udp4", "0.0.0.0", 1
	var request, reply icmp.Type = ipv4.ICMPTypeEcho, ipv4.ICMPTypeEchoReply
	if ip.To4() == nil {
		network, bind, proto = "udp6", "::", 58
		request, reply = ipv6.ICMPTypeEchoRequest, ipv6.ICMPTypeEchoReply
	}
	conn, err := icmp.ListenPacket(network, bind)
	if err != nil {
		return "", errors.New("节点系统不允许无特权 ICMP 测试")
	}
	defer conn.Close()
	var out strings.Builder
	buf := make([]byte, 1500)
	nonce := make([]byte, 16)
	if _, err = rand.Read(nonce); err != nil {
		return "", err
	}
	for seq := 1; seq <= 3; seq++ {
		m := icmp.Message{Type: request, Body: &icmp.Echo{ID: os.Getpid() & 65535, Seq: seq, Data: nonce}}
		packet, err := m.Marshal(nil)
		if err != nil {
			return "", err
		}
		t := time.Now()
		if err = conn.SetDeadline(t.Add(time.Second)); err != nil {
			return "", err
		}
		if _, err := conn.WriteTo(packet, &net.UDPAddr{IP: ip}); err != nil {
			return "", errors.New("无法发送 ICMP 请求")
		}
		for {
			n, addr, err := conn.ReadFrom(buf)
			if err != nil {
				fmt.Fprintf(&out, "icmp_seq=%d 请求超时\n", seq)
				break
			}
			a, ok := addr.(*net.UDPAddr)
			if !ok || !ip.Equal(a.IP) {
				continue
			}
			msg, err := icmp.ParseMessage(proto, buf[:n])
			if err != nil || msg.Type != reply {
				continue
			}
			body, ok := msg.Body.(*icmp.Echo)
			if ok && body.Seq == seq && bytes.Equal(body.Data, nonce) {
				fmt.Fprintf(&out, "icmp_seq=%d time=%.3f ms\n", seq, float64(time.Since(t).Microseconds())/1000)
				break
			}
		}
		if seq != 3 {
			time.Sleep(250 * time.Millisecond)
		}
	}
	return out.String(), nil
}
