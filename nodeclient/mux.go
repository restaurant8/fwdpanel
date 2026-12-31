package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
)

// 连接复用：每个出口平时使用一条物理隧道，高并发时按需补到两条，两条同时持续传输大流量时最多三条。每个用户连接占一条流。
// 这样新连接不用再做 TCP/TLS 握手。出口组的高级配置里 "mux": false 可以关闭。
//
// 复用连接建立时先发一行  MUX <时间戳> <签名>\n ，出口回 OK\n ，之后就是 yamux 会话；
// 每条流的开头仍然是和不复用时一样的握手行。

func muxConfig() *yamux.Config {
	c := yamux.DefaultConfig()
	c.LogOutput = io.Discard
	c.MaxStreamWindowSize = 4 << 20
	c.KeepAliveInterval = 20 * time.Second
	return c
}

func muxSig(key string, ts int64) string {
	m := hmac.New(sha256.New, []byte(key))
	fmt.Fprintf(m, "mux|%d", ts)
	return hex.EncodeToString(m.Sum(nil))
}

func muxNonceSig(key string, ts int64, nonce string) string {
	m := hmac.New(sha256.New, []byte(key))
	fmt.Fprintf(m, "mux2|%d|%s", ts, nonce)
	return hex.EncodeToString(m.Sum(nil))
}
func verifyMux(line, key string, required bool) bool {
	f := strings.Fields(line)
	if (len(f) != 3 && len(f) != 4) || key == "" || f[0] != "MUX" {
		return false
	}
	ts, err := strconv.ParseInt(f[1], 10, 64)
	if d := time.Now().Unix() - ts; err != nil || d > helloMaxSkew || d < -helloMaxSkew {
		return false
	}
	if len(f) == 4 {
		return hmac.Equal([]byte(muxNonceSig(key, ts, f[2])), []byte(f[3])) && plaintextNonces.accept(f[2], ts)
	}
	return !required && hmac.Equal([]byte(muxSig(key, ts)), []byte(f[2]))
}

// 同一拨号的等待者只退回连接预留，不重复计一次失败。
var errSharedMuxDial = errors.New("已有同一复用拨号失败")

func muxHandshake(c net.Conn, key string, deadline time.Time) error {
	return sendMuxHandshake(c, key, deadline, false)
}
func sendMuxHandshake(c net.Conn, key string, deadline time.Time, nonce bool) error {
	ts := time.Now().Unix()
	if err := c.SetDeadline(deadline); err != nil {
		return err
	}
	var err error
	if nonce {
		n := freshNonce()
		_, err = fmt.Fprintf(c, "MUX %d %s %s\n", ts, n, muxNonceSig(key, ts, n))
	} else {
		_, err = fmt.Fprintf(c, "MUX %d %s\n", ts, muxSig(key, ts))
	}
	if err != nil {
		return err
	}
	reply, err := readTunnelReply(c, 256)
	if err != nil {
		return err
	}
	if reply != "OK" {
		return errors.New(reply)
	}
	return c.SetDeadline(time.Time{})
}

// 每条路由由配置和已预留的请求共同持有。停止复用后允许已建立的流自然排空。
// 同一时刻只允许一个物理拨号，无论是首连、重连还是为大流量分流。
type muxEntry struct {
	refs     atomic.Int64
	mu       sync.Mutex
	links    []*muxLink
	dial     *muxDial
	failedAt time.Time
	lastErr  error
	retryAt  time.Time
	backoff  retryBackoff
	trim     *time.Timer
}

func (e *muxEntry) release() {
	if e == nil || e.refs.Add(-1) != 0 {
		return
	}
	e.mu.Lock()
	if e.dial != nil {
		e.dial.cancel()
		e.dial = nil
	}
	if e.trim != nil {
		e.trim.Stop()
		e.trim = nil
	}
	links := e.links
	e.links = nil
	e.mu.Unlock()
	for _, s := range links {
		s.Close()
	}
}

// 必须在锁内预留，避免回收计时器抢先关闭即将开流的会话。
func (e *muxEntry) reserveLocked(s *muxLink) *muxLink {
	s.opening.Add(1)
	s.idle = false
	return s
}

// 仅持有同一路由的物理连接。忽略失败的开流所在连接，重试时也按活跃度和负载选路。
func (e *muxEntry) bestExceptLocked(now time.Time, skip *muxLink) (*muxLink, int) {
	e.links = slices.DeleteFunc(e.links, func(s *muxLink) bool { return s.IsClosed() })
	var best *muxLink
	var bestStale bool
	var score int
	for i, s := range e.links {
		// 两条常用连接都忙或静默时，才把预备连接纳入日常选路。
		if i == 2 && skip == nil && !bestStale && score < muxPressure {
			break
		}
		if s == skip {
			continue
		}
		cost := s.cost(now)
		stale := s.wire.live.stale(now)
		if best == nil || (!stale && bestStale) || (stale == bestStale && cost < score) {
			best, score, bestStale = s, cost, stale
		}
	}
	return best, score
}

func (e *muxEntry) bestLocked(now time.Time) (*muxLink, int) {
	return e.bestExceptLocked(now, nil)
}

// 普通并发只增至两条。已有两条连接各自有持续大流量时，才给后续小请求留出一条空闲通道。
func (e *muxEntry) canExpandLocked(now time.Time) bool {
	switch len(e.links) {
	case 1:
		return !now.Before(e.retryAt)
	case 2:
		if e.backoff != 0 && now.Before(e.retryAt) {
			return false
		}
		t := int64(now.Sub(muxLiveClock))
		for _, s := range e.links {
			if t >= s.wire.heavyUntil.Load() || s.NumStreams() == 0 {
				return false
			}
		}
		return true
	}
	return false
}

func (e *muxEntry) ready() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	s, score := e.bestLocked(now)
	return s != nil && score < muxPressure && !s.wire.live.stale(now)
}

// 只为多连接路由设定回收计时器。连续两次检查间完全未被使用才回收，保留一条。
func (e *muxEntry) trimIdle() {
	e.mu.Lock()
	e.trim = nil
	e.bestLocked(time.Now())
	var retired []*muxLink
	for i := len(e.links) - 1; i >= 0 && len(e.links) > 1; i-- {
		s := e.links[i]
		free := s.opening.Load() == 0 && s.NumStreams() == 0
		if free && s.idle {
			retired = append(retired, s)
			e.links = slices.Delete(e.links, i, i+1)
		} else {
			s.idle = free
		}
	}
	if len(e.links) > 1 {
		e.trim = time.AfterFunc(muxIdleCheck, e.trimIdle)
	}
	e.mu.Unlock()
	for _, s := range retired {
		s.Close()
	}
}

type muxDial struct {
	started time.Time
	done    chan struct{}
	cancel  context.CancelFunc
	waiting int
	err     error
	counted atomic.Bool
	spill   chan struct{}
	timer   *time.Timer
}

// 仅保存标识。预热前重新检查当前配置，不使用已撤下的出口或旧的节点身份。
type muxWarmup struct {
	entry *muxEntry
	id    routeKey
}

func (w *muxWarmup) start() {
	healthMu.Lock()
	r := routes[w.id]
	if r == nil || r.mux != w.entry || !r.state.available(time.Now()) {
		healthMu.Unlock()
		return
	}
	out := r.out
	healthMu.Unlock()
	e := w.entry
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	s, _ := e.bestLocked(now)
	if e.refs.Load() == 0 || e.dial != nil || s == nil || !e.canExpandLocked(now) || !s.wire.busy(now) || s.NumStreams() == 0 {
		return
	}
	e.startDialLocked(out, w.id)
}

func (e *muxEntry) startDialLocked(out *outCfg, id routeKey) *muxDial {
	setup, cancel := context.WithTimeout(context.Background(), dialTimeout)
	p := &muxDial{started: time.Now(), done: make(chan struct{}), cancel: cancel}
	e.dial = p
	go e.connect(setup, p, out, id)
	return p
}

func (e *muxEntry) connect(ctx context.Context, p *muxDial, out *outCfg, id routeKey) {
	defer p.cancel()
	var link *muxLink
	c, err := dialTransportContext(ctx, out, id)
	if err == nil {
		deadline, _ := ctx.Deadline()
		stop := context.AfterFunc(ctx, func() { c.Close() })
		err = sendMuxHandshake(c, out.Key, deadline, out.signPlaintext())
		if !stop() && err == nil {
			err = ctx.Err()
		}
		if err == nil {
			link, err = newMuxLink(c)
		}
		if err != nil {
			c.Close()
		}
	}
	e.mu.Lock()
	abandoned := e.dial != p
	if !abandoned {
		e.dial = nil
		now := time.Now()
		current, _ := e.bestLocked(now)
		switch {
		case err == nil:
			link.wire.warm.Store(&muxWarmup{entry: e, id: id})
			e.backoff = 0
			e.links = append(e.links, link)
			go e.watchRetirement(link)
			if current == nil {
				e.retryAt = time.Time{}
			} else {
				e.retryAt = now.Add(time.Second)
				if e.trim == nil {
					e.trim = time.AfterFunc(muxIdleCheck, e.trimIdle)
				}
			}
		case current != nil:
			// 补充连接失败只限制后续扩容，不能让健康的原连接跟着进入熔断。
			e.retryAt = now.Add(e.backoff.next())
		default:
			e.failedAt, e.lastErr = now, err
		}
	}
	p.err = err
	if p.timer != nil {
		p.timer.Stop()
	}
	close(p.done)
	e.mu.Unlock()
	if abandoned && link != nil {
		link.Close()
	}
}

func (e *muxEntry) session(ctx context.Context, out *outCfg, id routeKey) (*muxLink, error) {
	queued := time.Now()
	e.mu.Lock()
	s, score := e.bestLocked(queued)
	if s != nil && (score < muxPressure || !e.canExpandLocked(queued)) {
		e.reserveLocked(s)
		e.mu.Unlock()
		return s, nil
	}
	if s == nil && queued.Before(e.failedAt) {
		err := fmt.Errorf("%w: %v", errSharedMuxDial, e.lastErr)
		e.mu.Unlock()
		return nil, err
	}
	p := e.dial
	if p == nil {
		p = e.startDialLocked(out, id)
	}
	// 并发较高但尚无大流量时只在后台建连。已有大流量才给新连接短暂的准备时间。
	var timeout <-chan struct{}
	if s != nil {
		// 同一次扩容的等待者共享截止时间。预算用完后直接沿用原连接。
		remaining := muxSpillWait - time.Since(p.started)
		if !s.wire.busy(queued) || remaining <= 0 {
			e.reserveLocked(s)
			e.mu.Unlock()
			return s, nil
		}
		if p.spill == nil {
			p.spill = make(chan struct{})
			p.timer = time.AfterFunc(remaining, func() { close(p.spill) })
		}
		timeout = p.spill
	}
	p.waiting++
	e.mu.Unlock()
wait:
	for {
		select {
		case <-p.done:
			break wait
		case <-ctx.Done():
			e.mu.Lock()
			p.waiting--
			if p.waiting == 0 && e.dial == p {
				e.dial = nil
				p.cancel()
			}
			e.mu.Unlock()
			return nil, ctx.Err()
		case <-timeout:
			// 同一轮扩容只等一次。超时后原连接仍能用，就不再等待。
			e.mu.Lock()
			if cur, _ := e.bestLocked(time.Now()); cur != nil {
				p.waiting--
				e.reserveLocked(cur)
				e.mu.Unlock()
				return cur, nil
			}
			e.mu.Unlock()
			timeout = nil
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if cur, _ := e.bestLocked(time.Now()); cur != nil {
		return e.reserveLocked(cur), nil
	}
	if p.err == nil {
		return nil, net.ErrClosed
	}
	if !p.counted.CompareAndSwap(false, true) {
		return nil, fmt.Errorf("%w: %v", errSharedMuxDial, p.err)
	}
	return nil, p.err
}

// 出口只在交接时开一条反向控制流。先让新请求改走其他连接，再确认
// 已经选中本连接的请求都已开流，避免 GoAway 拒绝仍在网络中的 SYN。
const muxRetire = "DRAIN/1\n"

func (e *muxEntry) watchRetirement(link *muxLink) {
	st, err := link.AcceptStream()
	if err != nil {
		return
	}
	defer st.Close()
	limit := time.Now().Add(dialTimeout)
	st.SetDeadline(limit)
	var b [len(muxRetire)]byte
	if _, err = io.ReadFull(st, b[:]); err != nil || string(b[:]) != muxRetire {
		return
	}
	e.mu.Lock()
	e.links = slices.DeleteFunc(e.links, func(s *muxLink) bool { return s == link })
	link.wire.warm.Store(nil)
	e.mu.Unlock()
	for link.opening.Load() > 0 {
		if link.IsClosed() || time.Now().After(limit) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	io.WriteString(st, "OK\n")
}

// 只在发出目标握手前重试。优先使用现成的另一条连接，
// 已取消的请求不重试，也不能因此关闭其他流仍在使用的隧道。
func (e *muxEntry) openStream(ctx context.Context, out *outCfg, id routeKey) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, err := e.session(ctx, out, id)
	if errors.Is(err, net.ErrClosed) && ctx.Err() == nil {
		// 物理拨号完成后，等待者取得预留前已收到接管通知。
		s, err = e.session(ctx, out, id)
	}
	if err != nil {
		return nil, err
	}
	st, err := s.open(ctx)
	if err == nil {
		return st, nil
	}
	// 出口交接已发送 GoAway。只移出可选池，已有流由原传输继续服务。
	// 多条物理连接可能一起交接，最多跳过原池的三条，不重放目标握手。
	for attempts := 0; errors.Is(err, yamux.ErrRemoteGoAway) && attempts < 3; attempts++ {
		e.mu.Lock()
		e.links = slices.DeleteFunc(e.links, func(link *muxLink) bool { return link == s })
		e.mu.Unlock()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		s, err = e.session(ctx, out, id)
		if err != nil {
			return nil, err
		}
		st, err = s.open(ctx)
		if err == nil {
			return st, nil
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	e.mu.Lock()
	other, _ := e.bestExceptLocked(time.Now(), s)
	if other != nil {
		e.reserveLocked(other)
	}
	e.mu.Unlock()
	if other == nil {
		if !s.IsClosed() {
			return nil, err
		}
		if other, err = e.session(ctx, out, id); err != nil {
			return nil, err
		}
	}
	st, err = other.open(ctx)
	if err != nil {
		return nil, err
	}
	return st, nil
}
