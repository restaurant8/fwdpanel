package main

import (
	"slices"
	"time"
)

type checkJob struct {
	due    time.Time
	r      *route
	target string
	direct *egressState
}

// 取到名额时再核对配置和冷却状态。旧队列不访问已删除的地址。
// 调度循环只保留一批待检查项目，不为等待名额的地址创建 goroutine。
func pendingChecks(now time.Time) []checkJob {
	healthMu.Lock()
	var jobs []checkJob
	for _, r := range orderedRoutes {
		s := r.state
		s.sampleRate(now)
		due := s.due()
		if !s.checking && !now.Before(due) {
			jobs = append(jobs, checkJob{due: due, r: r})
		}
	}
	if addrs := healthAddrs.Load(); addrs != nil {
		for _, addr := range *addrs {
			s := healthState[addr]
			if !s.checking && !now.Before(s.nextCheck) {
				jobs = append(jobs, checkJob{due: s.nextCheck, target: addr, direct: s})
			}
		}
	}
	healthMu.Unlock()
	slices.SortStableFunc(jobs, func(a, b checkJob) int { return a.due.Compare(b.due) })
	return jobs
}

func (s *routeState) due() time.Time {
	if !s.retryAt.IsZero() {
		return s.retryAt
	}
	return s.nextCheck
}

func (job checkJob) run() {
	start := time.Now()
	healthMu.Lock()
	if s := job.direct; s != nil {
		if healthState[job.target] != s || s.checking || start.Before(s.nextCheck) {
			healthMu.Unlock()
			return
		}
		s.checking = true
		healthMu.Unlock()
		c, err := dialOut("tcp", job.target, checkTimeout)
		if err == nil {
			c.Close()
		}
		healthMu.Lock()
		s.checking = false
		s.nextCheck = start.Add(10 * time.Second)
		if err == nil {
			s.success(time.Now())
		} else if !s.lastOK.After(start) {
			s.fails++
			s.downUntil = time.Now().Add(15 * time.Second)
		}
		healthMu.Unlock()
		return
	}
	r := routes[job.r.id]
	if r == nil || r.state != job.r.state {
		healthMu.Unlock()
		return
	}
	s := r.state
	if s.checking || start.Before(s.due()) {
		healthMu.Unlock()
		return
	}
	generation := s.generation
	s.checking = true
	healthMu.Unlock()

	elapsed, err := probeRoute(r, start, start.Add(checkTimeout))
	now := time.Now()
	healthMu.Lock()
	s.checking = false
	s.nextCheck = start.Add(checkPeriod)
	s.recordProbe(now, elapsed, err == nil)
	if generation == s.generation {
		r.result(now, err == nil)
	}
	healthMu.Unlock()
}

// 每次使用新连接，不复用可能仍存活的旧 MUX。握手和可选 DTLS
// 回包测量都不携带规则和目标，不会触发出口拨号、传输业务或计费。
func probeRoute(r *route, start, deadline time.Time) (time.Duration, error) {
	if r.id.udp {
		c, err := openDatagram(r.id.addr, r.out.Key, deadline)
		elapsed := time.Since(start)
		if err == nil {
			measureLoss(c, r.state, deadline)
			c.Close()
		}
		return elapsed, err
	}
	c, err := dialTransportBefore(r.out, r.id, deadline)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	err = sendMuxHandshake(c, r.out.Key, deadline, r.out.signPlaintext())
	return time.Since(start), err
}

func runHealthCheck() {
	if !env.healthCheck {
		return
	}
	slots := make(chan struct{}, checkConcurrency)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for range tick.C {
		dispatchChecks(slots)
	}
}

func dispatchChecks(slots chan struct{}) {
	for _, job := range pendingChecks(time.Now()) {
		slots <- struct{}{}
		go func() {
			defer func() { <-slots }()
			job.run()
		}()
	}
}
