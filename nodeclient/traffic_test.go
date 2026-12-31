package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"
	"testing"
)

// 测试中临时隔离其他转发用例留下的流量。
func takeTraffic() map[uint]int64 {
	trafficMu.Lock()
	defer trafficMu.Unlock()
	t := traffic
	traffic = map[uint]int64{}
	return t
}

func restoreTraffic(t map[uint]int64) {
	trafficMu.Lock()
	defer trafficMu.Unlock()
	for k, v := range t {
		traffic[k] += v
	}
}

func TestTrafficRetryFreezesBatch(t *testing.T) {
	trafficMu.Lock()
	oldTraffic, oldBatch, oldSeq, oldID := traffic, inflightTraffic, trafficSeq, trafficID
	traffic, inflightTraffic, trafficSeq, trafficID = map[uint]int64{}, nil, 0, ""
	trafficMu.Unlock()
	defer func() {
		trafficMu.Lock()
		traffic, inflightTraffic, trafficSeq, trafficID = oldTraffic, oldBatch, oldSeq, oldID
		trafficMu.Unlock()
	}()
	boot := strings.Repeat("a", 32)
	report := func() syncReq {
		req := syncReq{}
		attachTraffic(&req, boot)
		return req
	}
	if raw, err := json.Marshal(report()); err != nil || bytes.Contains(raw, []byte("traffic_id")) {
		t.Fatal("empty reports must not create receipts", err)
	}
	addTraffic(1, 120)
	first := report()
	if first.TrafficID != boot+"0000000000000001" || !hasUnreportedTraffic() {
		t.Fatal("unacknowledged batch must block restart and rollout")
	}
	// 首次响应丢失，转发仍在继续。切换后的重试不得混入新流量。
	addTraffic(1, 50)
	addTraffic(2, 60)
	retry := report()
	if retry.TrafficID != first.TrafficID || !maps.Equal(retry.Traffic, map[uint]int64{1: 120}) {
		t.Fatal("retry changed bytes or ID")
	}
	ackTraffic(retry.TrafficID)
	second := report()
	if second.TrafficID != boot+"0000000000000002" || !maps.Equal(second.Traffic, map[uint]int64{1: 50, 2: 60}) {
		t.Fatal("new deltas missing after retry")
	}
	ackTraffic(first.TrafficID)
	if report().TrafficID != second.TrafficID {
		t.Fatal("stale ack incorrectly discarded new deltas")
	}
	ackTraffic(second.TrafficID)
	if last := report(); last.TrafficID != "" || len(last.Traffic) != 0 || hasUnreportedTraffic() {
		t.Fatal("acknowledged batch resent")
	}
}
