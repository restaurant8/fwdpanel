package main

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
)

// Yamux.OpenStream 在 SYN 写到本地后即可返回。长时间没收到数据的旧连接
// 先用会话自带的 Ping 核实往返，再允许发送业务目标。日常收包和保活都会刷新。
const muxIdleVerify = 10 * time.Second

var muxLiveClock = time.Now()

type muxLiveness struct {
	last atomic.Int64
	mu   sync.Mutex
	ping *muxProof
}

type muxProof struct {
	done    chan struct{}
	err     error
	counted atomic.Bool
}

func (l *muxLiveness) received() { l.last.Store(int64(time.Since(muxLiveClock))) }
func (l *muxLiveness) stale(now time.Time) bool {
	return now.Sub(muxLiveClock)-time.Duration(l.last.Load()) >= muxIdleVerify
}

// 每条物理连接最多一个确认在途。等待者超时或竞速取消，仅停止自己的等待，
// 保留原连接和其他流。Ping 本身由 yamux 的写入和应答超时保护。
func (l *muxLiveness) verify(ctx context.Context, s *yamux.Session) error {
	if !l.stale(time.Now()) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	if !l.stale(time.Now()) {
		l.mu.Unlock()
		return nil
	}
	p := l.ping
	if p == nil {
		p = &muxProof{done: make(chan struct{})}
		l.ping = p
		go func() {
			_, p.err = s.Ping()
			if p.err == nil {
				l.received()
			}
			l.mu.Lock()
			l.ping = nil
			close(p.done)
			l.mu.Unlock()
		}()
	}
	l.mu.Unlock()
	timer := time.NewTimer(dialTimeout)
	defer timer.Stop()
	var err error
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		err = p.err
	case <-timer.C:
		err = context.DeadlineExceeded
	}
	if err != nil && !p.counted.CompareAndSwap(false, true) {
		return fmt.Errorf("%w: %v", errSharedMuxDial, err)
	}
	return err
}
