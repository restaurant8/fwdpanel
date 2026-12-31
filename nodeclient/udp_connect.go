package main

import (
	"context"
	"errors"
	"log"
	"net"
	"slices"
	"time"
)

const initialHandoffDelay = 350 * time.Millisecond

// 竞速阶段只准备传输，不写入规则、目标、Proxy Protocol 或业务数据。
func (a *reservation) prepare(ctx context.Context, out *outCfg, udp bool) (net.Conn, error) {
	id := a.r.id
	if a.mux != nil {
		return a.mux.openStream(ctx, out, id)
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	if udp {
		return openDatagramContext(ctx, id.addr, out.Key)
	}
	return dialTransportContext(ctx, out, id)
}

func (a *reservation) failed(err error) {
	if errors.Is(err, errSharedMuxDial) {
		a.discard()
		return
	}
	a.finish(nil, false)
	log.Printf("出口 %s 握手失败: %v", a.r.id.addr, err)
}

// 每个组保存自己可用的传输类型、身份和已尝试的地址。不同组可以有同名地址。
// 配置和已尝试地址仅由发起请求的协程读写。
type transportGroup struct {
	out            *outCfg
	backup, native bool
	tried          map[string]bool
	reverse        []*reverseSession
}

func planGroup(out *outCfg, backup, datagram bool) transportGroup {
	g := transportGroup{out: out, backup: backup}
	if out.Reverse {
		g.reverse = reverseChoices(out)
	} else {
		g.native = datagram && len(out.UDPAddrs) > 0
	}
	return g
}

type transportCandidate struct {
	*reservation
	reverse *reverseSession
	group   *transportGroup
}

func (a *transportCandidate) delay() time.Duration {
	if a.reverse != nil {
		return initialHandoffDelay
	}
	return a.secondDelay
}

func (a *transportCandidate) ready() bool {
	if s := a.reverse; s != nil {
		now := time.Now()
		return !s.wire.live.stale(now) && s.cost(now) < muxPressure
	}
	return a.mux.ready()
}

func (a *transportCandidate) open(ctx context.Context) (net.Conn, error) {
	if s := a.reverse; s != nil {
		s.opening.Add(1)
		st, err := s.open(ctx)
		if err != nil {
			return nil, err
		}
		return st, nil
	}
	return a.prepare(ctx, a.group.out, a.group.native)
}

func (a *transportCandidate) failed(err error) {
	if a.reverse != nil {
		a.reverse.recordFailure()
		log.Printf("反向隧道握手失败: %v", err)
		return
	}
	a.reservation.failed(err)
}

type pathPlan []transportGroup

func (p pathPlan) reserve() *transportCandidate {
	for i := range p {
		g := &p[i]
		if g.out.Reverse {
			if s := g.takeReverse(); s != nil {
				return &transportCandidate{group: g, reverse: s}
			}
			continue
		}
		if len(g.tried) >= len(g.out.addresses(g.native)) {
			continue
		}
		a, ok := reserveRoute(g.out, g.tried, g.native)
		if !ok {
			continue
		}
		if g.tried == nil {
			g.tried = make(map[string]bool)
		}
		g.tried[a.r.id.addr] = true
		return &transportCandidate{reservation: a, group: g}
	}
	return nil
}

func (p pathPlan) hasMore() bool {
	for i := range p {
		g := &p[i]
		if g.out.Reverse {
			if len(g.reverse) > 0 {
				return true
			}
			continue
		}
		if len(g.tried) < len(g.out.addresses(g.native)) {
			return true
		}
	}
	return false
}

func (p pathPlan) firstTransport(ctx context.Context) (*transportCandidate, net.Conn) {
	for {
		if ctx.Err() != nil {
			return nil, nil
		}
		first := p.reserve()
		if first == nil {
			return nil, nil
		}
		// 单出口、空闲复用流不需要计时器和额外协程。
		if !p.hasMore() || first.ready() {
			c, err := first.open(ctx)
			if err == nil {
				return first, c
			}
			if ctx.Err() != nil {
				if first.reverse == nil {
					first.discard()
				}
				return nil, nil
			}
			first.failed(err)
			continue
		}
		if a, c := p.race(ctx, first); a != nil {
			return a, c
		}
	}
}

type transportAttempt struct {
	a   *transportCandidate
	c   net.Conn
	err error
}

// 主组优先。两条主线路都停滞时，为已获授权的备用组保留一次机会。
// 每个请求至多同时准备三条传输，失败立刻让出位置，只有胜者发送目标请求。
const maxPreparing = 3

func (p pathPlan) race(parent context.Context, first *transportCandidate) (*transportCandidate, net.Conn) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	results := make(chan transportAttempt, maxPreparing)
	active := make([]*transportCandidate, 0, maxPreparing)
	timer := time.NewTimer(first.delay())
	defer timer.Stop()
	start := func(a *transportCandidate) {
		active = append(active, a)
		go func() {
			c, err := a.open(ctx)
			results <- transportAttempt{a, c, err}
		}()
	}
	start(first)
	next := func() {
		timer.Stop()
		var a *transportCandidate
		if len(active) == maxPreparing-1 && len(p) > 1 && active[0].group == &p[0] && active[1].group == &p[0] {
			a = p[1:].reserve()
		}
		if a == nil {
			a = p.reserve()
		}
		if a != nil {
			start(a)
			if len(active) < maxPreparing && p.hasMore() {
				timer.Reset(a.delay())
			}
		}
	}
	for len(active) > 0 {
		select {
		case <-ctx.Done():
			go discardTransports(results, len(active))
			return nil, nil
		case <-timer.C:
			next()
		case d := <-results:
			i := slices.Index(active, d.a)
			active = slices.Delete(active, i, i+1)
			if d.err != nil {
				if ctx.Err() != nil {
					if d.a.reverse == nil {
						d.a.discard()
					}
					go discardTransports(results, len(active))
					return nil, nil
				}
				d.a.failed(d.err)
				// 尚有传输正在准备时，立即补上刚失败的候选，无需等待其余连接超时。
				if len(active) > 0 {
					next()
				}
				continue
			}
			if len(active) > 0 {
				cancel()
				// 仅短期降低启动更早且尚未就绪的线路优先级。取消不计握手失败。
				healthMu.Lock()
				now := time.Now()
				for _, a := range active[:i] {
					if a.reverse != nil {
						a.reverse.deferChoice()
					} else if a.generation == a.r.state.generation {
						a.r.state.slowUntil = now.Add(checkPeriod)
					}
				}
				healthMu.Unlock()
				for _, a := range active {
					if a.reverse != nil {
						a.group.reverse = append(a.group.reverse, a.reverse)
					} else {
						delete(a.group.tried, a.r.id.addr)
					}
				}
				go discardTransports(results, len(active))
			}
			return d.a, d.c
		}
	}
	return nil, nil
}

func discardTransports(results <-chan transportAttempt, n int) {
	for range n {
		other := <-results
		if other.c != nil {
			other.c.Close()
		}
		if other.a.reverse == nil {
			other.a.discard()
		}
	}
}
