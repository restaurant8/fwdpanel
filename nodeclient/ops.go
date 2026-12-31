package main

import (
	"iter"
	"time"
)

type localRecovery struct {
	active        bool
	healthy       time.Duration // 仅累计连续成功观测之间的时间
	primaryCredit int           // 累计的新连接主组份额，单位为百分之一
}

func (h globalHint) opsPct(udp bool) int {
	if udp {
		return h.OpsUDPPct
	}
	return h.OpsTCPPct
}

// 停用或两边都恢复满权重时立即结束本次回切，不依赖下一次选路或上报。
// 这样即使紧接着出现拥塞，也不会被误当作断路恢复而跨组分流。
func (r *route) checkRecovery(now time.Time) {
	h := panelHints.byTarget.get(r.id)
	pct := h.opsPct(r.id.udp)
	if h.Sources == 0 || pct != 0 && (pct < 100 || r.state.recovery.healthy < time.Duration(h.OpsRampSec)*time.Second) {
		return
	}
	if hints, _ := hintsForGroup(r.out, r.out.addresses(r.id.udp), now); hints != nil {
		r.state.recovery = localRecovery{}
	}
}

// 在 healthMu 内使用已校验的本组提示。0 表示本次按原权重调度。
func (r *route) opsPercent(h globalHint) (pct int, ramping bool) {
	pct = h.opsPct(r.id.udp)
	s := r.state
	if pct == 0 {
		return 0, false
	}
	if !s.retryAt.IsZero() {
		return min(pct, h.OpsFloorPct), false
	}
	if !s.recovery.active {
		return pct, false
	}
	ramp := time.Duration(h.OpsRampSec) * time.Second
	elapsed := s.recovery.healthy
	if elapsed >= ramp {
		return pct, pct < 100
	}
	local := h.OpsFloorPct + int(elapsed*time.Duration(100-h.OpsFloorPct)/ramp)
	return min(pct, local), true
}

// 每个连接/会话只决定一次主备顺序。备用先行时如果隧道不可用，仍尝试
// 已恢复的主组。组内重试、复用拨号、UDP 竞速都不能重复消耗回切份额。
func dialGroups(first *outCfg, datagram bool) iter.Seq[*outCfg] {
	return func(yield func(*outCfg) bool) {
		requireTLS := first != nil && first.usesNodeTLS(datagram)
		for out := first; out != nil; {
			if requireTLS && !out.usesNodeTLS(datagram) {
				return
			}
			next := out.Fallback
			// 身份验证失败或主组断路时，不把要求双向 TLS 的流量切到未认证的协议。
			if next != nil && requireTLS && !next.usesNodeTLS(datagram) {
				next = nil
			}
			if next != nil && preferBackup(out, next, datagram) {
				if !yield(next) {
					return
				}
				next = next.Fallback
			}
			if !yield(out) {
				return
			}
			out = next
		}
	}
}

// 只有可选主线路全部处于断路回切期时才分流到健康备用组。
// 一般质量/拥塞降权只影响组内选路，关闭主动探测时的半开试探仍优先。
func preferBackup(main, backup *outCfg, datagram bool) bool {
	if main.Schedule != "global" || main.Key == "" || main.Reverse || backup.Key == "" || backup.Reverse {
		return false
	}
	healthMu.Lock()
	defer healthMu.Unlock()
	now := time.Now()
	udp := datagram && len(main.UDPAddrs) > 0
	addrs := main.addresses(udp)
	hints, _ := hintsForGroup(main, addrs, now)
	if hints == nil {
		return false
	}
	var leader *localRecovery
	share := 0
	for i, addr := range addrs {
		if addr == "" {
			continue
		}
		r := routes[endpointKey(main, addr, i, udp)]
		if r == nil {
			return false
		}
		if !r.state.available(now) {
			continue
		}
		pct, ramping := r.opsPercent(hints.get(r.id))
		if !ramping {
			return false
		}
		if pct > share {
			leader, share = &r.state.recovery, pct
		}
	}
	if leader == nil {
		return false
	}
	udp = datagram && len(backup.UDPAddrs) > 0
	for i, addr := range backup.addresses(udp) {
		r := routes[endpointKey(backup, addr, i, udp)]
		if r == nil {
			continue
		}
		if state, _ := r.state.health(now); state != "healthy" {
			continue
		}
		// 用进度最快的主线路确定全组份额，余数跨请求、规则同步保留。
		leader.primaryCredit += share
		if leader.primaryCredit >= 100 {
			leader.primaryCredit -= 100
			return false
		}
		return true
	}
	return false
}
