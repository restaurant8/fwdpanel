package main

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"
)

func lightMaintenanceFixture(t *testing.T) {
	t.Helper()
	oldDB, mode := db, performance.light.Swap(true)
	rollouts, services := rolloutWake, serviceWake
	rolloutWake, serviceWake = make(maintenanceWake, 1), make(maintenanceWake, 1)
	t.Cleanup(func() {
		db, rolloutWake, serviceWake = oldDB, rollouts, services
		performance.light.Store(mode)
	})
}

func TestMaintenanceWakeAndFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lightMaintenanceFixture(t)
		start := time.Now()
		wakeMaintenance()
		wakeMaintenance()
		rolloutWake.wait(maintenanceIdleInterval)
		serviceWake.wait(maintenanceIdleInterval)
		if time.Since(start) != 0 {
			t.Fatal("lost wake before wait")
		}
		rolloutWake.wait(maintenanceIdleInterval)
		if elapsed := time.Since(start); elapsed != 30*time.Second {
			t.Fatal("expected one bounded fallback", elapsed)
		}
		go func() { time.Sleep(time.Second); serviceWake.signal() }()
		serviceWake.wait(maintenanceIdleInterval)
		if time.Since(start) != 31*time.Second {
			t.Fatal("wake during wait")
		}
	})
}

func TestMaintenanceServiceActivity(t *testing.T) {
	lightMaintenanceFixture(t)
	now := time.Now().Unix()
	u, nc, report := serviceFixture(t, now)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !servicesIdle(db) || servicesIdle(db.WithContext(ctx)) {
		t.Fatal("only confirmed inactivity permits waiting")
	}
	d, problem, err := manualService(db, u, 1, serviceCommand{Action: "restart", Boot: report.Boot}, now)
	if err != nil || problem != "" || len(serviceWake) != 1 || servicesIdle(db) {
		t.Fatal("pending", err, problem)
	}
	<-serviceWake
	ack := ctlMsg{T: "service_ack", D: "accepted", Boot: report.Boot, SID: d.job.Request}
	if err := receiveService(db, nc, ack, now+1); err != nil || servicesIdle(db) {
		t.Fatal("accepted", err)
	}
	if _, err := planServices(db, d.job.Deadline); err != nil || !servicesIdle(db) {
		t.Fatal("timeout", err)
	}
	policy := defaultServicePolicy(Node{ID: 1, GroupID: 1})
	policy.Enabled = true
	body, _ := json.Marshal(policy)
	if w := request(t, u, handleServicePolicy, "PUT", string(body)); w.Code != 200 || len(serviceWake) != 1 || servicesIdle(db) {
		t.Fatal("enabled policy", w.Code)
	}
	<-serviceWake
	if w := request(t, u, handleServicePolicy, "PUT", string(body)); w.Code != 409 || len(serviceWake) != 0 {
		t.Fatal("conflicting revision", w.Code)
	}
	for _, action := range []string{
		`{"enabled":false,"targets":[{"node_id":1,"revision":1}]}`,
		`{"enabled":true,"targets":[{"node_id":1,"revision":2}]}`,
	} {
		if w := request(t, u, handleBatchHealing, "PUT", action); w.Code != 200 || len(serviceWake) != 1 {
			t.Fatal("batch policy", w.Code)
		}
		<-serviceWake
	}
}

func TestMaintenanceRolloutAndReceipt(t *testing.T) {
	lightMaintenanceFixture(t)
	now := time.Now().Unix()
	u, nc, report := serviceFixture(t, now)
	req := rolloutRequest{Action: "refresh", BatchSize: 1, WaitSec: 10, VerifySec: 5, Targets: []rolloutTarget{{1, report.Boot}}}
	p, err := createRollout(db, u, req, now)
	if err != nil || len(rolloutWake) != 1 {
		t.Fatal("create", err)
	}
	<-rolloutWake
	for _, action := range []string{"pause", "resume"} {
		if _, err := controlRollout(db, u, p.ID, action, now); err != nil || len(rolloutWake) != 1 {
			t.Fatal(action, err)
		}
		<-rolloutWake
	}
	p = rolloutStep(t, p.ID, now, 1)
	var job ServiceJob
	if err := db.First(&job, p.Items[0].JobID).Error; err != nil || len(serviceWake) != 1 || servicesIdle(db) {
		t.Fatal("rollout service reservation", err)
	}
	report.Generation++
	ack := ctlMsg{T: "service_ack", D: "refreshed", SID: job.Request, Boot: report.Boot, Service: &report}
	if err := receiveService(db, nc, ack, now+1); err != nil || !servicesIdle(db) || rolloutStep(t, p.ID, now+1, 0).State != "succeeded" {
		t.Fatal("rollout receipt", err)
	}
}
