package main

import (
	"context"
	"errors"
	"net"
	"time"
)

// 只对直连 TCP 主备做交错拨号。对端最多看见一条未写入数据的额外连接。
// 先发 Proxy Protocol 或 TLS 的连接以及隧道目标仍走原先的串行授权路径。
const standbyDelay = 250 * time.Millisecond

type directDial func(context.Context, string, string) (net.Conn, error)

type standbyResult struct {
	index int
	conn  net.Conn
	err   error
}

// 失败冷却中的目标沿用原有语义。近期连接缓慢的目标只后移，不禁止访问。
func standbyTargets(targets []string, now time.Time) []string {
	healthMu.Lock()
	defer healthMu.Unlock()
	var ordered []string
	slow := false
	for i, target := range targets {
		s := healthState[target]
		usable := s == nil || !now.Before(s.downUntil)
		delayed := usable && s != nil && now.Before(s.slowUntil)
		if delayed {
			slow = true
		}
		if !usable || delayed {
			if ordered == nil {
				ordered = make([]string, i, len(targets))
				copy(ordered, targets[:i])
			}
		} else if ordered != nil {
			ordered = append(ordered, target)
		}
	}
	if ordered == nil {
		return targets
	}
	if slow {
		for _, target := range targets {
			if s := healthState[target]; s != nil && !now.Before(s.downUntil) && now.Before(s.slowUntil) {
				ordered = append(ordered, target)
			}
		}
	}
	return ordered
}

func connectStandby(cfg *ruleCfg, dial directDial, grace time.Duration) (net.Conn, error) {
	started := time.Now()
	targets := standbyTargets(cfg.Targets, started)
	if len(targets) == 0 {
		return nil, errors.New("没有可用的目标")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// 无缓冲交接。选定赢家后其余拨号会感知取消，恰好连上的落选连接由拨号方关闭。
	done := make(chan standbyResult)
	active := [2]int{-1, -1}
	attempts := 0
	launch := func(slot int) {
		index := attempts
		addr := targets[index]
		attempts++
		active[slot] = index
		go func() {
			ac, stop := context.WithTimeout(ctx, dialTimeout)
			defer stop()
			c, err := dial(ac, "tcp", addr)
			select {
			case done <- standbyResult{index, c, err}:
			case <-ctx.Done():
				if c != nil {
					c.Close()
				}
			}
		}()
	}
	launch(0)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	var after <-chan time.Time
	if len(targets) > 1 {
		after = timer.C
	}
	for {
		select {
		case <-after:
			after = nil
			launch(1)
		case result := <-done:
			slot := 0
			if active[1] == result.index {
				slot = 1
			}
			active[slot] = -1
			targetResult(targets[result.index], result.err, cfg.MaxFail, cfg.FailTimeout)
			if result.err == nil {
				// 仅在备用实际接通后临时降低仍在拨号的原目标的优先级。取消不计入失败。
				if slot == 1 && active[0] >= 0 && targets[active[0]] != targets[result.index] {
					now := time.Now()
					healthMu.Lock()
					if s := healthState[targets[active[0]]]; s != nil && s.lastOK.Before(started) {
						s.slowUntil = now.Add(3 * time.Second)
						if now.Before(s.nextCheck) {
							s.nextCheck = now
						}
					}
					healthMu.Unlock()
				}
				return result.conn, nil
			}
			if result.conn != nil {
				result.conn.Close()
			}
			if attempts < len(targets) {
				if slot == 0 && active[1] >= 0 {
					active[0] = active[1]
					slot = 1
				}
				launch(slot)
				if slot == 0 && active[1] < 0 && after != nil {
					timer.Reset(grace)
				}
				if attempts == len(targets) {
					after = nil
				}
			} else if active[1-slot] < 0 {
				return nil, result.err
			}
		}
	}
}
