package main

import (
	"context"
	"net"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	muxPressure   = 8
	muxMaxOpening = 128
	muxIdleCheck  = time.Minute
	muxSpillWait  = 80 * time.Millisecond
)

type muxLink struct {
	*yamux.Session
	wire      *muxWire
	opening   atomic.Int32
	openSlots chan struct{}
	idle      bool
}

// 正向和反向共用入口侧的连接活跃度、开流上限和排队估算。
func newMuxLink(c net.Conn) (*muxLink, error) {
	wire := &muxWire{Conn: c}
	wire.live.received()
	sess, err := yamux.Client(&muxWriter{Conn: wire}, muxConfig())
	if err != nil {
		return nil, err
	}
	return &muxLink{Session: sess, wire: wire, openSlots: make(chan struct{}, muxMaxOpening)}, nil
}

func (s *muxLink) cost(now time.Time) int {
	n := max(s.NumStreams(), int(s.opening.Load()))
	if n > 0 && s.wire.busy(now) {
		n += muxPressure
	}
	return n
}

// yamux 每个方向只有一个读/写协程。按方向累计大块传输，
// 短流的控制帧和单独的小包不会触发第二条连接。
type muxWindow struct {
	start           time.Time
	bytes, nextBusy int
}

type muxWire struct {
	net.Conn
	live       muxLiveness
	in, out    muxWindow
	busyUntil  atomic.Int64
	heavyUntil atomic.Int64
	writing    atomic.Int64
	warm       atomic.Pointer[muxWarmup]
}

func (w *muxWire) busy(now time.Time) bool {
	t := int64(now.Sub(muxLiveClock))
	since := w.writing.Load()
	return t < w.busyUntil.Load() || (since != 0 && t-since >= int64(100*time.Millisecond))
}

// 收包活跃度、写阻塞和流量窗口共用本次 I/O 的采样时刻。
func (w *muxWire) record(win *muxWindow, n int) int64 {
	if n < 1024 {
		return int64(time.Since(muxLiveClock))
	}
	now := time.Now()
	t := int64(now.Sub(muxLiveClock))
	if win.bytes == 0 || now.Sub(win.start) > time.Second {
		win.start, win.bytes = now, 0
		win.nextBusy = 256 << 10
	}
	win.bytes += n
	if win.bytes >= win.nextBusy {
		w.busyUntil.Store(t + int64(time.Second))
		win.nextBusy = win.bytes + (256 << 10)
	}
	// 大流独占连接时就开始准备备用传输，避免等到第一个小请求才握手。
	// 每个方向每秒最多触发一次，轻载仍只维持一条隧道。
	const warmThreshold = 2 << 20
	if win.bytes >= warmThreshold && win.bytes-n < warmThreshold {
		w.heavyUntil.Store(t + int64(time.Second))
		if warm := w.warm.Load(); warm != nil {
			go warm.start()
		}
	}
	return t
}

func (w *muxWire) Read(b []byte) (int, error) {
	n, err := w.Conn.Read(b)
	if n > 0 {
		w.live.last.Store(w.record(&w.in, n))
	}
	return n, err
}

func (w *muxWire) Write(b []byte) (int, error) {
	w.writing.Store(w.record(&w.out, len(b)))
	n, err := w.Conn.Write(b)
	w.writing.Store(0)
	return n, err
}

// OpenStream 可能在 yamux 的 SYN 队列或物理写入上等待。
// 若选路已取消，仍须关闭之后返回的孤立流，不能关闭承载其他流的共享连接。
func (s *muxLink) open(ctx context.Context) (*yamux.Stream, error) {
	defer s.opening.Add(-1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.wire.live.verify(ctx, s.Session); err != nil {
		return nil, err
	}
	type result struct {
		stream *yamux.Stream
		err    error
	}
	done := make(chan result)
	stop := make(chan struct{})
	defer close(stop)
	timer := time.NewTimer(dialTimeout)
	defer timer.Stop()
	// yamux 的同步 OpenStream 不接受 context。限制每条物理连接的在途数，
	// 即使大量请求同时取消也不会无限堆积尚未退出的后台开流协程。
	select {
	case s.openSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, context.DeadlineExceeded
	}
	go func() {
		defer func() { <-s.openSlots }()
		st, err := s.OpenStream()
		select {
		case done <- result{st, err}:
		case <-stop:
			if st != nil {
				st.Close()
			}
		}
	}()
	select {
	case v := <-done:
		return v.stream, v.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, context.DeadlineExceeded
	}
}
