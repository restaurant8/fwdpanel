package main

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/netip"
	"time"

	"github.com/pion/dtls/v3"
)

// 同版本节点使用 DTLS 数据报。旧节点、链式、反向或显式配置的 UDP over TCP
// 沿用原有的流式分帧。密钥仅用于本出口组，不在首包中传递。
func datagramKey(key string) dtls.PSKCallback {
	return func([]byte) ([]byte, error) {
		if key == "" {
			return nil, errors.New("出口缺少密钥")
		}
		return hkdf.Key(sha256.New, []byte(key), nil, "fwdpanel/node/udp/v1", 32)
	}
}
func (e *egress) setUDP(port int, key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.setUDPLocked(port, key)
}

func (e *egress) setUDPLocked(port int, key string) {
	if e.udp != nil && (port < 0 || e.udpPort == port) && e.udpKey == key {
		return
	}
	if e.udp != nil {
		e.udp.Close()
		e.udp = nil
		e.udpPort = 0
		e.udpKey = ""
	}
	if port == 0 || key == "" {
		return
	}
	ln, err := dtls.ListenWithOptions("udp", &net.UDPAddr{IP: net.ParseIP(tunnelBindHost()), Port: max(port, 0)},
		dtls.WithPSK(datagramKey(key)), dtls.WithPSKIdentityHint([]byte("fwdpanel")),
		dtls.WithFlightInterval(udpSetupInterval), dtls.WithSupportedProtocols(udpSetupALPN),
		dtls.WithCipherSuites(dtls.TLS_PSK_WITH_AES_128_GCM_SHA256))
	if err != nil {
		log.Printf("UDP 隧道端口 %d 不可用，保留 TCP 承载: %v", port, err)
		return
	}
	e.udp, e.udpPort, e.udpKey = ln, ln.Addr().(*net.UDPAddr).Port, key
	log.Printf("出口 UDP 监听端口 %d", e.udpPort)
	go func() {
		defer e.lostBinding("udp", ln)
		// 限制同时进行的握手数，完成握手后释放名额。
		slots := make(chan struct{}, 64)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case slots <- struct{}{}:
				go func() {
					binding, err := e.acceptDatagram(c.(*dtls.Conn), key)
					<-slots
					if err != nil {
						c.Close()
						return
					}
					relayUDP(binding.tunnel, binding.up, binding.rule, false)
				}()
			default:
				c.Close()
			}
		}
	}()
}

type udpHello struct {
	Rule   uint   `json:"rule"`
	Target string `json:"target"`
}

type datagramBinding struct {
	tunnel, up net.Conn
	rule       uint
}

func (e *egress) acceptDatagram(c *dtls.Conn, key string) (datagramBinding, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	defer cancel()
	if err := c.HandshakeContext(ctx); err != nil {
		return datagramBinding{}, err
	}
	retry, err := negotiatedUDPSetup(c)
	if err != nil {
		return datagramBinding{}, err
	}
	if err := c.SetDeadline(time.Now().Add(dialTimeout)); err != nil {
		return datagramBinding{}, err
	}
	size := udpSetupLimit
	if retry {
		size += len(udpSetupStart)
	}
	buf := make([]byte, size)
	n, err := c.Read(buf)
	if err != nil {
		return datagramBinding{}, err
	}
	var h udpHello
	cfg := e.cfg.Load()
	if cfg == nil || cfg.key != key {
		return datagramBinding{}, errors.New("无效的 UDP 请求")
	}
	if handleLossProbe(c, buf[:n]) {
		return datagramBinding{}, errors.New("UDP 探测已结束")
	}
	body := buf[:n]
	var tunnel net.Conn = c
	ack := "OK"
	if retry {
		var ok bool
		if body, ok = bytes.CutPrefix(body, []byte(udpSetupStart)); !ok {
			return datagramBinding{}, errors.New("无效的 UDP 会话请求")
		}
		tunnel = &datagramSession{Conn: c, request: bytes.Clone(buf[:n])}
		ack = udpSetupOK
	}
	if json.Unmarshal(body, &h) != nil {
		return datagramBinding{}, errors.New("无效的 UDP 请求")
	}
	rule := cfg.rules[h.Rule]
	if rule == nil || rule.next != nil || !rule.targets[h.Target] || rule.originTLS {
		c.Write([]byte("DENY"))
		return datagramBinding{}, errors.New("目标未获授权")
	}
	up, err := dialOut("udp", h.Target, dialTimeout)
	if err != nil {
		c.Write([]byte("ERR"))
		return datagramBinding{}, err
	}
	if _, err = c.Write([]byte(ack)); err != nil {
		up.Close()
		return datagramBinding{}, err
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		up.Close()
		return datagramBinding{}, err
	}
	return datagramBinding{tunnel: tunnel, up: up, rule: h.Rule}, nil
}

func datagramAddress(ctx context.Context, addr string) (*net.UDPAddr, error) {
	if ap, err := netip.ParseAddrPort(addr); err == nil {
		return net.UDPAddrFromAddrPort(ap), nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errors.New("UDP 出口没有可用地址")
	}
	ip := ips[0]
	for _, candidate := range ips {
		if candidate.Is4() {
			ip = candidate
			break
		}
	}
	p, err := net.DefaultResolver.LookupPort(ctx, "udp", port)
	if err != nil {
		return nil, err
	}
	return net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, uint16(p))), nil
}

func openDatagram(addr, key string, deadline time.Time) (net.Conn, error) {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	return openDatagramContext(ctx, addr, key)
}

func openDatagramContext(ctx context.Context, addr, key string) (net.Conn, error) {
	remote, err := datagramAddress(ctx, addr)
	if err != nil {
		return nil, err
	}
	network, ip := "udp4", env.bind4
	if remote.IP.To4() == nil {
		network, ip = "udp6", env.bind6
	}
	lc := net.ListenConfig{Control: markControl(env.fwmark)}
	pc, err := lc.ListenPacket(ctx, network, (&net.UDPAddr{IP: ip}).String())
	if err != nil {
		return nil, err
	}
	c, err := dtls.ClientWithOptions(pc, remote,
		dtls.WithPSK(datagramKey(key)), dtls.WithPSKIdentityHint([]byte("fwdpanel")),
		dtls.WithFlightInterval(udpSetupInterval), dtls.WithSupportedProtocols(udpSetupALPN),
		dtls.WithCipherSuites(dtls.TLS_PSK_WITH_AES_128_GCM_SHA256))
	if err != nil {
		pc.Close()
		return nil, err
	}
	if err = c.HandshakeContext(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

var errDatagramTarget = errors.New("UDP 目标不可用")

func requestDatagram(c net.Conn, h tunnelHello) (net.Conn, error) {
	retry, err := negotiatedUDPSetup(c)
	if err != nil {
		c.Close()
		return nil, err
	}
	body, _ := json.Marshal(udpHello{Rule: h.Rule, Target: h.Target})
	if retry {
		body = append([]byte(udpSetupStart), body...)
	}
	if err = sendDatagramSetup(c, body, retry); err != nil {
		c.Close()
		return nil, err
	}
	if retry {
		return &datagramSession{Conn: c}, nil
	}
	return c, nil
}

func dialUDPGroup(first *outCfg, h tunnelHello) (net.Conn, bool, error) {
	return dialPaths(first, h, true)
}
