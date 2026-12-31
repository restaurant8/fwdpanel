package main

import (
	"errors"
	"sync/atomic"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type trafficJob struct {
	group   *DeviceGroup
	deltas  map[uint]int64
	receipt *TrafficReceipt
	done    chan error
}
type trafficQueue struct {
	jobs           chan trafficJob
	active, failed atomic.Int64
}

var trafficWriter *trafficQueue

func newTrafficQueue(capacity int) *trafficQueue {
	q := &trafficQueue{jobs: make(chan trafficJob, capacity)}
	go func() {
		for j := range q.jobs {
			q.active.Add(1)
			err := recordTraffic(j.group, j.deltas, j.receipt)
			if err != nil {
				q.failed.Add(1)
			}
			q.active.Add(-1)
			j.done <- err
		}
	}()
	return q
}
func queueStats() gin.H {
	if q := trafficWriter; q != nil {
		return gin.H{"enabled": true, "pending": len(q.jobs), "active": q.active.Load(), "failed": q.failed.Load()}
	}
	return gin.H{"enabled": false}
}

// 入库提交成功后才确认上报。写入失败或队列已满时由节点重试原批次。
func submitTraffic(g *DeviceGroup, deltas map[uint]int64, receipt *TrafficReceipt) error {
	if len(deltas) == 0 {
		return nil
	}
	if trafficWriter == nil {
		return recordTraffic(g, deltas, receipt)
	}
	j := trafficJob{g, deltas, receipt, make(chan error, 1)}
	select {
	case trafficWriter.jobs <- j:
		return <-j.done
	default:
		return errors.New("流量入库队列已满")
	}
}

func recordTraffic(g *DeviceGroup, deltas map[uint]int64, receipt *TrafficReceipt) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if receipt != nil {
			if claimed, err := receipt.claim(tx); err != nil || !claimed {
				return err
			}
		}
		return writeTraffic(tx, g, deltas)
	})
}
