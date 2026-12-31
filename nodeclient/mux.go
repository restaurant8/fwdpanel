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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
)

// 连接复用：每个出口平时使用一条物理隧道，拥挤时按需补到两条。每个用户连接占一条流。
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

func verifyMux(line, key string) bool {
	f := strings.Fields(line)
	if len(f) != 3 || key == "" {
		return false
	}
	ts, err := strconv.ParseInt(f[1], 10, 64)
	if d := time.Now().Unix() - ts; err != nil || d > helloMaxSkew || d < -helloMaxSkew {
		return false
	}
	return hmac.Equal([]byte(muxSig(key, ts)), []byte(f[2]))
}

// 同一拨号的等待者只退回连接预留，不重复计一次失败。
var errSharedMuxDial = errors.New("已有同一复用拨号失败")

func muxHandshake(c net.Conn, key string, deadline time.Time) error {
	ts := time.Now().Unix()
	if err := c.SetDeadline(deadline); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(c, "MUX %d %s\n", ts, muxSig(key, ts)); err != nil {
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
	s, extra *muxLink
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
	first, second := e.s, e.extra
	e.s, e.extra = nil, nil
	e.mu.Unlock()
	if first != nil {
		first.Close()
	}
	if second != nil {
		second.Close()
	}
}

// 必须在锁内预留，避免回收计时器抢先关闭即将开流的会话。
func (e *muxEntry) reserveLocked(s *muxLink) *muxLink {
	s.opening.Add(1)
	s.idle = false
	return s
}

func (e *muxEntry) bestLocked(now time.Time) (*muxLink, int) {
	if e.s != nil && e.s.IsClosed() {
		e.s, e.extra = e.extra, nil
	}
	if e.extra != nil && e.extra.IsClosed() {
		e.extra = nil
	}
	if e.s == nil || e.s.IsClosed() {
		return nil, 0
	}
	score := e.s.cost(now)
	if e.extra != nil {
		// 已有活跃连接时，避免新流在另一条久未收包的隧道上排队等 Ping。
		alt := e.extra.cost(now)
		stale := e.s.wire.live.stale(now)
		if stale != e.extra.wire.live.stale(now) {
			if stale {
				return e.extra, alt
			}
		} else if alt < score {
			return e.extra, alt
		}
	}
	return e.s, score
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

// 仅双连接路由设定回收计时器。连续两次检查间完全未被使用才回收一条。
func (e *muxEntry) trimIdle() {
	e.mu.Lock()
	e.trim = nil
	e.bestLocked(time.Now())
	var retired *muxLink
	if e.extra != nil {
		for _, s := range []*muxLink{e.extra, e.s} {
			free := s.opening.Load() == 0 && s.NumStreams() == 0
			if free && s.idle {
				retired = s
				if s == e.s {
					e.s = e.extra
				}
				e.extra = nil
				break
			}
			s.idle = free
		}
		if retired == nil {
			e.trim = time.AfterFunc(muxIdleCheck, e.trimIdle)
		}
	}
	e.mu.Unlock()
	if retired != nil {
		retired.Close()
	}
}

type muxDial struct {
	started time.Time
	done    chan struct{}
	cancel  context.CancelFunc
	waiting int
	err     error
	counted atomic.Bool
}

func (e *muxEntry) connect(ctx context.Context, p *muxDial, out *outCfg, id routeKey) {
	defer p.cancel()
	var link *muxLink
	c, err := dialTransportContext(ctx, out, id)
	if err == nil {
		deadline, _ := ctx.Deadline()
		stop := context.AfterFunc(ctx, func() { c.Close() })
		err = muxHandshake(c, out.Key, deadline)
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
			e.backoff = 0
			if current == nil {
				e.s = link
				e.retryAt = time.Time{}
			} else {
				e.extra = link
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
	if s != nil && (score < muxPressure || e.extra != nil || queued.Before(e.retryAt)) {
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
		setup, cancel := context.WithTimeout(context.Background(), dialTimeout)
		p = &muxDial{started: time.Now(), done: make(chan struct{}), cancel: cancel}
		e.dial = p
		go e.connect(setup, p, out, id)
	}
	// 并发较高但尚无大流量时只在后台建连。已有大流量才给新连接短暂的准备时间。
	if s != nil && !s.wire.busy(queued) {
		e.reserveLocked(s)
		e.mu.Unlock()
		return s, nil
	}
	p.waiting++
	e.mu.Unlock()
	var timeout <-chan time.Time
	if s != nil {
		timer := time.NewTimer(time.Until(p.started.Add(muxSpillWait)))
		defer timer.Stop()
		timeout = timer.C
	}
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

// 只在发出目标握手前重试一次。优先使用现成的另一条连接，
// 已取消的请求不重试，也不能因此关闭其他流仍在使用的隧道。
func (e *muxEntry) openStream(ctx context.Context, out *outCfg, id routeKey) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, err := e.session(ctx, out, id)
	if err != nil {
		return nil, err
	}
	st, err := s.open(ctx)
	if err == nil {
		return st, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	e.mu.Lock()
	other := e.extra
	if s != e.s {
		other = e.s
	}
	if other != nil && !other.IsClosed() {
		e.reserveLocked(other)
	} else {
		other = nil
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
