package main

import (
	"container/list"
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// bucket 是一个令牌桶，rate 为字节/秒，0 表示不限速。最多攒 1 秒的突发量。
type bucket struct {
	enabled atomic.Bool
	step    atomic.Int64
	mu      sync.Mutex
	rate    float64
	tokens  float64
	last    time.Time
	queue   list.List
}

// 只让队首使用一个定时器。后来的连接不会透支已有额度，撤销时能直接离队。
// 大包分段取得令牌，每次最多占用约 50ms 的份额，再把机会交给其他等待者。
func (b *bucket) waitUntil(ctx context.Context, n int) bool {
	if !b.enabled.Load() || n <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	left := float64(n)
	var wake chan struct{}
	var elem *list.Element
	remove := func() {
		head := elem == b.queue.Front()
		b.queue.Remove(elem)
		if head {
			b.wakeHead()
		}
	}
	for {
		if b.rate <= 0 || ctx.Err() != nil {
			if elem != nil {
				remove()
			}
			return ctx.Err() == nil
		}
		if b.queue.Front() == elem {
			now := time.Now()
			if !b.last.IsZero() {
				b.tokens = min(b.rate, b.tokens+now.Sub(b.last).Seconds()*b.rate)
			}
			b.last = now
			quantum := min(left, max(1, b.rate/20))
			if b.tokens >= quantum {
				left -= quantum
				b.tokens -= quantum
				if left <= 0 {
					if elem != nil {
						remove()
					}
					return true
				}
				if elem != nil && b.queue.Len() > 1 {
					b.queue.MoveToBack(elem)
					b.wakeHead()
				}
				continue
			}
		}
		if elem == nil {
			wake = make(chan struct{}, 1)
			elem = b.queue.PushBack(wake)
		}
		var timer *time.Timer
		var ready <-chan time.Time
		if b.queue.Front() == elem {
			bytes := min(left, max(1, b.rate/20)) - b.tokens
			timer = time.NewTimer(time.Duration(bytes / b.rate * float64(time.Second)))
			ready = timer.C
		}
		b.mu.Unlock()
		select {
		case <-ready:
		case <-wake:
		case <-ctx.Done():
		}
		if timer != nil {
			timer.Stop()
		}
		b.mu.Lock()
	}
}

func (b *bucket) wakeHead() {
	if elem := b.queue.Front(); elem != nil {
		select {
		case elem.Value.(chan struct{}) <- struct{}{}:
		default:
		}
	}
}

func (b *bucket) wait(n int) { b.waitUntil(context.Background(), n) }

func (b *bucket) setRate(r float64) {
	b.mu.Lock()
	if b.rate != r {
		b.rate, b.tokens, b.last = r, 0, time.Time{}
		b.step.Store(int64(min(32768, max(1, r/20))))
		b.enabled.Store(r > 0)
		b.wakeHead()
	}
	b.mu.Unlock()
}

// limPair 上行、下行各一个桶，互不影响。
type limPair struct{ up, down bucket }

func (p *limPair) dir(up bool) *bucket {
	if up {
		return &p.up
	}
	return &p.down
}

type limitKey struct {
	id   uint
	user bool
}

var (
	limMu    sync.Mutex
	limiters = map[limitKey]*limPair{}
)

// limiter 返回某个 key（用户或规则）的限速器，并把速率更新为最新值。
// 同一个 key 始终是同一个对象，所以改速率对已有连接立即生效。
func limiter(key limitKey, rate int64) *limPair {
	limMu.Lock()
	p := limiters[key]
	if p == nil {
		p = &limPair{}
		limiters[key] = p
	}
	limMu.Unlock()
	p.up.setRate(float64(rate))
	p.down.setRate(float64(rate))
	return p
}

// 只在发布配置时绑定共享桶。旧连接即使很晚才完成握手，也不能把最新速率改回去。
func bindLimits(c *ruleCfg) []*limPair {
	return []*limPair{
		limiter(limitKey{id: c.UserID, user: true}, c.UserSpeed),
		limiter(limitKey{id: c.ID}, c.RuleSpeed),
	}
}

func trimLimits(want map[uint]*ruleCfg) {
	limMu.Lock()
	defer limMu.Unlock()
	users := make(map[uint]bool, len(want))
	for _, c := range want {
		users[c.UserID] = true
	}
	for k := range limiters {
		if (k.user && !users[k.id]) || (!k.user && want[k.id] == nil) {
			limiters[k].up.setRate(0)
			limiters[k].down.setRate(0)
			delete(limiters, k)
		}
	}
}

// ---------- 用户连接数限制 ----------

var (
	userConnMu sync.Mutex
	userConns  = map[uint]int{}
)

// acquireUserConn 在用户的并发连接数未达上限时放行。limit 为 0 表示不限。
func acquireUserConn(user uint, limit int) bool {
	userConnMu.Lock()
	defer userConnMu.Unlock()
	if limit > 0 && userConns[user] >= limit {
		return false
	}
	userConns[user]++
	return true
}

func releaseUserConn(user uint) {
	userConnMu.Lock()
	if userConns[user]--; userConns[user] <= 0 {
		delete(userConns, user)
	}
	userConnMu.Unlock()
}

// ---------- IP 数限制 ----------

// ipTracker 统计每个用户当前有多少个不同的来源 IP 在线（本节点范围内）。
type ipTracker struct {
	mu sync.Mutex
	m  map[uint]map[string]int
}

// ips 按用户统计，ruleIPs 按规则统计
var (
	ips     = &ipTracker{m: map[uint]map[string]int{}}
	ruleIPs = &ipTracker{m: map[uint]map[string]int{}}
)

// acquire 在该 IP 已在线或未达上限时放行。limit 为 0 表示不限。
func (t *ipTracker) acquire(user uint, ip string, limit int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	m := t.m[user]
	if m == nil {
		m = map[string]int{}
		t.m[user] = m
	}
	if limit > 0 && m[ip] == 0 && len(m) >= limit {
		return false
	}
	m[ip]++
	return true
}

func (t *ipTracker) release(user uint, ip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	m := t.m[user]
	if m[ip]--; m[ip] <= 0 {
		delete(m, ip)
		if len(m) == 0 {
			delete(t.m, user)
		}
	}
}
