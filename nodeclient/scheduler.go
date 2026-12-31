package main

import (
	"math"
	"math/rand/v2"
	"net"
	"time"
)

func scheduleOf(o *outCfg) string {
	switch o.Schedule {
	case "latency", "bandwidth", "smart", "global":
		return o.Schedule
	}
	return "least_load"
}

type reservation struct {
	r           *route
	generation  uint64
	trial       bool
	mux         *muxEntry
	decision    *routeDecision
	secondDelay time.Duration
}

type routeCandidate struct {
	r                       *route
	trial, slow             bool
	cost, tie               float64
	effectiveWeight         float64
	opsPct                  int
	active                  int64
	rate, latency, capacity float64
}

func (a routeCandidate) before(b routeCandidate) bool {
	if b.r == nil {
		return true
	}
	if a.trial != b.trial {
		return a.trial
	}
	if a.slow != b.slow {
		return !a.slow
	}
	return a.cost < b.cost || a.cost == b.cost && a.tie < b.tie
}

func pickEgress(out *outCfg, tried map[string]bool) (*reservation, bool) {
	return reserveRoute(out, tried, false)
}

func (out *outCfg) addresses(udp bool) []string {
	if udp {
		return out.UDPAddrs
	}
	return out.Addrs
}

func (s *routeState) available(now time.Time) bool {
	return s.retryAt.IsZero() || !env.healthCheck && !s.checking && !now.Before(s.retryAt)
}

// 选择与增加连接数在同一个临界区内。连接成功前也占名额，并发拨号
// 不会同时把一个空闲节点看作零负载。
func reserveRoute(out *outCfg, tried map[string]bool, udp bool) (*reservation, bool) {
	if out.Key == "" || out.Reverse {
		return nil, false
	}
	addrs := out.addresses(udp)
	healthMu.Lock()
	defer healthMu.Unlock()
	now := time.Now()
	mode := scheduleOf(out)
	var hints globalHints
	var fallback string
	if mode == "global" {
		hints, fallback = hintsForGroup(out, addrs, now)
	}
	var minCapacity float64
	if mode == "bandwidth" || mode == "smart" || mode == "global" {
		for i := range addrs {
			var c float64
			if i < len(out.CapacityMbps) && out.CapacityMbps[i] > 0 {
				c = float64(out.CapacityMbps[i])
			} else if hints != nil && i < len(out.NodeIDs) {
				c = hints[globalTarget{out.GroupID, out.NodeIDs[i]}].EstimatedMbps
			}
			if c > 0 && (minCapacity == 0 || c < minCapacity) {
				minCapacity = c
			}
		}
	}
	var best, second routeCandidate
	var candidates int
	for i, addr := range addrs {
		if addr == "" || tried[addr] {
			continue
		}
		id := endpointKey(out, addr, i, udp)
		r := routes[id]
		if r == nil {
			// 刚同步时的旧规则仍可完成已接受的请求，不重新登记旧地址。
			r = newRoute(id, out, i, false)
			r.state = &routeState{lastSample: now}
		}
		s := r.state
		if !s.available(now) {
			continue
		}
		c := r.evaluate(mode, now, minCapacity, hints.get(id))
		// 同成本按权重随机。关闭探测时优先让单个真实请求尝试半开。
		c.trial, c.tie = !s.retryAt.IsZero(), -math.Log(1-rand.Float64())/c.effectiveWeight
		c.slow = now.Before(s.slowUntil)
		candidates++
		if c.before(best) {
			best, second = c, best
		} else if c.before(second) {
			second = c
		}
	}
	if best.r == nil {
		return nil, false
	}
	s := best.r.state
	s.active.Add(1)
	if best.trial {
		s.checking = true
	}
	a := &reservation{r: best.r, generation: s.generation, trial: best.trial, secondDelay: initialHandoffDelay}
	// TCP 和原生 DTLS 使用各自近期的握手耗时与抖动。高延迟线路不应每次都启动第二路。
	if lat, jit := s.delay(now); lat > 0 {
		a.secondDelay = time.Duration(max(200.0, min(750.0, 2*lat+4*jit)) * float64(time.Millisecond))
	}
	if mode == "global" {
		a.decision = best.decision(second, candidates, fallback, hints)
	}
	if out.Mux && !udp {
		a.mux = best.r.mux
		if a.mux == nil {
			// 新旧配置切换时，旧规则的本次请求单独使用一条临时会话。
			a.mux = new(muxEntry)
		}
		a.mux.refs.Add(1)
	}
	return a, true
}

// 评分和决策共用同一次采样。仅 global 且同组提示完整、新鲜时 h 才非零。
func (r *route) evaluate(mode string, now time.Time, minCapacity float64, h globalHint) routeCandidate {
	s := r.state
	c := routeCandidate{r: r, active: s.active.Load(), effectiveWeight: float64(r.weight)}
	if mode == "global" {
		c.opsPct, _ = r.opsPercent(h)
		if c.opsPct > 0 {
			c.effectiveWeight *= float64(c.opsPct) / 100
		}
	}
	weight := c.effectiveWeight
	if mode == "least_load" {
		c.cost = float64(c.active) / weight
		return c
	}
	smart := mode == "smart" || mode == "global"
	lat, jit := s.delay(now)
	if lat == 0 && r.id.udp && r.peer != nil && r.peer.retryAt.IsZero() {
		lat, jit = r.peer.delay(now)
	}
	c.latency = lat
	if lat == 0 {
		// 缺测或过期时不给零延迟优势；没有任何测量时仍按负载分散。
		lat = checkTimeout.Seconds()*1000 + float64(c.active)/weight
		if smart {
			lat = 100
		}
	}
	penalty := s.riskPct(now)/100 + 0.25*float64(min(s.failures, 3))
	delay := lat + 2*jit + 500*penalty
	if mode == "latency" {
		c.cost = delay
		return c
	}

	c.rate = s.sampleRate(now)
	if r.peer != nil {
		c.rate += r.peer.sampleRate(now)
		c.active += r.peer.active.Load()
	}
	// 先合计本机两种承载，再计一次其他上游及未来增量。容量优先级为手动、
	// 本出口估算、组内最低已知值，全部未知时每 1 Mbps 折算为一份连接负载。
	rate := c.rate + float64(h.OtherBPS) + float64(h.ReserveBPS)
	active := float64(c.active) + float64(h.OtherActive)
	const bytesPerMbps = 125000
	c.capacity = float64(r.capacity)
	if c.capacity == 0 {
		c.capacity = h.EstimatedMbps
	}
	if c.capacity == 0 {
		c.capacity = minCapacity
	}
	cost := (active + 1 + rate/bytesPerMbps) / weight
	if c.capacity > 0 {
		capacity := c.capacity * bytesPerMbps
		free := max(capacity-rate, 0.02*capacity/(1+rate/capacity))
		cost = (active + 1) / (weight * free)
	}
	if smart {
		_, score := s.health(now)
		cost *= (1 + delay/100) * 100 / float64(max(20, score))
		cost *= 1 + h.RiskPct/100
	} else {
		cost *= 1 + penalty
	}
	c.cost = cost
	return c
}

// 等待同一个复用拨号或输掉传输握手竞速时只归还预留。
func (a *reservation) discard() {
	healthMu.Lock()
	s := a.r.state
	if a.trial {
		s.checking = false
	}
	s.active.Add(-1)
	healthMu.Unlock()
	a.mux.release()
}

// 同一出口组可能同时用作其他规则的主组。按本次实际调用链记录主备。
func (a *reservation) established(c net.Conn, ruleID uint, backup bool) net.Conn {
	if d := a.decision; d != nil {
		d.RuleID, d.Backup = ruleID, backup
	}
	return a.finish(c, true)
}

// c 非空代表一次真正的分派。业务目标返回 ERR 只证明出口可用，
// 不增加分派数、延迟样本或主动探测失败次数。
func (a *reservation) finish(c net.Conn, reachable bool) net.Conn {
	if c == nil {
		defer a.mux.release()
	}
	healthMu.Lock()
	defer healthMu.Unlock()
	s := a.r.state
	now := time.Now()
	if a.trial {
		s.checking = false
	}
	if a.generation == s.generation {
		a.r.result(now, reachable)
	}
	if c == nil {
		s.active.Add(-1)
		return nil
	}
	s.selected++
	if a.decision != nil {
		recentDecisions.add(*a.decision, now)
	}
	return &tunnelConn{Conn: c, counter: &s.active, bytes: &s.total, mux: a.mux}
}
