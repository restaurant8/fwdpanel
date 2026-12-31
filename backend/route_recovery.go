package main

import (
	"sync/atomic"
	"time"
)

const routeRecoveryGrace = 45 * time.Second

type routeRecoveryWindow struct {
	outageStart, activatedAt time.Time
}

var routeRecovery atomic.Pointer[routeRecoveryWindow]

// 主备接管时，入口和出口的重连顺序不确定。短暂保留故障前还在负载中的地址，
// 避免先重连的节点清空另一侧地址。在线状态、权限、流量、TLS 指纹仍按实际数据判断。
func beginRouteRecovery(outageStart, activatedAt time.Time) {
	if outageStart.IsZero() || outageStart.After(activatedAt) {
		outageStart = activatedAt
	}
	routeRecovery.Store(&routeRecoveryWindow{outageStart: outageStart, activatedAt: activatedAt})
}

func routeAvailable(lastSeen time.Time, window time.Duration, now time.Time) bool {
	if now.Sub(lastSeen) < window {
		return true
	}
	r := routeRecovery.Load()
	return r != nil && now.Before(r.activatedAt.Add(routeRecoveryGrace)) &&
		lastSeen.Before(r.activatedAt) && r.outageStart.Sub(lastSeen) < window
}
