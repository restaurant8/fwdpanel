package main

import "time"

func (in *ingress) failureCount() int {
	in.mu.Lock()
	defer in.mu.Unlock()
	faults := 0
	if in.revPort > 0 && in.rev == nil {
		faults++
	}
	for _, l := range in.ls {
		if l.err != "" {
			faults++
		}
	}
	return faults
}

func (e *egress) failureCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.faults
}

// 在最近一次生效的配置上重试，不需要面板在线。配置更新与重试使用相同的锁，
// 旧监听退出时不能复活已删除的规则。仅对故障项补绑，不重建正常转发。
func (in *ingress) repairBindings() {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.listenReverse()
	for _, l := range in.ls {
		if l.err != "" {
			l.listen()
		}
	}
}

func (e *egress) repairBindings() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.faults > 0 && e.wanted != nil {
		e.listen(e.wanted)
	}
}

func (c *control) repairListeners() {
	for range c.service.repairs {
		var delay retryBackoff
		for c.in.failureCount()+c.service.out.failureCount() > 0 {
			time.Sleep(delay.next())
			c.repairOnce()
		}
	}
}

func (c *control) repairOnce() {
	c.service.repairMu.Lock()
	defer c.service.repairMu.Unlock()
	before := c.in.failureCount() + c.service.out.failureCount()
	c.in.repairBindings()
	c.service.out.repairBindings()
	if c.in.failureCount()+c.service.out.failureCount() < before {
		notifyService(c.service.updates)
		notifyService(c.nudge)
	}
}
