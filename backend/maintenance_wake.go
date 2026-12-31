package main

import "time"

const maintenanceIdleInterval = 30 * time.Second

// 两个循环独立唤醒。事务提交后再通知，容量为 1 可合并突发事件，
// 也能保留查库与进入等待之间的通知。接管或重启后先查库再等待。
type maintenanceWake chan struct{}

var (
	rolloutWake = make(maintenanceWake, 1)
	serviceWake = make(maintenanceWake, 1)
)

func (w maintenanceWake) signal() {
	select {
	case w <- struct{}{}:
	default:
	}
}

func (w maintenanceWake) afterCommit(err error) {
	if err == nil && lightMode() {
		w.signal()
	}
}

func (w maintenanceWake) wait(interval time.Duration) {
	select {
	case <-w:
	case <-time.After(interval):
	}
}

func wakeMaintenance() {
	rolloutWake.signal()
	serviceWake.signal()
}
