package main

import (
	"crypto/sha256"
	"encoding/json"
	"io"
	"net"
	"os"
	"time"

	"github.com/hashicorp/yamux"
)

// 候选验证使用同一份转发授权。纯心跳、调度指标和面板备用地址不改变监听。
func forwardingHash(r *syncResp) [32]byte {
	state := *r
	state.Interval, state.Global, state.GlobalTTL = 0, nil, 0
	state.PanelBackups, state.PanelMove = nil, nil
	b, _ := json.Marshal(state)
	return sha256.Sum256(b)
}

type udpPause struct {
	stopped chan struct{}
	resume  chan struct{}
	sockets []net.PacketConn
}

func (in *ingress) pauseUDP() (*udpPause, bool) {
	p := &udpPause{resume: make(chan struct{})}
	in.mu.Lock()
	for _, l := range in.ls {
		for _, pc := range l.pcs {
			p.sockets = append(p.sockets, pc)
		}
	}
	in.mu.Unlock()
	p.stopped = make(chan struct{}, len(p.sockets))
	in.pause.Store(p)
	for _, pc := range p.sockets {
		pc.SetReadDeadline(time.Now())
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for range p.sockets {
		select {
		case <-p.stopped:
		case <-timer.C:
			return p, false
		}
	}
	return p, in.udpLive.Load() == 0
}
func (in *ingress) resumeUDP(p *udpPause) {
	if p == nil {
		return
	}
	for _, pc := range p.sockets {
		pc.SetReadDeadline(time.Time{})
	}
	in.pause.Store(nil)
	close(p.resume)
}

// 复用传输停止开新流，已有流继续按原序读写。对端在目标握手前可另开物理连接。
func retireSession(session *yamux.Session) {
	if st, err := session.OpenStream(); err == nil {
		st.SetDeadline(time.Now().Add(dialTimeout))
		var reply [3]byte
		if _, err = io.WriteString(st, muxRetire); err == nil {
			if _, err = io.ReadFull(st, reply[:]); err == nil && string(reply[:]) == "OK\n" {
				session.GoAway()
			}
		}
		st.Close()
	}
	// 旧入口不确认时，已有复用会话仍可用，等待自然空闲。
	for !session.IsClosed() && session.NumStreams() > 0 {
		time.Sleep(200 * time.Millisecond)
	}
	session.Close()
}
func (c *control) retireListeners() {
	in, e := c.in, c.service.out
	in.mu.Lock()
	for _, l := range in.ls {
		for _, ln := range l.lns {
			ln.Close()
		}
		for _, pc := range l.pcs {
			pc.Close()
		}
		l.lns = nil
		l.pcs = nil
	}
	in.mu.Unlock()
	e.mu.Lock()
	e.retiring.Store(true)
	for k, l := range e.listeners {
		l.Close()
		delete(e.listeners, k)
	}
	e.mu.Unlock()
	in.accepting.Wait()
	e.accepting.Wait()
	e.sessions.Range(func(_, retire any) bool { retire.(func())(); return true })
}

type drainSnapshot struct {
	Active  int64
	Traffic map[uint]int64
	Done    bool
}
type drainRequest struct {
	Action string
	Rules  map[uint][32]byte
}

// 与实际监听使用同一套规范。按值复制，不把入口的标准化结果写回同步快照。
func normalizedRule(role string, rule ruleCfg) ruleCfg {
	if role == "in" {
		rule.Proto = normProto(rule.Proto)
		if tlsModeOf(&rule) != 0 {
			rule.Proto = "tcp"
		}
	}
	return rule
}

// 原先版本不识别 NonceHello。只在比对上一代的摘要时按其字段集
// 编码，候选仍使用新版握手。PublicOnly 涉及访问授权，不能静默剔除该限制。
func legacyHop(h *outCfg) *outCfg {
	if h == nil {
		return nil
	}
	out := *h
	out.NonceHello = false
	out.Fallback = legacyHop(h.Fallback)
	return &out
}
func legacyRule(rule ruleCfg) ruleCfg {
	rule.Out, rule.Next = legacyHop(rule.Out), legacyHop(rule.Next)
	return rule
}
func (g *oldGeneration) changedConfig(r *syncResp, hash [32]byte) *syncResp {
	if g.auth == hash {
		return nil
	}
	if !g.legacy {
		return r
	}
	legacy := *r
	legacy.Rules = make([]ruleCfg, 0, len(r.Rules))
	for _, rule := range r.Rules {
		if !rule.PublicOnly {
			legacy.Rules = append(legacy.Rules, legacyRule(rule))
		}
	}
	if len(legacy.Rules) == len(r.Rules) && forwardingHash(&legacy) == g.auth {
		return nil
	}
	return &legacy
}

func authorizationDigest(value any) [32]byte {
	b, _ := json.Marshal(value)
	return sha256.Sum256(b)
}

// 一次同步内，每个设备组只序列化一次身份集合。规则只依赖实际使用的组，
// 例如同一节点上无关出口轮换证书不会关闭这条长连接。
func ruleFingerprints(r *syncResp) map[uint][32]byte {
	m := make(map[uint][32]byte, len(r.Rules))
	pin := ""
	if startupIdentity != nil && startupIdentity.Leaf != nil {
		pin = spkiPin(startupIdentity.Leaf)
	}
	common := authorizationDigest([]any{r.Type, r.GroupID, r.TunnelProto, r.TunnelKey, r.TunnelALPN, r.ReversePins, pin})
	groups := map[uint][32]byte{}
	peers := func(group uint) [32]byte {
		if d, ok := groups[group]; ok {
			return d
		}
		d := authorizationDigest(r.TLSPeers[group])
		groups[group] = d
		return d
	}
	for _, rule := range r.Rules {
		h := sha256.New()
		h.Write(common[:])
		add := func(group uint) { d := peers(group); h.Write(d[:]) }
		add(rule.TLSFromGroup)
		for _, hop := range []*outCfg{rule.Out, rule.Next} {
			for out := hop; out != nil; out = out.Fallback {
				add(out.GroupID)
			}
		}
		b, _ := json.Marshal(normalizedRule(r.Type, rule))
		h.Write(b)
		m[rule.ID] = [32]byte(h.Sum(nil))
	}
	return m
}

// 0.23/0.24.0 的排空协议只认识单条规则 JSON 的摘要。若授权已变化，
// 即使 JSON 未变也必须从旧版清单剔除该规则，避免旧连接继续持权。
func (g *oldGeneration) drainRules(r *syncResp) map[uint][32]byte {
	current := ruleFingerprints(r)
	if !g.legacy {
		return current
	}
	result := make(map[uint][32]byte, len(r.Rules))
	for _, rule := range r.Rules {
		if current[rule.ID] == g.legacyAuth[rule.ID] {
			result[rule.ID] = authorizationDigest(legacyRule(normalizedRule(r.Type, rule)))
		}
	}
	return result
}

// 不允许已被删除的规则继续在旧进程中转发。规则权限或目标改变时也结束对应旧连接。
func (c *control) drainOld(ch *net.UnixConn) {
	in, e := c.in, c.service.out
	keys := ruleFingerprints(c.service.last)
	for {
		pending := in.handling.Load() + e.handling.Load()
		active := tcpConns.Load() + udpConns.Load()
		snap := drainSnapshot{Active: max(active, min(pending, 1)), Done: pending == 0 && active == 0}
		trafficMu.Lock()
		snap.Traffic, traffic = traffic, map[uint]int64{}
		trafficMu.Unlock()
		// 后继进程失联或阻塞时停止旧连接，不能无限期沿用之前的授权。
		ch.SetDeadline(time.Now().Add(2 * handoffPhase))
		if writeLocal(ch, snap) != nil || snap.Done {
			return
		}
		var request drainRequest
		if readLocal(ch, &request) != nil {
			return
		}
		switch request.Action {
		case "poll":
		case "rules":
			in.mu.Lock()
			for id, l := range in.ls {
				if keys[id] != request.Rules[id] {
					l.close()
					delete(in.ls, id)
				}
			}
			in.mu.Unlock()
			if e.wanted != nil {
				revoked := make(map[uint]bool)
				for id, v := range keys {
					if request.Rules[id] != v {
						revoked[id] = true
						delete(keys, id)
					}
				}
				if len(revoked) > 0 {
					e.revokeRules(revoked)
				}
			}
		default:
			return
		}
	}
}

// prepare 包含 UDP 停读。旧进程给提交方额外留出一次本地消息往返时间，
// 两端均按阶段重置截止时间，校验/替换程序所用的时间不侵占提交确认。
const handoffPhase = 10 * time.Second
const handoffGrace = 2 * time.Second

// 仅暂停控制连接。旧监听保持接客直至提交意向得到双方确认。
func (c *control) handoff(j *serviceJob) string {
	s := c.service
	s.repairMu.Lock()
	defer s.repairMu.Unlock()
	t := j.upgrade
	if !c.hotEligible() || s.last == nil {
		return "active"
	}
	if !upgradeAllowed(s.upgradeEnabled, c.panelURL()) || !sameInstall(s.executable, s.image) {
		return "disabled"
	}
	trafficMu.Lock()
	pending := len(inflightTraffic) > 0
	trafficMu.Unlock()
	if pending {
		return "active"
	}
	ch, peer, err := localPair()
	if err != nil {
		return "launch"
	}
	defer ch.Close()
	defer peer.Close()
	c.wmu.Lock()
	ack := ctlMsg{T: "rollout_ack", SID: j.sid, Boot: s.boot, D: "staging"}
	if c.ws == nil || j.ws != c.ws || !time.Now().Before(j.deadline) || !c.writeLocked(j.ws, ack, time.Now().Add(2*time.Second)) {
		c.wmu.Unlock()
		return "stale"
	}
	c.parked = make(chan struct{})
	c.ws.Close()
	c.wmu.Unlock()
	defer func() {
		c.wmu.Lock()
		close(c.parked)
		c.parked = nil
		c.wmu.Unlock()
		notifyService(c.nudge)
	}()
	data, _ := json.Marshal(t)
	s.worker.link.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if !s.worker.send("hot "+string(data)) || sendFile(s.worker.link, peer) != nil {
		return "launch"
	}
	// 看护进程只有在候选尚未取得监听且旧进程明确恢复时才沿用旧工作进程。
	defer s.worker.send("resumed " + t.ID)
	peer.Close()
	ch.SetDeadline(time.Now().Add(time.Duration(t.Spec.VerifySec+55) * time.Second))
	if c.exportListeners(ch, t) != nil {
		return "handoff"
	}
	var action string
	if readLocal(ch, &action) != nil {
		return "handoff"
	}
	if action == "reject" || action == "changed" {
		// 候选已得到比旧进程更新的授权。先落实撤权，再恢复原控制循环。
		s.invalidate()
		var r syncResp
		if action == "changed" && readLocal(ch, &r) == nil && r.Type == s.last.Type {
			r.bindTLS()
			s.auth, s.last = forwardingHash(&r), &r
			c.applyForwarding(&r, &syncReq{}, 0)
		} else {
			s.last = nil
			c.stopForwarding()
		}
		return "changed"
	}
	if action != "prepare" || !c.hotEligible() {
		return "handoff"
	}
	ch.SetDeadline(time.Now().Add(handoffPhase))
	paused, ok := c.in.pauseUDP()
	if !ok || udpConns.Load() != 0 || writeLocal(ch, "prepared") != nil {
		c.in.resumeUDP(paused)
		return "handoff"
	}
	ch.SetDeadline(time.Now().Add(handoffPhase + handoffGrace))
	if readLocal(ch, &action) != nil || action != "commit" {
		c.in.resumeUDP(paused)
		if action == "reject" {
			s.invalidate()
			c.stopForwarding()
			return "changed"
		}
		return "handoff"
	}
	// 收到 commit 后不可再恢复监听。首个 drainSnapshot 即旧进程退役确认。
	c.retireListeners()
	c.in.resumeUDP(paused)
	c.drainOld(ch)
	os.Exit(0)
	return ""
}

func (s *serviceState) draining() int64 {
	if g := s.previous.Load(); g != nil {
		return g.active.Load()
	}
	return 0
}

func readDrain(ch *net.UnixConn) (drainSnapshot, error) {
	var snap drainSnapshot
	if err := readLocal(ch, &snap); err != nil {
		return snap, err
	}
	if snap.Active < 0 || snap.Done != (snap.Active == 0) {
		return snap, errHandoff
	}
	return snap, nil
}

func applyDrain(g *oldGeneration, snap drainSnapshot) {
	for id, n := range snap.Traffic {
		addTraffic(id, n)
	}
	g.active.Store(snap.Active)
}

func (c *control) drainNext(g *oldGeneration, req drainRequest) bool {
	g.ch.SetDeadline(time.Now().Add(handoffPhase))
	if writeLocal(g.ch, req) != nil {
		return false
	}
	snap, err := readDrain(g.ch)
	if err != nil {
		return false
	}
	applyDrain(g, snap)
	return !snap.Done
}

func (c *control) drainLoop(g *oldGeneration) {
	s := c.service
	defer func() {
		g.ch.Close()
		s.previous.CompareAndSwap(g, nil)
		notifyService(s.updates)
		notifyService(c.nudge)
	}()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		var req drainRequest
		select {
		case <-tick.C:
			req.Action = "poll"
		case req = <-g.changes:
		}
		if !c.drainNext(g, req) {
			return
		}
	}
}
func (s *serviceState) updateDrain(r *syncResp) {
	g := s.previous.Load()
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.committed {
		return
	}
	req := drainRequest{Action: "reject"}
	if r != nil {
		req = drainRequest{Action: "rules", Rules: g.drainRules(r)}
	}
	select {
	case g.changes <- req:
	default:
		// 多次变更不能覆盖更早的撤权。
		g.ch.Close()
	}
}

// 提交必须得到第一份排空快照。旧进程可能已在 prepare 后复原，
// 本地写入成功也不能证明它已退出 Accept。没有明确确认就绝不开门。
func commitHandoff(g *oldGeneration) (drainSnapshot, error) {
	if err := g.ch.SetDeadline(time.Now().Add(handoffPhase)); err != nil {
		return drainSnapshot{}, err
	}
	if err := writeLocal(g.ch, "commit"); err != nil {
		return drainSnapshot{}, err
	}
	return readDrain(g.ch)
}

func (w *upgradeWorker) awaitPhase(want string, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case phase := <-w.phases:
		return phase == want
	case <-timer.C:
		return false
	}
}

// 主循环串行执行最后一次检查和提交，避免收到提交时另一协程正在重配端口。
func (c *control) acceptHandoff(phase string) {
	if !c.takeHandoff(phase) {
		os.Exit(1)
	}
}

func (c *control) takeHandoff(phase string) bool {
	s := c.service
	w := s.worker
	g := s.previous.Load()
	if (phase != "prepare" && phase != "prepare2") || g == nil || !s.verifying() || !w.syncOK.Load() || !c.connected() {
		return false
	}
	s.repairMu.Lock()
	defer s.repairMu.Unlock()
	g.ch.SetDeadline(time.Now().Add(handoffPhase))
	var ack string
	if g.remaining() != 0 || c.in.failureCount()+s.out.failureCount() != 0 ||
		writeLocal(g.ch, "prepare") != nil || readLocal(g.ch, &ack) != nil || ack != "prepared" || !w.send("prepared") {
		return false
	}
	if !w.awaitPhase("commit", handoffPhase) || !w.syncOK.Load() || !c.connected() {
		return false
	}
	snap, err := commitHandoff(g)
	if err != nil {
		return false
	}
	// 新看护须保留旧程序到交接得到确认。旧版看护只发送 prepare/commit，
	// 同样必须先拿到旧进程的排空快照才能接客。
	if phase == "prepare2" && (!w.send("retired") || !w.awaitPhase("activate", handoffPhase)) {
		return false
	}
	applyDrain(g, snap)
	c.in.mu.Lock()
	c.in.previous = nil
	c.in.mu.Unlock()
	s.out.mu.Lock()
	s.out.previous = nil
	s.out.mu.Unlock()
	g.mu.Lock()
	if g.legacy && s.last != nil {
		g.legacyAuth = ruleFingerprints(s.last)
	}
	g.committed = true
	g.mu.Unlock()
	close(g.gate)
	if phase == "prepare2" && !w.send("activated") {
		// 旧进程已经退役。看护将先回收本进程，再从备份恢复。
		return false
	}
	if !snap.Done {
		go c.drainLoop(g)
	} else {
		g.ch.Close()
		s.previous.Store(nil)
	}
	s.mu.Lock()
	id := s.upgrade.ID
	s.mu.Unlock()
	s.setUpgrade(id, "succeeded", "")
	// 旧流量由 previous 独立管理。二次重启/升级/卸载仍需等待排空，
	// 面板临时切换和永久迁移不再被长连接占用 maintenance 锁。
	c.maintenance.Unlock()
	notifyService(c.nudge)
	return true
}
