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
	if e.udpCancel != nil {
		e.udpCancel()
		e.udpCancel = nil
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
	listener, err := listenNative(&net.UDPAddr{IP: net.ParseIP(tunnelBindHost()), Port: max(port, 0)})
	if err != nil {
		log.Printf("UDP 隧道端口 %d 不可用，保留 TCP 承载: %v", port, err)
		return
	}
	ln, err := dtls.NewListenerWithOptions(listener,
		dtls.WithPSK(datagramKey(key)), dtls.WithPSKIdentityHint([]byte("fwdpanel")),
		dtls.WithFlightInterval(udpSetupInterval), dtls.WithSupportedProtocols(udpSetupALPN),
		dtls.WithCipherSuites(dtls.TLS_PSK_WITH_AES_128_GCM_SHA256))
	if err != nil {
		listener.Close()
		log.Printf("UDP 隧道端口 %d 不可用，保留 TCP 承载: %v", port, err)
		return
	}
	e.udp, e.udpPort, e.udpKey = ln, ln.Addr().(*net.UDPAddr).Port, key
	log.Printf("出口 UDP 监听端口 %d", e.udpPort)
	ctx, cancel := context.WithCancel(context.Background())
	e.udpCancel = cancel
	go func() {
		defer e.lostBinding("udp", ln)
		defer cancel()
		setup := make(chan struct{}, handshakeLimit)
		var delay time.Duration
		for {
			raw, err := ln.Accept()
			if err != nil {
				if retryListen(err, &delay) {
					continue
				}
				return
			}
			delay = 0
			c := raw.(*dtls.Conn)
			go func() {
				hs, stop := context.WithTimeout(ctx, 3*time.Second)
				err := c.HandshakeContext(hs)
				stop()
				if err != nil || !listener.authenticated(c.RemoteAddr()) {
					c.Close()
					return
				}
				select {
				case setup <- struct{}{}:
				default:
					c.Close()
					return
				}
				interrupt := context.AfterFunc(ctx, func() { c.Close() })
				binding, err := e.acceptDatagram(ctx, c, key)
				interrupt()
				<-setup
				if err != nil {
					c.Close()
					return
				}
				defer udpResources.release(binding.user, binding.rule)
				defer e.releaseFlow(binding.rule, binding.flow)
				relayDatagrams(binding.flow.tun, binding.flow.up, binding.rule, false, udpIdle, binding.pp, false)
			}()
		}
	}()
}

type udpHello struct {
	Rule   uint   `json:"rule"`
	Target string `json:"target"`
}

type datagramBinding struct {
	flow       *egressFlow
	user, rule uint
	pp         bool
}

func (e *egress) acceptDatagram(ctx context.Context, c *dtls.Conn, key string) (datagramBinding, error) {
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
	if !udpResources.acquire(rule.user, h.Rule) {
		c.Write([]byte("DENY"))
		return datagramBinding{}, errors.New("UDP 资源不足")
	}
	ok := false
	defer func() {
		if !ok {
			udpResources.release(rule.user, h.Rule)
		}
	}()
	up, err := dialRuleTarget(ctx, "udp", h.Target, rule.publicOnly)
	if err != nil {
		c.Write([]byte("ERR"))
		return datagramBinding{}, err
	}
	flow := &egressFlow{tun: tunnel, up: up, target: h.Target, native: true}
	if !e.registerFlow(cfg, h.Rule, flow) {
		up.Close()
		c.Write([]byte("DENY"))
		return datagramBinding{}, errors.New("UDP 授权已变更")
	}
	defer func() {
		if !ok {
			e.releaseFlow(h.Rule, flow)
		}
	}()
	if _, err = c.Write([]byte(ack)); err != nil {
		up.Close()
		return datagramBinding{}, err
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		up.Close()
		return datagramBinding{}, err
	}
	ok = true
	return datagramBinding{flow: flow, user: rule.user, rule: h.Rule, pp: rule.sendPP == 3}, nil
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
