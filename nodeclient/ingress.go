package main

import (
	"context"
	"errors"
	"hash/fnv"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// ruleListener 是一条规则在入口上的监听（TCP、UDP 或两者；设置了 BIND_INBOUND 时每个 IP 各一份）。
type ruleListener struct {
	id       uint
	port     int
	proto    string
	tlsMode  int      // TLS 入站模式，变化时要重建监听
	in       *ingress // 所属的入口，监听中断时通知其修复
	lns      map[string]net.Listener
	pcs      map[string]net.PacketConn
	udpHosts []string
	err      string // 最近一次监听失败的原因，成功为空
	cfg      atomic.Pointer[ruleCfg]
	rr       atomic.Uint64
	loadMu   sync.Mutex
	loads    map[string]int
	pending  atomic.Int64
	ctx      context.Context
	cancel   context.CancelFunc
	active   atomic.Int64 // 当前连接数（含 UDP 会话）

	mu     sync.Mutex
	conns  map[io.Closer]struct{}
	closed bool
}

type ingress struct {
	previous  *oldGeneration
	accepting sync.WaitGroup
	handling  atomic.Int64
	udpLive   atomic.Int64
	pause     atomic.Pointer[udpPause]
	repair    chan struct{}
	revPort   int
	rev       net.Listener
	mu        sync.Mutex
	ls        map[uint]*ruleListener
}

func newIngress() *ingress { return &ingress{ls: map[uint]*ruleListener{}} }

func normProto(p string) string {
	if p == "udp" || p == "both" {
		return p
	}
	return "tcp"
}

// 旧面板仍可能下发已停用的共享 TLS 规则。先过滤，避免触发监听、探测或反向连接。
func supportedRules(rules []ruleCfg) []ruleCfg {
	invalid := func(r ruleCfg) bool { return r.TLS != nil && r.TLS.Mode != 1 }
	if slices.ContainsFunc(rules, invalid) {
		return slices.DeleteFunc(slices.Clone(rules), invalid)
	}
	return rules
}

// apply 让本机的监听与面板下发的规则保持一致。
func (in *ingress) apply(rules []ruleCfg) {
	rules = supportedRules(rules)
	watchEgress(rules)
	in.applyListeners(rules)
}

// 出口同步时只需清理入口监听，下一跳的状态由 egress.apply 更新。
func (in *ingress) applyListeners(rules []ruleCfg) {
	in.mu.Lock()
	defer in.mu.Unlock()
	rules = slices.Clone(rules)
	watchReverse(rules)
	want := map[uint]*ruleCfg{}
	var smart []string
	for i := range rules {
		rules[i].Proto = normProto(rules[i].Proto)
		if tlsModeOf(&rules[i]) != 0 {
			rules[i].Proto = "tcp" // TLS 入站只有 TCP
		}
		want[rules[i].ID] = &rules[i]
	}
	for id, l := range in.ls {
		if c, ok := want[id]; !ok || c.ListenPort != l.port || c.Proto != l.proto || tlsModeOf(c) != l.tlsMode || revokedIngress(l.cfg.Load(), c) {
			l.close()
			delete(in.ls, id)
			log.Printf("规则 #%d 已停止 (端口 %d)", id, l.port)
		}
	}
	for id, c := range want {
		l, ok := in.ls[id]
		if !ok {
			l = &ruleListener{id: id, port: c.ListenPort, proto: c.Proto, tlsMode: tlsModeOf(c), in: in,
				conns: map[io.Closer]struct{}{}}
			l.ctx, l.cancel = context.WithCancel(context.Background())
			in.ls[id] = l
		}
		var udpHosts []string
		if c.SmartBind && c.Proto != "tcp" && len(env.bindInbound) == 0 {
			if smart == nil {
				smart = localUnicast()
			}
			udpHosts = smart
		}
		if !slices.Equal(l.udpHosts, udpHosts) {
			for _, pc := range l.pcs {
				pc.Close()
			}
			l.pcs = nil
			l.udpHosts = udpHosts
		}
		// 发布独立的只读副本，让在途连接和新的规则更新共享同一组速率桶。
		current := *c
		current.limits = bindLimits(c)
		l.cfg.Store(&current)
		l.listen()
	}
	trimLimits(want)
}

func (in *ingress) statuses() map[uint]ruleStatus {
	in.mu.Lock()
	defer in.mu.Unlock()
	out := map[uint]ruleStatus{}
	for id, l := range in.ls {
		out[id] = ruleStatus{OK: l.err == "", Msg: l.err}
	}
	return out
}

// lims 返回这条规则适用的限速器：用户级（该用户所有规则共享）和规则级。
func (l *ruleListener) lims(cfg *ruleCfg) []*limPair {
	if cfg.limits != nil {
		return cfg.limits
	}
	return bindLimits(cfg)
}

// 独立的 UDP 套接字将回包绑定在收到请求的本机地址。显式 BIND_INBOUND 优先。
func localUnicast() []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		log.Printf("获取本机 IP 失败: %v", err)
		return nil
	}
	var hosts []string
	for _, a := range addrs {
		ip, _, err := net.ParseCIDR(a.String())
		if err == nil && (ip.IsGlobalUnicast() || ip.IsLoopback()) {
			hosts = append(hosts, ip.String())
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

// 同一条规则多个绑定地址共存。新地址里有冲突只回收本轮新建的套接字，保留其他监听和已有连接。
func (l *ruleListener) listen() {
	hosts := env.bindInbound
	if len(hosts) == 0 {
		hosts = []string{""}
	}
	udpHosts := l.udpHosts
	if len(udpHosts) == 0 {
		udpHosts = hosts
	}
	needTCP := l.proto != "udp" && len(l.lns) < len(hosts)
	needUDP := l.proto != "tcp" && len(l.pcs) < len(udpHosts)
	if !needTCP && !needUDP {
		l.err = ""
		return
	}
	lns := map[string]net.Listener{}
	pcs := map[string]net.PacketConn{}
	var failed error
	if needTCP {
		for _, h := range hosts {
			if l.lns[h] != nil || lns[h] != nil {
				continue
			}
			ln, err := l.in.previous.tcp(socketKey{l.id, h, l.port, "tcp"})
			if err != nil {
				failed = err
				break
			}
			lns[h] = ln
		}
	}
	if needUDP && failed == nil {
		for _, h := range udpHosts {
			if l.pcs[h] != nil || pcs[h] != nil {
				continue
			}
			pc, err := l.in.previous.udp(socketKey{l.id, h, l.port, "udp"})
			if err != nil {
				failed = err
				break
			}
			pcs[h] = pc
		}
	}
	if failed != nil {
		for _, ln := range lns {
			ln.Close()
		}
		for _, pc := range pcs {
			pc.Close()
		}
		if l.err == "" {
			log.Printf("规则 #%d 监听端口 %d 失败: %v", l.id, l.port, failed)
		}
		l.err = failed.Error()
		notifyService(l.in.repair)
		return
	}
	l.err = ""
	if l.lns == nil {
		l.lns = map[string]net.Listener{}
	}
	if l.pcs == nil {
		l.pcs = map[string]net.PacketConn{}
	}
	log.Printf("规则 #%d 开始监听端口 %d (%s)", l.id, l.port, l.proto)
	for h, ln := range lns {
		l.lns[h] = ln
		generation := l.in.previous
		l.in.accepting.Add(1)
		go func() {
			defer l.lostBinding(h, ln, nil)
			defer l.in.accepting.Done()
			generation.wait()
			var delay time.Duration
			for {
				c, err := ln.Accept()
				if err != nil {
					if retryListen(err, &delay) {
						continue
					}
					return
				}
				delay = 0
				cfg := l.cfg.Load()
				if cfg.AcceptPP || cfg.TLS != nil {
					ip := peerAddr(c)
					if n := l.pending.Add(1); (cfg.ConnLimit > 0 && n+l.active.Load() > int64(cfg.ConnLimit)) || !entryHandshakes.acquire(ip) {
						l.pending.Add(-1)
						c.Close()
						continue
					}
					l.in.handling.Add(1)
					go func() {
						defer l.in.handling.Add(-1)
						l.handlePending(c, func() { l.pending.Add(-1); entryHandshakes.release(ip) })
					}()
					continue
				}
				l.in.handling.Add(1)
				go func() { defer l.in.handling.Add(-1); l.handle(c) }()
			}
		}()
	}
	for h, pc := range pcs {
		l.pcs[h] = pc
		generation := l.in.previous
		go func() {
			generation.wait()
			defer l.lostBinding(h, nil, pc)
			l.serveUDP(pc.(*net.UDPConn))
		}()
	}
}

// 只有当前配置仍在使用的套接字意外退出才触发修复。删除、换端口或热更新均会替换引用。
func (l *ruleListener) lostBinding(host string, ln net.Listener, pc net.PacketConn) {
	l.in.mu.Lock()
	defer l.in.mu.Unlock()
	if l.in.ls[l.id] != l {
		return
	}
	switch {
	case ln != nil && l.lns[host] == ln:
		ln.Close()
		delete(l.lns, host)
	case pc != nil && l.pcs[host] == pc:
		pc.Close()
		delete(l.pcs, host)
	default:
		return
	}
	l.err = "监听中断，等待重试"
	notifyService(l.in.repair)
}

// close 停止监听并断开这条规则的所有现有连接。
func (l *ruleListener) close() {
	for _, ln := range l.lns {
		ln.Close()
	}
	for _, pc := range l.pcs {
		pc.Close()
	}
	l.mu.Lock()
	l.closed = true
	if l.cancel != nil {
		l.cancel()
	}
	conns := l.conns
	l.conns = nil
	l.mu.Unlock()
	for c := range conns {
		if n, ok := c.(net.Conn); ok {
			abortConn(n)
		} else {
			c.Close()
		}
	}
}

func (l *ruleListener) track(c io.Closer) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		c.Close()
		return false
	}
	if l.ctx == nil {
		l.ctx, l.cancel = context.WithCancel(context.Background())
	}
	l.conns[c] = struct{}{}
	return true
}

func (l *ruleListener) untrack(c io.Closer) {
	l.mu.Lock()
	delete(l.conns, c)
	l.mu.Unlock()
}

func (l *ruleListener) handle(raw net.Conn) { l.handlePending(raw, nil) }
func (l *ruleListener) handlePending(raw net.Conn, release func()) {
	defer func() {
		if release != nil {
			release()
		}
	}()
	if !l.track(raw) {
		return
	}
	defer l.untrack(raw)
	cfg := l.cfg.Load()
	src := raw.RemoteAddr().String()
	if cfg.AcceptPP {
		// 上游是另一个代理：真实的客户端地址在 Proxy Protocol 头里
		raw.SetReadDeadline(time.Now().Add(5 * time.Second))
		s, err := readPP(raw)
		raw.SetReadDeadline(time.Time{})
		if err != nil {
			raw.Close()
			return
		}
		if s != "" && trustedProxy(src) {
			src = s
		}
	}
	if cfg.TLS == nil {
		if release != nil {
			release()
			release = nil
		}
		l.forward(raw, raw, src)
		return
	}

	if cfg.Filter != nil && cfg.Filter.blocks("tls") {
		raw.Close()
		return
	}
	c, sni, err := tlsAccept(raw, cfg.TLS)
	if err != nil {
		raw.Close()
		return
	}
	if f := cfg.Filter; f != nil && !f.permitsHost(sni) {
		raw.Close()
		return
	}
	if !cfg.TLS.allows(sni, c.ConnectionState().NegotiatedProtocol) {
		raw.Close()
		return
	}
	if release != nil {
		release()
		release = nil
	}
	l.forward(c, raw, src)
}

// forward 按本规则的设置转发一条已经接受的连接。
// c 是读写数据用的连接（TLS 入站时是解密后的），raw 是底层的 TCP 连接。
func (l *ruleListener) forward(c, raw net.Conn, src string) {
	cfg := l.cfg.Load()
	ip, _, _ := net.SplitHostPort(src)
	release, ok := l.admit(cfg, ip)
	if !ok {
		raw.Close()
		return
	}
	defer release()

	filter := cfg.Filter
	if filter != nil && cfg.TLS != nil {
		// TLS 连接的域名已用握手中的 SNI 检查。保留内层的协议、路径和黑名单检查。
		f := *filter
		f.AllowedHost = nil
		filter = &f
	}
	if filter.active() {
		if c, ok = screen(c, filter, cfg.SendPP > 0); !ok {
			raw.Close()
			return
		}
	}
	up, releaseTarget, err := l.connect(cfg, src, raw.LocalAddr().String())
	if releaseTarget != nil {
		defer releaseTarget()
	}
	if err != nil {
		log.Printf("规则 #%d 连接失败: %v", l.id, err)
		raw.Close()
		return
	}
	if !l.track(up) {
		raw.Close()
		return
	}
	defer l.untrack(up)
	if cfg.TLS != nil {
		up = filterResponse(up, cfg.TLS.Shape, ip)
	}
	ctx := l.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	relayContext(ctx, c, up, l.id, l.lims(cfg), &tcpConns)
}

// admit 检查连接数限制和 IP 数限制（用户级、规则级）。放行时返回一个用完后要调用的释放函数。
func (l *ruleListener) admit(cfg *ruleCfg, ip string) (func(), bool) {
	if n := l.active.Add(1); cfg.ConnLimit > 0 && n > int64(cfg.ConnLimit) {
		l.active.Add(-1)
		return nil, false
	}
	if !acquireUserConn(cfg.UserID, cfg.UserConns) {
		l.active.Add(-1)
		return nil, false
	}
	if !ips.acquire(cfg.UserID, ip, cfg.IPLimit) {
		releaseUserConn(cfg.UserID)
		l.active.Add(-1)
		return nil, false
	}
	if !ruleIPs.acquire(cfg.ID, ip, cfg.RuleIPs) {
		ips.release(cfg.UserID, ip)
		releaseUserConn(cfg.UserID)
		l.active.Add(-1)
		return nil, false
	}
	return func() {
		ruleIPs.release(cfg.ID, ip)
		ips.release(cfg.UserID, ip)
		releaseUserConn(cfg.UserID)
		l.active.Add(-1)
	}, true
}

// targetOrder 按负载均衡策略给出本次连接尝试目标的顺序，前一个失败则换下一个。
func (l *ruleListener) targetOrder(cfg *ruleCfg, ip string) []string {
	n := len(cfg.Targets)
	if n < 2 || cfg.LB == "failover" {
		// 两种情况都按下发顺序只读遍历，无需为每个连接复制列表。
		return cfg.Targets
	}
	out := make([]string, n)
	copy(out, cfg.Targets)
	switch cfg.LB {
	case "ip_hash":
		h := fnv.New32a()
		_, _ = h.Write([]byte(ip))
		start := int(h.Sum32() % uint32(n))
		for i := range out {
			out[i] = cfg.Targets[(start+i)%n]
		}
	case "least_load":
		rand.Shuffle(n, func(i, j int) { out[i], out[j] = out[j], out[i] })
		l.loadMu.Lock()
		sort.SliceStable(out, func(i, j int) bool { return l.loads[out[i]] < l.loads[out[j]] })
		l.loadMu.Unlock()
	case "random":
		rand.Shuffle(n, func(i, j int) { out[i], out[j] = out[j], out[i] })
	default: // roundrobin
		start := int(l.rr.Add(1)-1) % n
		for i := range out {
			out[i] = cfg.Targets[(start+i)%n]
		}
	}
	return out
}

// TCP 连接与 UDP 会话都计入当前入口监听器的并发数，连接尝试也占用一个名额。
func (l *ruleListener) reserveTarget(cfg *ruleCfg, target string) func() {
	if cfg.LB != "least_load" {
		return nil
	}
	l.loadMu.Lock()
	if l.loads == nil {
		l.loads = make(map[string]int)
	}
	l.loads[target]++
	l.loadMu.Unlock()
	return func() {
		l.loadMu.Lock()
		l.loads[target]--
		if l.loads[target] == 0 {
			delete(l.loads, target)
		}
		l.loadMu.Unlock()
	}
}

// dialTarget 连接一个目标（直连或经隧道）。src 是客户端地址，dst 是客户端连到的本机地址，
// 只在需要发送 Proxy Protocol 时用到。
func dialTarget(cfg *ruleCfg, target, src, dst string) (net.Conn, error) {
	if cfg.Out == nil {
		c, err := dialRuleTarget(context.Background(), "tcp", target, cfg.PublicOnly)
		if err == nil && cfg.SendPP > 0 && src != "" {
			if _, err = c.Write(ppHeader(cfg.SendPP, src, dst)); err != nil {
				c.Close()
			}
		}
		if err == nil && cfg.OriginTLS {
			return originTLS(c, target, cfg.OriginName)
		}
		return c, err
	}
	h := tunnelHello{Rule: cfg.ID, Target: target, Net: "tcp"}
	if cfg.SendPP > 0 && src != "" {
		h.PP, h.Src, h.Dst = cfg.SendPP, src, dst
	}
	return dialTunnel(cfg.Out, h)
}

func (l *ruleListener) connect(cfg *ruleCfg, src, dst string) (net.Conn, func(), error) {
	if cfg.Out == nil && cfg.LB == "failover" && len(cfg.Targets) > 1 && !cfg.OriginTLS && cfg.SendPP == 0 {
		dial := dialOutContext
		if cfg.PublicOnly {
			dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialDestination(ctx, network, addr, true)
			}
		}
		c, err := connectStandby(cfg, dial, standbyDelay)
		return c, nil, err
	}
	var lastErr error = errors.New("没有可用的目标")
	ip, _, _ := net.SplitHostPort(src)
	for _, target := range l.targetOrder(cfg, ip) {
		check := cfg.Out == nil && cfg.LB == "failover" && len(cfg.Targets) > 1
		if check && egressDown(target) {
			continue
		}
		release := l.reserveTarget(cfg, target)
		c, err := dialTarget(cfg, target, src, dst)
		if check {
			targetResult(target, err, cfg.MaxFail, cfg.FailTimeout)
		}
		if err == nil {
			return c, release, nil
		}
		if release != nil {
			release()
		}
		lastErr = err
		if errors.Is(err, errNoEgress) {
			break // 出口全挂了，换目标也没用
		}
	}
	return nil, nil, lastErr
}

// diagResult 是「诊断」里一个目标的结果。
type diagResult struct {
	Target string `json:"target"`
	OK     bool   `json:"ok"`
	Ms     int64  `json:"ms"`
	Err    string `json:"err,omitempty"`
}

// diagnose 依次连接规则的每个目标（走和真实转发相同的路径），返回耗时。
func (in *ingress) diagnose(rule uint) []diagResult {
	in.mu.Lock()
	l := in.ls[rule]
	in.mu.Unlock()
	if l == nil {
		return []diagResult{{Err: "本节点上没有这条规则（可能尚未同步，或规则已暂停）"}}
	}
	cfg := l.cfg.Load()
	out := make([]diagResult, 0, len(cfg.Targets))
	for _, t := range cfg.Targets {
		start := time.Now()
		c, err := dialTarget(cfg, t, "", "")
		r := diagResult{Target: t, OK: err == nil, Ms: time.Since(start).Milliseconds()}
		if err != nil {
			r.Err = err.Error()
		} else {
			c.Close()
		}
		out = append(out, r)
	}
	return out
}
