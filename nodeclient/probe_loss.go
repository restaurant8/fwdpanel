package main

import (
	"context"
	"errors"
	"math"
	"math/bits"
	"net"
	"time"
)

// 仅在新的、已通过 PSK 认证的 DTLS 会话内交换固定探测帧。
// 4 个编号只在当次握手中有效，接收端不回送任意内容，也不会访问业务目标。
const (
	lossTag     = "FWP/1?"
	lossBurst   = 4
	lossTimeout = 1500 * time.Millisecond
)

func lossIndex(b []byte) int {
	if len(b) != len(lossTag)+1 || string(b[:len(lossTag)]) != lossTag || b[len(lossTag)] >= lossBurst {
		return -1
	}
	return int(b[len(lossTag)])
}

func handleLossProbe(c net.Conn, first []byte) bool {
	if lossIndex(first) < 0 {
		return false
	}
	if c.SetDeadline(time.Now().Add(lossTimeout)) != nil {
		return true
	}
	var buf [32]byte
	packet := first
	var seen uint32
	for i := 0; i < lossBurst; i++ {
		if i > 0 {
			n, err := c.Read(buf[:])
			if err != nil {
				break
			}
			packet = buf[:n]
		}
		idx := lossIndex(packet)
		if idx < 0 {
			break
		}
		if seen&(1<<idx) != 0 {
			continue
		}
		seen |= 1 << idx
		if _, err := c.Write(packet); err != nil {
			break
		}
	}
	return true
}

type lossWindow struct {
	lost     uint32
	count    int
	lastEcho time.Time
}

// 未曾回过探测包的旧节点和探测能力已过期的节点不计为 100% 丢包。
func (w *lossWindow) recordLoss(now time.Time, replies uint32) {
	const mask = (1 << lossBurst) - 1
	replies &= mask
	if w.lastEcho.IsZero() || now.Sub(w.lastEcho) > measurementTTL {
		*w = lossWindow{}
		if replies == 0 {
			return
		}
	}
	if replies != 0 {
		w.lastEcho = now
	}
	w.lost = ((w.lost << lossBurst) | (mask ^ replies)) & ((1 << checkWindow) - 1)
	w.count = min(w.count+lossBurst, checkWindow)
}

func (w *lossWindow) lossStats(now time.Time) (float64, int) {
	if w.count == 0 || now.Sub(w.lastEcho) > measurementTTL {
		return 0, 0
	}
	return math.Round(10000*float64(bits.OnesCount32(w.lost))/float64(w.count)) / 100, w.count
}

func measureLoss(c net.Conn, s *routeState, deadline time.Time) {
	now := time.Now()
	// 握手耗尽时间预算时跳过，避免产生仅由本机截止时间导致的丢包。
	if deadline.Sub(now) < lossTimeout || c.SetDeadline(now.Add(lossTimeout)) != nil {
		return
	}
	for i := 0; i < lossBurst; i++ {
		packet := append([]byte(lossTag), byte(i))
		if n, err := c.Write(packet); err != nil || n != len(packet) {
			return
		}
	}
	var replies uint32
	var buf [32]byte
	for i := 0; i < lossBurst; i++ {
		n, err := c.Read(buf[:])
		if err != nil {
			// 旧端主动关闭或明确拒绝，缺乏回测能力。收到部分有效回复仍可计算。
			var timeout net.Error
			if replies == 0 && !errors.Is(err, context.DeadlineExceeded) && !(errors.As(err, &timeout) && timeout.Timeout()) {
				return
			}
			break
		}
		idx := lossIndex(buf[:n])
		if idx < 0 {
			return
		}
		replies |= 1 << idx
	}
	healthMu.Lock()
	s.recordLoss(time.Now(), replies)
	healthMu.Unlock()
}
