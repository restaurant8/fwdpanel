package main

import (
	"net"
	"slices"
	"time"

	"github.com/hashicorp/yamux"
)

// 只看既有授权是否被撤销。新增对端、调度权重变化不应打掉已有合法流。
func revokedPath(old, next *outCfg) bool {
	if old == nil && next != nil {
		return true
	}
	for ; old != nil; old = old.Fallback {
		if next == nil || old.Key != next.Key || old.GroupID != next.GroupID ||
			old.Proto != next.Proto || old.Reverse != next.Reverse {
			return true
		}
		if old.peers != nil {
			for pin := range old.peers.allowed {
				if !next.peers.accepts(pin) {
					return true
				}
			}
		}
		next = next.Fallback
	}
	return false
}
func revokedIngress(old, next *ruleCfg) bool {
	if old == nil {
		return false
	}
	if old.UserID != next.UserID || (!old.PublicOnly && next.PublicOnly) ||
		old.AcceptPP != next.AcceptPP || revokedPath(old.Out, next.Out) {
		return true
	}
	if !slices.Equal(old.Targets, next.Targets) {
		for _, t := range old.Targets {
			if !slices.Contains(next.Targets, t) {
				return true
			}
		}
	}
	return false
}

// 复用流的 Close 只发 FIN。提前唤醒本地阻塞读写，其他流无需断开。
// WebSocket 直接关闭，避免其他协程正在写帧时并发修改 WebSocket 写状态。
func abortConn(c net.Conn) {
	raw := c
	for {
		switch v := raw.(type) {
		case *tunnelConn:
			raw = v.Conn
		case *peekConn:
			raw = v.Conn
		case *yamux.Stream:
			v.SetDeadline(time.Now())
			c.Close()
			return
		default:
			c.Close()
			return
		}
	}
}

type egressFlow struct {
	tun, up      net.Conn
	target, peer string
	native       bool
}

func (f *egressFlow) close() {
	abortConn(f.up)
	abortConn(f.tun)
}

func (f *egressFlow) allowed(prev, next *egressCfg, id uint) bool {
	if next == nil || prev == nil || prev.key != next.key || prev.protocol != next.protocol {
		return false
	}
	old, r := prev.rules[id], next.rules[id]
	if old == nil || r == nil || !r.targets[f.target] || old.user != r.user || (!old.publicOnly && r.publicOnly) ||
		revokedPath(old.next, r.next) || old.originTLS != r.originTLS || old.originName != r.originName {
		return false
	}
	if f.native {
		return next.native && r.next == nil && !r.originTLS
	}
	return f.peer == "" && !next.requireTLS || r.fromPeers.accepts(f.peer)
}

// 授权更新与最后一次建流检查串行。网络拨号和关闭在锁外执行，数据包不经过这把锁。
func (e *egress) registerFlow(cfg *egressCfg, id uint, f *egressFlow) bool {
	e.flowMu.Lock()
	defer e.flowMu.Unlock()
	if e.retiring.Load() || !f.allowed(cfg, e.cfg.Load(), id) {
		return false
	}
	if e.flows == nil {
		e.flows = make(map[uint]map[*egressFlow]struct{})
	}
	if e.flows[id] == nil {
		e.flows[id] = make(map[*egressFlow]struct{})
	}
	e.flows[id][f] = struct{}{}
	return true
}

func (e *egress) releaseFlow(id uint, f *egressFlow) {
	e.flowMu.Lock()
	delete(e.flows[id], f)
	if len(e.flows[id]) == 0 {
		delete(e.flows, id)
	}
	e.flowMu.Unlock()
}

func (e *egress) registerMux(cfg *egressCfg, peer string, s *yamux.Session) bool {
	e.flowMu.Lock()
	defer e.flowMu.Unlock()
	next := e.cfg.Load()
	if e.retiring.Load() || next == nil || cfg.key != next.key || cfg.protocol != next.protocol ||
		peer != "" && !next.tlsClients[peer] {
		return false
	}
	if e.muxPeers == nil {
		e.muxPeers = make(map[*yamux.Session]string)
	}
	e.muxPeers[s] = peer
	return true
}

func (e *egress) releaseMux(s *yamux.Session) {
	e.flowMu.Lock()
	delete(e.muxPeers, s)
	e.flowMu.Unlock()
}

func (e *egress) publish(next *egressCfg) {
	var stopped []*egressFlow
	var revoked []*yamux.Session
	e.flowMu.Lock()
	prev := e.cfg.Swap(next)
	for id, group := range e.flows {
		for f := range group {
			if !f.allowed(prev, next, id) {
				stopped = append(stopped, f)
			}
		}
	}
	for s, peer := range e.muxPeers {
		if next == nil || prev == nil || next.key != prev.key || next.protocol != prev.protocol ||
			peer != "" && !next.tlsClients[peer] {
			revoked = append(revoked, s)
		}
	}
	e.flowMu.Unlock()
	for _, f := range stopped {
		f.close()
	}
	for _, s := range revoked {
		s.Close()
	}
}

// 排空期间不再接收新业务，只切断被撤销规则对应的旧流。
func (e *egress) revokeRules(ids map[uint]bool) {
	var stopped []*egressFlow
	e.flowMu.Lock()
	for id, remove := range ids {
		if remove {
			for f := range e.flows[id] {
				stopped = append(stopped, f)
			}
		}
	}
	e.flowMu.Unlock()
	for _, f := range stopped {
		f.close()
	}
}
