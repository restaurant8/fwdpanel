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

func ruleFingerprints(r *syncResp) map[uint][32]byte {
	m := make(map[uint][32]byte, len(r.Rules))
	for _, rule := range r.Rules {
		b, _ := json.Marshal(rule)
		m[rule.ID] = sha256.Sum256(b)
	}
	return m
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
				for id, v := range keys {
					if request.Rules[id] != v {
						// 已复用出口上无法安全拆分单条已撤权的旧流。
						e.cfg.Store(nil)
						return
					}
				}
			}
		default:
			return
		}
	}
}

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
	paused, ok := c.in.pauseUDP()
	if !ok || udpConns.Load() != 0 || writeLocal(ch, "prepared") != nil {
		c.in.resumeUDP(paused)
		return "handoff"
	}
	ch.SetDeadline(time.Now().Add(10 * time.Second))
	if readLocal(ch, &action) != nil || action != "commit" {
		c.in.resumeUDP(paused)
		if action == "reject" {
			s.invalidate()
			c.stopForwarding()
			return "changed"
		}
		return "handoff"
	}
	ch.SetDeadline(time.Time{})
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

func (c *control) drainNext(g *oldGeneration, req drainRequest) bool {
	g.ch.SetDeadline(time.Now().Add(5 * time.Second))
	if req.Action != "" && writeLocal(g.ch, req) != nil {
		return false
	}
	var snap drainSnapshot
	if readLocal(g.ch, &snap) != nil {
		return false
	}
	for id, n := range snap.Traffic {
		addTraffic(id, n)
	}
	g.active.Store(snap.Active)
	return !snap.Done
}
func (c *control) drainLoop(g *oldGeneration) {
	s := c.service
	defer func() {
		g.ch.Close()
		s.previous.CompareAndSwap(g, nil)
		c.maintenance.Unlock()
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
		req = drainRequest{Action: "rules", Rules: ruleFingerprints(r)}
	}
	select {
	case g.changes <- req:
	default:
		// 多次变更不能覆盖更早的撤权。
		g.ch.Close()
	}
}

// 主循环串行执行最后一次检查和提交，避免收到提交时另一协程正在重配端口。
func (c *control) acceptHandoff(phase string) {
	s := c.service
	w := s.worker
	g := s.previous.Load()
	if phase != "prepare" || g == nil || !s.verifying() || !w.syncOK.Load() || !c.connected() {
		os.Exit(1)
	}
	s.repairMu.Lock()
	defer s.repairMu.Unlock()
	g.ch.SetDeadline(time.Now().Add(5 * time.Second))
	var ack string
	if g.remaining() != 0 || c.in.failureCount()+s.out.failureCount() != 0 || writeLocal(g.ch, "prepare") != nil || readLocal(g.ch, &ack) != nil || ack != "prepared" || !w.send("prepared") {
		os.Exit(1)
	}
	select {
	case next := <-w.phases:
		if next != "commit" {
			os.Exit(1)
		}
	case <-time.After(10 * time.Second):
		os.Exit(1)
	}
	c.in.mu.Lock()
	c.in.previous = nil
	c.in.mu.Unlock()
	s.out.mu.Lock()
	s.out.previous = nil
	s.out.mu.Unlock()
	g.mu.Lock()
	g.committed = true
	g.mu.Unlock()
	// 已验证的描述符共用内核监听队列。提交前只有旧进程读取，提交后即便旧进程退出也可工作。
	handed := writeLocal(g.ch, "commit") == nil
	close(g.gate)
	if handed && c.drainNext(g, drainRequest{}) {
		go c.drainLoop(g)
	} else {
		g.ch.Close()
		s.previous.Store(nil)
		c.maintenance.Unlock()
	}
	s.mu.Lock()
	id := s.upgrade.ID
	s.mu.Unlock()
	s.setUpgrade(id, "succeeded", "")
	notifyService(c.nudge)
}
