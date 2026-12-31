package main

import (
	"cmp"
	"math"
	"math/bits"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	checkPeriod      = 5 * time.Second
	checkTimeout     = 3 * time.Second
	checkConcurrency = 16
	checkWindow      = 20
	measurementTTL   = 45 * time.Second
)

type routeMetric struct {
	LossPct             float64 `json:"loss_pct"`
	LossSamples         int     `json:"loss_samples"`
	GroupID             uint    `json:"group_id"`
	NodeID              uint    `json:"node_id"`
	Transport           string  `json:"transport"`
	State               string  `json:"state"`
	Schedule            string  `json:"schedule"`
	LatencyMS           float64 `json:"latency_ms"`
	JitterMS            float64 `json:"jitter_ms"`
	FailurePct          float64 `json:"failure_pct"`
	Score               int     `json:"score"`
	Samples             int     `json:"samples"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	Active              int     `json:"active"`
	RateBPS             int64   `json:"rate_bps"`
	CapacityMbps        int     `json:"capacity_mbps"`
	Selected            uint64  `json:"selected"`
	LastCheck           int64   `json:"last_check"`
	RetryAt             int64   `json:"retry_at"`
	Backup              bool    `json:"backup"`
	Weight              int     `json:"weight"`
	OpsPct              int     `json:"ops_pct"`
}

// 同地址不同端口、协议或密钥不得共享熔断状态。仅将无地址、无密钥的
// routeMetric 发给面板。反向隧道由已有的会话保活，不主动回连。
type routeKey struct {
	group, node                                   uint
	addr, key, proto, host, path, sni, alpn, pins string
	udp                                           bool
}

func endpointKey(out *outCfg, addr string, i int, udp bool) routeKey {
	k := routeKey{addr: addr, key: out.Key, group: out.GroupID, udp: udp}
	if i < len(out.NodeIDs) {
		k.node = out.NodeIDs[i]
	}
	if !udp {
		k.proto, k.host, k.path = out.Proto, out.WSHost, out.WSPath
		if tlsProtocol(k.proto) {
			k.pins = out.serverPins(i)
		}
		if out.TLS != nil {
			k.sni, k.alpn = out.TLS.SNI, strings.Join(out.TLS.ALPN, "\x00")
		}
	}
	return k
}

type route struct {
	id               routeKey
	out              *outCfg
	weight, capacity int
	backup           bool
	mux              *muxEntry
	state, peer      *routeState // 同节点的另一种承载仅共享流量压力、缺测时的延迟参考
}

func newRoute(id routeKey, out *outCfg, i int, backup bool) *route {
	r := &route{id: id, out: out, backup: backup, weight: 1}
	if i < len(out.Weights) && out.Weights[i] > 0 {
		r.weight = out.Weights[i]
	}
	if i < len(out.CapacityMbps) {
		r.capacity = max(0, out.CapacityMbps[i])
	}
	return r
}

type routeState struct {
	lossWindow
	active     atomic.Int64
	total      atomic.Int64 // 双向业务字节，不含探测和握手
	selected   uint64
	lastBytes  int64
	lastSample time.Time
	rate       float64

	latency, jitter                           float64
	lastDelay, lastCheck, lastGood            time.Time
	window                                    uint32 // 仅主动探测，最低位为最新，1 表示失败
	samples, failures, backoff, confirmations int
	nextCheck, retryAt, slowUntil             time.Time
	checking                                  bool
	generation                                uint64 // 熔断前已发出的握手不可提前解除熔断
	recovery                                  localRecovery
}

var (
	// 只在登记、统计和选路时持锁，拨号、握手和业务读写均在锁外完成。
	healthMu      sync.Mutex
	routes        map[routeKey]*route
	orderedRoutes []*route
	healthState   = map[string]*egressState{}
	healthAddrs   atomic.Pointer[[]string] // 原有直连多目标 failover 检查列表
)

// 直连目标与隧道使用独立的故障表，保留原有冷却和 TCP 重试。
type egressState struct {
	fails                int
	downUntil, nextCheck time.Time
	lastOK, slowUntil    time.Time
	checking             bool
}

func targetResult(addr string, err error, maxFail, timeout int) {
	if err == nil {
		egressOK(addr)
		return
	}
	egressFail(addr, maxFail, time.Duration(timeout)*time.Second)
}

func egressDown(addr string) bool {
	healthMu.Lock()
	defer healthMu.Unlock()
	s := healthState[addr]
	return s != nil && time.Now().Before(s.downUntil)
}

func egressFail(addr string, maxFail int, timeout time.Duration) {
	if maxFail <= 0 {
		maxFail = 3
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	healthMu.Lock()
	defer healthMu.Unlock()
	if s := healthState[addr]; s != nil {
		if s.fails++; s.fails >= maxFail {
			s.downUntil = time.Now().Add(timeout)
		}
	}
}

// 调用方持有 healthMu。
func (s *egressState) success(now time.Time) {
	s.fails, s.downUntil, s.slowUntil, s.lastOK = 0, time.Time{}, time.Time{}, now
}

func egressOK(addr string) {
	healthMu.Lock()
	if s := healthState[addr]; s != nil {
		s.success(time.Now())
	}
	healthMu.Unlock()
}

// 每轮同步重新生成检查范围。规则共用同一出口只检查一次，移除的地址
// 不再排队；现有连接持有自己的计数器直到关闭。
func watchEgress(rules []ruleCfg) {
	next := make(map[routeKey]*route)
	peers := make(map[routeKey]routeKey)
	var ordered []*route
	direct := map[string]*egressState{}
	var list []string
	add := func(id routeKey, o *outCfg, i int, backup bool) {
		if id.addr == "" {
			return
		}
		if r := next[id]; r != nil {
			r.backup = r.backup && backup
			return
		}
		r := newRoute(id, o, i, backup)
		next[id] = r
		ordered = append(ordered, r)
	}
	for i := range rules {
		r := &rules[i]
		if !r.PublicOnly && r.Out == nil && r.Next == nil && len(r.Targets) > 1 && r.LB == "failover" && r.Proto != "udp" {
			for _, a := range r.Targets {
				if _, ok := direct[a]; !ok && a != "" {
					direct[a] = nil
					list = append(list, a)
				}
			}
		}
		for _, first := range []*outCfg{r.Out, r.Next} {
			for o := first; o != nil; o = o.Fallback {
				if o.Reverse || o.Key == "" {
					continue
				}
				native := first == r.Out && normProto(r.Proto) != "tcp" && tlsModeOf(r) == 0 && len(o.UDPAddrs) > 0
				for j, a := range o.Addrs {
					tcp := endpointKey(o, a, j, false)
					if !native || r.Proto != "udp" {
						add(tcp, o, j, o != first)
					}
					if native && j < len(o.UDPAddrs) {
						udp := endpointKey(o, o.UDPAddrs[j], j, true)
						add(udp, o, j, o != first)
						peers[tcp], peers[udp] = udp, tcp
					}
				}
			}
		}
	}
	slices.SortStableFunc(ordered, func(a, b *route) int {
		if a.id.udp != b.id.udp && a.id.group == b.id.group && a.id.node == b.id.node {
			if a.id.udp {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(a.id.group, b.id.group), cmp.Compare(a.id.node, b.id.node), cmp.Compare(a.id.addr, b.id.addr))
	})
	healthMu.Lock()
	now := time.Now()
	for k, r := range next {
		if prev := routes[k]; prev != nil {
			r.state = prev.state
			if r.out.Schedule != "global" || prev.out.Schedule != "global" {
				r.state.recovery = localRecovery{}
			}
			if r.out.Mux {
				r.mux = prev.mux
			}
		} else {
			r.state = &routeState{lastSample: now}
		}
		if !k.udp && r.out.Mux && r.mux == nil {
			r.mux = new(muxEntry)
			r.mux.refs.Store(1)
		}
	}
	for k, other := range peers {
		if r, p := next[k], next[other]; r != nil && p != nil {
			r.peer = p.state
		}
	}
	for a := range direct {
		if s := healthState[a]; s != nil {
			direct[a] = s
		} else {
			direct[a] = &egressState{nextCheck: now.Add(10 * time.Second)}
		}
	}
	var retired []*muxEntry
	for k, prev := range routes {
		if prev.mux != nil && (next[k] == nil || next[k].mux != prev.mux) {
			retired = append(retired, prev.mux)
		}
	}
	routes, orderedRoutes, healthState = next, ordered, direct
	healthAddrs.Store(&list)
	healthMu.Unlock()
	for _, m := range retired {
		m.release()
	}
}

func (s *routeState) sampleRate(now time.Time) float64 {
	if d := now.Sub(s.lastSample); d >= time.Second {
		total := s.total.Load()
		current := float64(total-s.lastBytes) / d.Seconds()
		// 时间加权，调度和上报频率不会改变衰减速度。空闲时自然归零。
		s.rate += (current - s.rate) * (1 - math.Exp2(-d.Seconds()/2))
		s.lastSample, s.lastBytes = now, total
	}
	return s.rate
}

func (s *routeState) recordProbe(now time.Time, elapsed time.Duration, ok bool) {
	s.lastCheck = now
	s.window = (s.window << 1) & ((1 << checkWindow) - 1)
	s.samples = min(s.samples+1, checkWindow)
	if !ok {
		s.window |= 1
		return
	}
	ms := float64(elapsed) / float64(time.Millisecond)
	if s.lastDelay.IsZero() || now.Sub(s.lastDelay) > measurementTTL {
		s.latency, s.jitter = ms, 0
	} else {
		s.jitter += (math.Abs(ms-s.latency) - s.jitter) / 4
		s.latency += (ms - s.latency) / 4
	}
	s.lastDelay = now
}

func (s *routeState) failurePct() float64 {
	if s.samples == 0 {
		return 0
	}
	return 100 * float64(bits.OnesCount32(s.window)) / float64(s.samples)
}

// 主动和被动都可触发熔断。只有单个半开探测（关闭检查时为真实请求）
// 可以确认恢复，避免旧连接或突发并发把故障节点立即放回候选池。
func (r *route) result(now time.Time, ok bool) {
	s := r.state
	blocked := !s.retryAt.IsZero()
	if ok {
		if s.recovery.active && s.failures == 0 {
			if gap := now.Sub(s.lastGood); gap > 0 && gap <= measurementTTL {
				s.recovery.healthy += gap
				r.checkRecovery(now)
			}
		}
		s.failures, s.lastGood, s.slowUntil = 0, now, time.Time{}
		if !blocked {
			return
		}
		s.confirmations++
		if s.confirmations < 2 {
			s.retryAt = now.Add(time.Second)
			return
		}
		s.retryAt, s.confirmations, s.backoff = time.Time{}, 0, 0
		// 主动和被动断路均可能在两次上报之间恢复，独立保留本机回切进度。
		if r.out.Schedule == "global" {
			s.recovery = localRecovery{active: true}
			r.checkRecovery(now)
		}
		s.generation++
		return
	}
	s.failures++
	limit := r.out.MaxFail
	if limit <= 0 {
		limit = 3
	}
	if !blocked && s.failures < limit {
		if s.recovery.active {
			s.recovery = localRecovery{active: true} // 回切期再次失败，即使未到熔断阈值也立即降回起点。
		}
		return
	}
	seconds := min(5<<s.backoff, 30)
	// 用户显式指定的停用时长优先，保留已有配置的语义。
	if r.out.FailTimeout > 0 {
		seconds = min(r.out.FailTimeout, 86400)
	}
	s.backoff = min(3, s.backoff+1)
	s.retryAt = now.Add(time.Duration(seconds) * time.Second)
	s.recovery = localRecovery{}
	s.confirmations = 0
	s.generation++
}

func (s *routeState) delay(now time.Time) (float64, float64) {
	if s.lastDelay.IsZero() || now.Sub(s.lastDelay) > measurementTTL {
		return 0, 0
	}
	return s.latency, s.jitter
}

// 过期数值不参与调度。握手失败和 DTLS 回包丢失的样本定义不同，
// 取较大者施加惩罚，不把两个窗口相加。
func (s *routeState) riskPct(now time.Time) float64 {
	loss, _ := s.lossStats(now)
	if now.Sub(s.lastCheck) > measurementTTL {
		return loss
	}
	return max(loss, s.failurePct())
}

func (s *routeState) health(now time.Time) (string, int) {
	lat, jit := s.delay(now)
	score := 100 - 25*lat/(lat+100) - 15*jit/(jit+50) - 0.60*s.riskPct(now) - 15*float64(min(s.failures, 3))
	n := max(1, int(math.Round(score)))
	switch {
	case s.confirmations > 0:
		return "recovering", min(n, 40)
	case !s.retryAt.IsZero():
		return "down", 0
	case s.failures > 0:
		return "degraded", n
	case s.lastGood.IsZero() || now.Sub(s.lastGood) > measurementTTL:
		return "unknown", 50
	default:
		return "healthy", n
	}
}

func routeSnapshot() []routeMetric {
	healthMu.Lock()
	defer healthMu.Unlock()
	now := time.Now()
	// 多一条供上报方判断是否截断。
	list := orderedRoutes[:min(len(orderedRoutes), 129)]
	ms := make([]routeMetric, 0, len(list))
	for _, r := range list {
		s := r.state
		state, score := s.health(now)
		lat, jit := s.delay(now)
		m := routeMetric{
			GroupID: r.id.group, NodeID: r.id.node, Transport: "tcp", State: state, Schedule: scheduleOf(r.out),
			LatencyMS: math.Round(lat*100) / 100, JitterMS: math.Round(jit*100) / 100, FailurePct: math.Round(s.failurePct()*100) / 100,
			Score: score, Samples: s.samples, ConsecutiveFailures: s.failures, Active: int(s.active.Load()), RateBPS: int64(s.sampleRate(now)),
			CapacityMbps: r.capacity, Selected: s.selected, Backup: r.backup, Weight: r.weight,
		}
		m.LossPct, m.LossSamples = s.lossStats(now)
		if m.Schedule == "global" {
			hints, _ := hintsForGroup(r.out, r.out.addresses(r.id.udp), now)
			m.OpsPct, _ = r.opsPercent(hints.get(r.id))
		}
		if r.id.udp {
			m.Transport = "udp"
		}
		if !s.lastCheck.IsZero() {
			m.LastCheck = s.lastCheck.Unix()
		}
		if !s.retryAt.IsZero() {
			m.RetryAt = s.retryAt.Unix()
		}
		ms = append(ms, m)
	}
	return ms
}
