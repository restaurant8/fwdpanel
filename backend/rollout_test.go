package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"gorm.io/gorm"
)

func TestRolloutVersionsAndBatches(t *testing.T) {
	for _, pair := range [][2]string{{"v1.0.0", "1.0.0-dev"}, {"1.0.0-dev.10", "1.0.0-dev.9"}, {"1.0.0-rc", "1.0.0-12"}, {"1.10.0", "1.9.9"}, {"1.0.0-rc.1", "1.0.0-rc"}} {
		if !newerNodeVersion(pair[0], pair[1]) || newerNodeVersion(pair[1], pair[0]) {
			t.Fatal(pair)
		}
	}
	for _, bad := range []string{"", "1.01.0", "2.0.0-rc.01", "1.0.0+build", "1.0.0", "1.0.0-beta", "2.0.0/"} {
		if newerNodeVersion(bad, "1.0.0") {
			t.Fatal(bad)
		}
	}
	p := RolloutPlan{BatchSize: 2}
	for _, group := range []uint{1, 1, 1, 2, 3, 2} {
		p.Items = append(p.Items, RolloutItem{GroupID: group})
	}
	for action, want := range map[string][]int{"refresh": {1, 1, 2, 2, 3, 3}, "restart": {1, 2, 3, 1, 2, 3}, "upgrade": {1, 2, 3, 2, 3, 4}} {
		p.Action = action
		assignRolloutBatches(&p)
		var batches []int
		for _, item := range p.Items {
			batches = append(batches, item.Batch)
		}
		if !slices.Equal(batches, want) {
			t.Fatal(action, batches)
		}
	}
}

func rolloutFixture(t *testing.T, now int64) (*User, *nodeConn, serviceReport, rolloutRequest) {
	t.Helper()
	u, nc, r := serviceFixture(t, now)
	old := distFS
	distFS = fstest.MapFS{"nodeclient_linux_arm64": &fstest.MapFile{Data: make([]byte, 1<<20)}}
	t.Cleanup(func() { distFS = old })
	if err := db.Model(&Node{}).Where("id = 1").Update("version", "0.15.9-dev").Error; err != nil {
		t.Fatal(err)
	}
	r.Arch, r.UpgradeEnabled = "linux_arm64", true
	nc.service.observe(r, now)
	req := rolloutRequest{Action: "upgrade", BatchSize: 2, IntervalSec: 2, VerifySec: 5, WaitSec: 10, TargetVersion: nodeVersion, Targets: []rolloutTarget{{1, r.Boot}}}
	return u, nc, r, req
}

func addRolloutNode(t *testing.T, id uint, r serviceReport, now int64) *nodeConn {
	t.Helper()
	n := Node{ID: id, GroupID: 1, Name: "second", UID: randHex(16), Version: "0.15.9-dev", LastSeen: time.Unix(now, 0)}
	if err := db.Create(&n).Error; err != nil {
		t.Fatal(err)
	}
	return connectRolloutNode(id, r, now)
}

func connectRolloutNode(id uint, r serviceReport, now int64) *nodeConn {
	nc := &nodeConn{nodeID: id, groupID: 1}
	nc.service.observe(r, now)
	hubMu.Lock()
	hub[id] = nc
	hubMu.Unlock()
	return nc
}

func rolloutStep(t *testing.T, id uint64, now int64, want int) RolloutPlan {
	t.Helper()
	jobs, err := stepRollout(db, id, now)
	if err != nil || len(jobs) != want {
		t.Fatalf("jobs=%d want %d err=%v", len(jobs), want, err)
	}
	var p RolloutPlan
	if err := db.First(&p, id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("plan_id=?", id).Order("id").Find(&p.Items).Error; err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRolloutAPIAndReservation(t *testing.T) {
	now := time.Now().Unix()
	u, _, r, req := rolloutFixture(t, now)
	body, _ := json.Marshal(req)
	u.Admin = false
	if request(t, u, handleRollouts, "GET", "").Code != 403 || request(t, u, handleCreateRollout, "POST", string(body)).Code != 403 || request(t, u, handleRolloutControl, "POST", `{"action":"pause"}`).Code != 403 || request(t, u, handleBatchHealing, "PUT", "{}").Code != 403 {
		t.Fatal("non-admin access")
	}
	u.Admin = true
	for _, bad := range []string{string(body) + " {}", strings.Replace(string(body), "{", `{"force":true,`, 1), strings.Replace(string(body), `"interval_sec":2`, `"interval_sec":null`, 1)} {
		if request(t, u, handleCreateRollout, "POST", bad).Code != 400 {
			t.Fatal(bad)
		}
	}
	if request(t, u, handleCreateRollout, "POST", strings.Replace(string(body), r.Boot, randHex(16), 1)).Code != 409 {
		t.Fatal("stale boot")
	}
	if request(t, u, handleCreateRollout, "POST", strings.Replace(string(body), nodeVersion, nodeVersion+"-other", 1)).Code != 409 {
		t.Fatal("target")
	}
	dup := req
	dup.Targets = append(dup.Targets, dup.Targets[0])
	if dup.valid() {
		t.Fatal("duplicate targets")
	}
	missing := req
	missing.Targets = append(missing.Targets, rolloutTarget{2, randHex(16)})
	if _, err := createRollout(db, u, missing, now); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 4)
	for range 4 {
		wg.Go(func() { _, err := createRollout(db, u, req, now); results <- err })
	}
	wg.Wait()
	close(results)
	accepted := 0
	for err := range results {
		if err == nil {
			accepted++
		} else if !errors.Is(err, errRolloutUnavailable) {
			t.Fatal(err)
		}
	}
	if accepted != 1 {
		t.Fatal(accepted)
	}
	if request(t, u, handleAdminUpgradeNode, "POST", "").Code != 409 || request(t, u, handleAdminUpgradeAllNodes, "POST", "").Code != 409 {
		t.Fatal("legacy overlap")
	}
	plan := rolloutStep(t, 1, now, 1)
	item := plan.Items[0]
	if len(item.Digest) != 64 || len(item.Request) != 32 || item.Size != 1<<20 {
		t.Fatal(item)
	}
	w := request(t, u, handleRollouts, "GET", "")
	var page struct {
		Plans []RolloutPlan
		Nodes []rolloutNode
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Plans) != 1 || len(page.Plans[0].Items) != 1 || len(page.Nodes) != 1 || page.Nodes[0].PlanID != 1 || page.Nodes[0].CanRefresh || page.Nodes[0].CanUpgrade {
		t.Fatal(w.Body.String())
	}
	for _, secret := range []string{"private-identity", item.Request, item.Digest} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatal("sensitive metadata")
		}
	}
	if err := db.Model(&DeviceGroup{}).Where("id=1").Update("hide_in_status", 2).Error; err != nil {
		t.Fatal(err)
	}
	w = request(t, u, handleRollouts, "GET", "")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Plans) != 0 || len(page.Nodes) != 0 {
		t.Fatal(w.Body.String())
	}
	if request(t, u, handleRolloutControl, "POST", `{"action":"cancel"}`).Code != 404 {
		t.Fatal("hidden plan")
	}
}

func TestRolloutCanaryEvidenceAndTimeout(t *testing.T) {
	now := time.Now().Unix()
	u, nc, r, req := rolloutFixture(t, now)
	second := r
	second.Boot = randHex(16)
	addRolloutNode(t, 2, second, now)
	req.Targets = append(req.Targets, rolloutTarget{2, second.Boot})
	p, err := createRollout(db, u, req, now)
	if err != nil {
		t.Fatal(err)
	}
	first := rolloutStep(t, p.ID, now, 1).Items[0]
	// 原进程的回执不能把任务直接置为成功，其他请求、其他节点也不能终止首台。
	for _, m := range []ctlMsg{{T: "rollout_ack", SID: randHex(16), Boot: r.Boot, D: "failed"}, {T: "rollout_ack", SID: first.Request, Boot: second.Boot, D: "failed"}, {T: "rollout_ack", SID: first.Request, Boot: r.Boot, D: "succeeded"}} {
		if err := receiveRolloutAck(db, nc, m, now); err != nil {
			t.Fatal(err)
		}
	}
	if got := rolloutStep(t, p.ID, now, 0); got.Items[0].State != "sent" {
		t.Fatal(got)
	}
	if err := receiveRolloutAck(db, nc, ctlMsg{T: "rollout_ack", SID: first.Request, Boot: r.Boot, D: "accepted"}, now); err != nil {
		t.Fatal(err)
	}
	r.UpgradeID, r.UpgradeState = first.Request, "succeeded"
	nc.service.observe(r, now+1)
	if got := rolloutStep(t, p.ID, now+1, 0); got.Items[0].State != "verifying" {
		t.Fatal(got)
	}
	r.Boot = randHex(16)
	connectRolloutNode(1, r, now+2)
	if got := rolloutStep(t, p.ID, now+6, 0); got.Items[0].State != "verifying" {
		t.Fatal("version mismatch", got)
	}
	if err := db.Model(&Node{}).Where("id=1").Update("version", nodeVersion).Error; err != nil {
		t.Fatal(err)
	}
	if got := rolloutStep(t, p.ID, now+6, 0); got.Items[0].State != "succeeded" || got.NextAt != now+8 {
		t.Fatal(got)
	}
	b := rolloutStep(t, p.ID, now+8, 1)
	if b.Items[1].State != "sent" {
		t.Fatal(b)
	}
	if got := rolloutStep(t, p.ID, b.Items[1].Deadline, 0); got.State != "failed" || got.Items[1].State != "timeout" || got.Items[0].State != "succeeded" {
		t.Fatal(got)
	}
}

func TestRolloutPauseDrainingAndIsolation(t *testing.T) {
	now := time.Now().Unix()
	u, nc, r, req := rolloutFixture(t, now)
	r.Active = 1
	nc.service.observe(r, now)
	other := r
	other.Active, other.Boot = 0, randHex(16)
	addRolloutNode(t, 2, other, now)
	p, err := createRollout(db, u, req, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := rolloutStep(t, p.ID, now, 0); got.Items[0].State != "waiting" {
		t.Fatal(got)
	}
	if _, err := controlRollout(db, u, p.ID, "pause", now+2); err != nil {
		t.Fatal(err)
	}
	if got := rolloutStep(t, p.ID, now+35, 0); got.State != "paused" {
		t.Fatal(got)
	}
	if _, err := controlRollout(db, u, p.ID, "resume", now+40); err != nil {
		t.Fatal(err)
	}
	nc.service.observe(r, now+40)
	if got := rolloutStep(t, p.ID, now+41, 0); got.State != "running" {
		t.Fatal(got)
	}
	r.Active = 0
	nc.service.observe(r, now+42)
	getNodeConnection(2).service.observe(other, now+42)
	if err := db.Model(&Node{}).Where("group_id=1").Update("last_seen", time.Unix(now+42, 0)).Error; err != nil {
		t.Fatal(err)
	}
	item := rolloutStep(t, p.ID, now+42, 1).Items[0]
	rows, err := serviceFleet(db, u, now+42, false)
	if err != nil || len(rows) != 2 || rows[1].CanRestart || !rows[1].CanRefresh || !rows[1].groupBusy {
		t.Fatal(err, rows)
	}
	if p, err := controlRollout(db, u, p.ID, "cancel", now+43); err != nil || p.State != "cancelling" {
		t.Fatal(p, err)
	}
	r.Boot, r.UpgradeID, r.UpgradeState, r.UpgradeReason = randHex(16), item.Request, "rolled_back", "listener"
	connectRolloutNode(1, r, now+44)
	if got := rolloutStep(t, p.ID, now+44, 0); got.State != "failed" || got.Items[0].State != "rolled_back" {
		t.Fatal(got)
	}
	if _, err := controlRollout(db, u, p.ID, "resume", now+45); !errors.Is(err, errRolloutUnavailable) {
		t.Fatal(err)
	}
	rows, err = serviceFleet(db, u, now+45, false)
	if err != nil || !rows[1].CanRestart || rows[0].PlanID != 0 {
		t.Fatal(err, rows)
	}
	if err := pruneRollouts(db, time.Unix(now, 0).AddDate(0, 0, 32)); err != nil {
		t.Fatal(err)
	}
	for _, model := range []any{&RolloutPlan{}, &RolloutItem{}} {
		var count int64
		if err := db.Model(model).Count(&count).Error; err != nil || count != 0 {
			t.Fatal(count, err)
		}
	}
}

func TestRolloutAtomicHealingAndLegacy(t *testing.T) {
	now := time.Now().Unix()
	u, _, r, _ := rolloutFixture(t, now)
	r.Boot = randHex(16)
	addRolloutNode(t, 2, r, now)
	p := defaultServicePolicy(Node{ID: 2, GroupID: 1})
	p.Revision, p.HoldSec, p.AutoRestart = 9, 83, true
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	body := `{"enabled":true,"targets":[{"node_id":1,"revision":0},{"node_id":2,"revision":8}]}`
	w := request(t, u, handleBatchHealing, "PUT", body)
	if w.Code != 409 {
		t.Fatal(w.Code, w.Body.String())
	}
	var count int64
	if err := db.Model(&ServiceJob{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("partial write", err, count)
	}
	w = request(t, u, handleBatchHealing, "PUT", strings.Replace(body, "8", "9", 1))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var current ServicePolicy
	if err := db.First(&current, 2).Error; err != nil || current.HoldSec != 83 || !current.Enabled || !current.AutoRestart || current.Revision != 10 {
		t.Fatal(current, err)
	}
	w = request(t, u, handleAdminUpgradeAllNodes, "POST", "")
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	got := rolloutStep(t, 1, now, 1)
	if len(got.Items) != 2 || got.Items[1].State != "queued" {
		t.Fatal(got)
	}
	if err := receiveRolloutAck(db, getNodeConnection(1), ctlMsg{T: "rollout_ack", SID: got.Items[0].Request, Boot: got.Items[0].Boot, D: "disabled"}, now+1); err != nil {
		t.Fatal(err)
	}
	if got := rolloutStep(t, 1, now+2, 0); got.State != "failed" || got.Items[1].State != "cancelled" {
		t.Fatal(got)
	}
	if w := request(t, u, handleAdminUpgradeNode, "POST", ""); w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestRolloutNoPartialDispatch(t *testing.T) {
	now := time.Now().Unix()
	u, _, r, req := rolloutFixture(t, now)
	r.Active, r.Boot = 1, randHex(16)
	addRolloutNode(t, 2, r, now)
	req.Targets = append(req.Targets, rolloutTarget{2, r.Boot})
	req.Action, req.TargetVersion = "restart", ""
	p, err := createRollout(db, u, req, now)
	if err != nil {
		t.Fatal(err)
	}
	s := rolloutStep(t, p.ID, now, 1)
	if err := db.Model(&ServiceJob{}).Where("id=?", s.Items[0].JobID).Updates(map[string]any{"state": "succeeded", "message": "ok"}).Error; err != nil {
		t.Fatal(err)
	}
	rolloutStep(t, p.ID, now+1, 0)
	if got := rolloutStep(t, p.ID, now+3, 0); got.Items[1].State != "waiting" {
		t.Fatal(got)
	}
	if got := rolloutStep(t, p.ID, now+13, 0); got.Items[1].State != "timeout" || got.State != "failed" {
		t.Fatal(got)
	}
}
func TestRolloutActiveHandoff(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hot      bool
		draining int64
		action   string
		jobs     int
	}{
		{"capable", true, 0, "upgrade", 1},
		{"legacy", false, 0, "upgrade", 0},
		{"draining", false, 1, "upgrade", 0},
		{"restart", true, 0, "restart", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Unix()
			u, nc, r, req := rolloutFixture(t, now)
			r.Active, r.HotUpgrade, r.Draining = 2, tc.hot, tc.draining
			r.RestartEnabled = true
			nc.service.observe(r, now)
			req.Action = tc.action
			if req.Action == "restart" {
				req.TargetVersion = ""
			}
			p, err := createRollout(db, u, req, now)
			if err != nil {
				t.Fatal(err)
			}
			item := rolloutStep(t, p.ID, now, tc.jobs).Items[0]
			want := "waiting"
			if tc.jobs > 0 {
				want = "sent"
			}
			if item.State != want {
				t.Fatal(item.State, item.Message)
			}
			r.Draining = 3
			if r.valid() {
				t.Fatal("old connections exceed total")
			}
		})
	}
	// Old strict decoders must never see the optional hot flag when waiting for idle.
	b, _ := json.Marshal(upgradeSpec{})
	if strings.Contains(string(b), "hot") {
		t.Fatal("unexpected hot field in a legacy job")
	}
}
