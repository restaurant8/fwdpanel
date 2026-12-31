package main

import (
	"math/rand/v2"
	"time"
)

// 失败后的等待上限依次为 1、2、4、8、16 秒。
// 随机散开各节点的重连请求。正常连接恢复后由调用者重置计数。
type retryBackoff uint8

func (b *retryBackoff) next() time.Duration {
	ceiling := time.Second << min(*b, 4)
	if *b < 4 {
		(*b)++
	}
	return ceiling*3/4 + rand.N(ceiling/4)
}

func reportRoutes() (rows []routeMetric, truncated bool) {
	rows = routeSnapshot()
	if len(rows) > 128 {
		return rows[:128], true
	}
	return rows, false
}
