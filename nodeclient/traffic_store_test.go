package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrafficStoreIdentityAndRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node_id")
	old := takeTraffic()
	batch, id, seq := inflightTraffic, trafficID, trafficSeq
	inflightTraffic, trafficID, trafficSeq = nil, "", 0
	defer func() { takeTraffic(); restoreTraffic(old); inflightTraffic, trafficID, trafficSeq = batch, id, seq }()
	s := newTrafficStore(path, "fixture", "local")
	var req syncReq
	addTraffic(1, 99)
	attachTraffic(&req, strings.Repeat("a", 32))
	addTraffic(2, 21)
	if err := s.checkpoint(&req); err != nil {
		t.Fatal(err)
	}
	ackTraffic(req.TrafficID)
	s.ack(req.TrafficID)
	takeTraffic()
	if newTrafficStore(path, "other", "local").restore() == nil || newTrafficStore(path, "fixture", "other").restore() == nil {
		t.Fatal("wrong identity accepted")
	}
	if err := s.restore(); err != nil {
		t.Fatal(err)
	}
	var retry syncReq
	attachTraffic(&retry, strings.Repeat("b", 32))
	if retry.TrafficID != req.TrafficID || !maps.Equal(retry.Traffic, req.Traffic) {
		t.Fatal("restored batch changed")
	}
	ackTraffic(retry.TrafficID)
	attachTraffic(&retry, strings.Repeat("b", 32))
	if retry.TrafficID == req.TrafficID || retry.Traffic[2] != 21 {
		t.Fatal("pending bytes lost")
	}
	if err := s.checkpoint(&retry); err != nil {
		t.Fatal(err)
	}
	ackTraffic(retry.TrafficID)
	s.ack(retry.TrafficID)
	if _, e := os.Stat(s.path); !os.IsNotExist(e) {
		t.Fatal("receipt not retired")
	}
}

func TestGlobalIgnoresStaleHTTP(t *testing.T) {
	before := hintRevision()
	setGlobal(nil, 0)
	setGlobalIfCurrent([]globalHint{{GroupID: 1, Sources: 1}}, 10, &before)
	healthMu.Lock()
	defer healthMu.Unlock()
	if panelHints.byTarget != nil {
		t.Error("stale HTTP restored a withdrawn hint")
	}
}
