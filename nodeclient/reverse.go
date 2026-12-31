package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
)

// 反向隧道：出口在内网、没有公网入站时用。连接的发起方向反过来——
// 出口主动连到入口的反向端口（-rev-port）并保持住，入口要转发时在这条连接上开流。
//
//	出口 -> 入口:  REV <出口组ID> <时间戳> <签名>\n      签名 = HMAC(出口组密钥, "rev|组ID|时间戳")
//	入口 -> 出口:  OK\n
//
// 之后是一个 yamux 会话，由入口开流；每条流的内容和正向隧道完全一样（握手行 + 数据），
// 所以 UDP、Proxy Protocol、链式出口等都照常工作。

func revSig(key string, gid uint, ts int64) string {
	m := hmac.New(sha256.New, []byte(key))
	fmt.Fprintf(m, "rev|%d|%d", gid, ts)
	return hex.EncodeToString(m.Sum(nil))
}

// ---------- 入口侧 ----------

type reverseTrust struct {
	groups  map[uint]*outCfg
	clients map[string]bool
}

type reverseSession struct {
	*muxLink
	pin, key       string
	failedRequests atomic.Int32
	deferUntil     atomic.Int64
}

// 业务握手失败不应被底层保活掩盖。保留已有合法流，空闲坏会话让出口重连。
func (s *reverseSession) deferChoice() {
	s.deferUntil.Store(int64(time.Since(muxLiveClock) + checkPeriod))
}
func (s *reverseSession) recordFailure() {
	s.deferChoice()
	if s.failedRequests.Add(1) >= 3 && s.NumStreams() == 0 {
		s.Close()
	}
}
func (s *reverseSession) succeeded() { s.failedRequests.Store(0); s.deferUntil.Store(0) }

var (
	revKeys atomic.Pointer[reverseTrust]
	revMu   sync.Mutex
	revPool = map[uint][]*reverseSession{}
)

func (t *reverseTrust) accepts(gid uint, pin, key string) bool {
	if t == nil {
		return false
	}
	o := t.groups[gid]
	return o != nil && key != "" && o.Key == key && o.peers.accepts(pin)
}

func watchReverse(rules []ruleCfg) {
	next := &reverseTrust{groups: make(map[uint]*outCfg), clients: make(map[string]bool)}
	for i := range rules {
		if o := rules[i].Out; o != nil && o.Reverse && o.peers != nil && o.Key != "" && next.groups[o.GroupID] == nil {
			next.groups[o.GroupID] = o
			for pin := range o.peers.allowed {
				next.clients[pin] = true
			}
		}
	}
	// 注册和撤销使用同一把锁，避免过期握手在更新后重新进入会话池。
	revMu.Lock()
	revKeys.Store(next)
	var retired []*reverseSession
	for gid, list := range revPool {
		for _, s := range list {
			if !next.accepts(gid, s.pin, s.key) {
				retired = append(retired, s)
			}
		}
	}
	revMu.Unlock()
	for _, s := range retired {
		s.Close()
	}
}

// 持有 in.mu 时调用。反向监听失败可独立重试，不影响其他规则。
func (in *ingress) listenReverse() {
	if in.revPort == 0 || in.rev != nil {
		return
	}
	conf, err := nodeServerTLS(nil, func(pin string) bool {
		t := revKeys.Load()
		return t != nil && t.clients[pin]
	})
	if err != nil {
		log.Printf("反向隧道证书生成失败: %v", err)
		return
	}
	ln, err := tls.Listen("tcp", net.JoinHostPort(tunnelBindHost(), fmt.Sprint(in.revPort)), conf)
	if err != nil {
		log.Printf("反向隧道端口 %d 监听失败: %v", in.revPort, err)
		return
	}
	in.rev = ln
	log.Printf("反向隧道开始监听端口 %d", in.revPort)
	go func() {
		var delay time.Duration
		for {
			c, err := ln.Accept()
			if err != nil {
				if retryListen(err, &delay) {
					continue
				}
				in.mu.Lock()
				if in.rev == ln {
					ln.Close()
					in.rev = nil
					notifyService(in.repair)
				}
				in.mu.Unlock()
				return
			}
			delay = 0
			ip := peerAddr(c)
			if !tunnelHandshakes.acquire(ip) {
				c.Close()
				continue
			}
			go acceptReversePending(c.(*tls.Conn), func() { tunnelHandshakes.release(ip) })
		}
	}()
}

func (in *ingress) reversePort() int {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.rev == nil {
		return 0
	}
	return portOr(ports.publicRev, in.revPort)
}

func acceptReverse(c *tls.Conn) { acceptReversePending(c, nil) }
func acceptReversePending(c *tls.Conn, release func()) {
	defer func() {
		if release != nil {
			release()
		}
	}()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	if err := c.Handshake(); err != nil {
		c.Close()
		return
	}
	pin := spkiPin(c.ConnectionState().PeerCertificates[0])
	line, err := readLine(c, 256)
	f := strings.Fields(line)
	if err != nil || len(f) != 4 || f[0] != "REV" {
		c.Close()
		return
	}
	gid64, _ := strconv.ParseUint(f[1], 10, 32)
	ts, _ := strconv.ParseInt(f[2], 10, 64)
	gid := uint(gid64)
	key := ""
	if m := revKeys.Load(); m != nil {
		if o := m.groups[gid]; o != nil && o.peers.accepts(pin) {
			key = o.Key
		}
	}
	d := time.Now().Unix() - ts
	if key == "" || d > helloMaxSkew || d < -helloMaxSkew || !hmac.Equal([]byte(revSig(key, gid, ts)), []byte(f[3])) {
		c.Write([]byte("DENY 签名错误，或这个入口没有使用该出口组的反向隧道规则\n"))
		c.Close()
		return
	}
	if _, err := c.Write([]byte("OK\n")); err != nil {
		c.Close()
		return
	}
	c.SetDeadline(time.Time{})
	sess, err := newMuxLink(c)
	if err != nil {
		c.Close()
		return
	}
	if release != nil {
		release()
		release = nil
	}
	session := &reverseSession{muxLink: sess, pin: pin, key: key}
	revMu.Lock()
	if !revKeys.Load().accepts(gid, pin, key) {
		revMu.Unlock()
		sess.Close()
		return
	}
	revPool[gid] = append(revPool[gid], session)
	revMu.Unlock()
	log.Printf("出口组 #%d 的一台出口已通过反向隧道连入 (%s)", gid, c.RemoteAddr())
	<-sess.CloseChan()
	revMu.Lock()
	list := revPool[gid][:0]
	for _, s := range revPool[gid] {
		if s != session {
			list = append(list, s)
		}
	}
	clear(revPool[gid][len(list):])
	if len(list) == 0 {
		delete(revPool, gid)
	} else {
		revPool[gid] = list
	}
	revMu.Unlock()
	log.Printf("出口组 #%d 的一条反向隧道已断开", gid)
}

var reverseActive atomic.Int64

// 仅从已验证的反向会话中选择。快照不持锁等待开流或网络读写。
// 优先近期收到回包的连接，然后比较在途开流数、现有流数和大流量压力。
func reverseChoices(out *outCfg) []*reverseSession {
	revMu.Lock()
	trusted := revKeys.Load()
	var choices []*reverseSession
	for _, s := range revPool[out.GroupID] {
		if !s.IsClosed() && out.Key == s.key && out.peers.accepts(s.pin) && trusted.accepts(out.GroupID, s.pin, s.key) {
			choices = append(choices, s)
		}
	}
	revMu.Unlock()
	return choices
}

func (g *transportGroup) takeReverse() *reverseSession {
	now := time.Now()
	best := -1
	bestCost := 0
	stale := true
	for i, s := range g.reverse {
		if s.IsClosed() || !revKeys.Load().accepts(g.out.GroupID, s.pin, s.key) {
			continue
		}
		if s.deferUntil.Load() > int64(now.Sub(muxLiveClock)) && (len(g.reverse) > 1 || g.out.Fallback != nil) {
			continue
		}
		old, cost := s.wire.live.stale(now), s.cost(now)
		if best < 0 || (stale && !old) || (old == stale && cost < bestCost) {
			best, bestCost, stale = i, cost, old
		}
	}
	if best < 0 {
		g.reverse = nil
		return nil
	}
	chosen := g.reverse[best]
	g.reverse = append(g.reverse[:best], g.reverse[best+1:]...)
	return chosen
}

// ---------- 出口侧 ----------

// 指纹或组密钥变化后，同一地址也要重建反向隧道。
type reverseTarget struct {
	addr, pin, key string
	gid            uint
}

type reverseDialer struct {
	mu     sync.Mutex
	active map[reverseTarget]chan struct{}
}

func (e *egress) setReverse(r *syncResp) {
	e.rev.mu.Lock()
	defer e.rev.mu.Unlock()
	if e.rev.active == nil {
		e.rev.active = make(map[reverseTarget]chan struct{})
	}
	want := make(map[reverseTarget]bool, len(r.Reverse))
	for _, a := range r.Reverse {
		pin := r.ReversePins[a]
		if !validPin(pin) || r.TunnelKey == "" || r.GroupID == 0 {
			continue
		}
		dst := reverseTarget{addr: a, pin: pin, key: r.TunnelKey, gid: r.GroupID}
		want[dst] = true
		if _, ok := e.rev.active[dst]; !ok {
			stop := make(chan struct{})
			e.rev.active[dst] = stop
			go e.keepReverse(dst, stop)
		}
	}
	for dst, stop := range e.rev.active {
		if !want[dst] {
			close(stop)
			delete(e.rev.active, dst)
		}
	}
}

func (e *egress) keepReverse(dst reverseTarget, stop chan struct{}) {
	var retry retryBackoff
	for {
		started := time.Now()
		err := e.runReverse(dst, stop)
		select {
		case <-stop:
			return
		default:
		}
		if time.Since(started) > 20*time.Second {
			retry = 0
		}
		delay := retry.next()
		if err != nil {
			log.Printf("反向隧道 %s: %v，%v 后重连", dst.addr, err, delay.Round(time.Millisecond))
		}
		select {
		case <-stop:
			return
		case <-time.After(delay):
		}
	}
}

func (e *egress) runReverse(dst reverseTarget, stop chan struct{}) error {
	addr, gid := dst.addr, dst.gid
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	dialCtx, stopDial := context.WithTimeout(ctx, dialTimeout)
	c, err := dialTransportContext(dialCtx, &outCfg{Proto: "tls"}, routeKey{addr: addr, pins: dst.pin})
	stopDial()
	if err != nil {
		return err
	}
	defer c.Close()
	stopIO := context.AfterFunc(ctx, func() { c.Close() })
	defer stopIO()
	ts := time.Now().Unix()
	c.SetDeadline(time.Now().Add(dialTimeout))
	if _, err := fmt.Fprintf(c, "REV %d %d %s\n", gid, ts, revSig(dst.key, gid, ts)); err != nil {
		return err
	}
	reply, err := readTunnelReply(c, 256)
	if err != nil {
		return err
	}
	if reply != "OK" {
		return errors.New(reply)
	}
	c.SetDeadline(time.Time{})
	sess, err := yamux.Server(&muxWriter{Conn: c}, muxConfig())
	if err != nil {
		return err
	}
	defer sess.Close()
	log.Printf("已通过反向隧道连到入口 %s", addr)

	for {
		st, err := sess.AcceptStream()
		if err != nil {
			return errors.New("连接断开")
		}
		go func() {
			st.SetDeadline(time.Now().Add(10 * time.Second))
			l, stream, err := readTunnelHeader(st)
			if err != nil {
				st.Close()
				return
			}
			e.serve(stream, l, dst.pin)
		}()
	}
}
