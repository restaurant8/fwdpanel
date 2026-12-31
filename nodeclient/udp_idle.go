package main

import (
	"net"
	"sync"
	"time"
)

// 任一方向有数据都视为活跃。每个会话仅挂一个计时器，不在每包上反复修改
// 底层 socket 的读截止时间。流式隧道中间可能正读到半个长度头，不能超时重读。
type datagramIdle struct {
	mu       sync.Mutex
	last     time.Time
	interval time.Duration
	timer    *time.Timer
	conns    []net.Conn
}

func watchDatagrams(interval time.Duration, conns ...net.Conn) *datagramIdle {
	d := &datagramIdle{last: time.Now(), interval: interval, conns: conns}
	d.mu.Lock()
	d.timer = time.AfterFunc(interval, d.check)
	d.mu.Unlock()
	return d
}

func (d *datagramIdle) touch() {
	d.mu.Lock()
	d.last = time.Now()
	d.mu.Unlock()
}

func (d *datagramIdle) stop() {
	d.mu.Lock()
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	d.mu.Unlock()
}

func (d *datagramIdle) check() {
	d.mu.Lock()
	if d.timer == nil {
		d.mu.Unlock()
		return
	}
	if remaining := d.interval - time.Since(d.last); remaining > 0 {
		d.timer.Reset(remaining)
		d.mu.Unlock()
		return
	}
	d.timer = nil
	d.mu.Unlock()
	for _, c := range d.conns {
		c.SetReadDeadline(time.Now())
		c.Close()
	}
}
