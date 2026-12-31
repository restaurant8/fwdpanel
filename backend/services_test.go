package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
)

func serviceFixture(t *testing.T, now int64) (*User, *nodeConn, serviceReport) {
	t.Helper()
	u := sampleDB(t)
	u.Admin = true
	if err := db.Model(u).Update("admin", true).Error; err != nil {
		t.Fatal(err)
	}
	n := Node{ID: 1, GroupID: 1, UID: "private-identity", Name: "local", LastSeen: time.Unix(now, 0), Version: nodeVersion}
	if err := db.Create(&n).Error; err != nil {
		t.Fatal(err)
	}
	nc := &nodeConn{nodeID: 1, groupID: 1}
	r := serviceReport{Boot: randHex(16), Generation: 2, RestartEnabled: true}
	nc.service.observe(r, now)
	hubMu.Lock()
	old := hub
	hub = map[uint]*nodeConn{1: nc}
	hubMu.Unlock()
	t.Cleanup(func() { hubMu.Lock(); hub = old; hubMu.Unlock() })
	return u, nc, r
}

func TestServicePolicyAndVisibility(t *testing.T) {
	now := time.Now().Unix()
	u, _, r := serviceFixture(t, now)
	p := defaultServicePolicy(Node{ID: 1, GroupID: 1})
	p.Enabled, p.AutoRestart = true, true
	body, _ := json.Marshal(p)
	put := func(raw string, code int) {
		t.Helper()
		w := request(t, u, handleServicePolicy, "PUT", raw)
		if w.Code != code {
			t.Fatal(raw, w.Code, w.Body.String())
		}
	}
	u.Admin = false
	put(string(body), 403)
	if request(t, u, handleServices, "GET", "").Code != 403 || request(t, u, handleServiceAction, "POST", "{}").Code != 403 {
		t.Fatal("non-admin")
	}
	u.Admin = true
	for _, bad := range []string{"{}", "null", string(body) + "{}", strings.Replace(string(body), "60,", "9,", 1), strings.Replace(string(body), "true", "null", 1),
		strings.Replace(string(body), "true", "1", 1), strings.Replace(string(body), "{", "{\"raw\":1,", 1), strings.Repeat(" ", 4096) + string(body)} {
		put(bad, 400)
	}
	put(string(body), 200)
	put(string(body), 409)
	var job ServiceJob
	if err := db.First(&job).Error; err != nil || job.Operator != u.Username || job.Action != "policy" {
		t.Fatal(job, err)
	}
	list := func(want int) {
		t.Helper()
		w := request(t, u, handleServices, "GET", "")
		var response struct {
			Nodes []serviceNode
			Jobs  []ServiceJob
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || len(response.Jobs) != want || len(response.Nodes) != want {
			t.Fatal(w.Code, w.Body.String())
		}
		if want > 0 && (!response.Nodes[0].CanRestart || response.Nodes[0].Policy.Revision != 1) {
			t.Fatal(response.Nodes)
		}
		if strings.Contains(w.Body.String(), "private-identity") || strings.Contains(w.Body.String(), job.Request) {
			t.Fatal("private data in response")
		}
	}
	list(1)
	cmd, _ := json.Marshal(serviceCommand{Boot: r.Boot, Action: "refresh"})
	for _, bad := range []string{"{}", strings.Replace(string(cmd), "refresh", "command", 1), strings.Replace(string(cmd), "false", "true", 1), strings.Replace(string(cmd), "false", "null", 1), strings.Replace(string(cmd), "{", "{\"arg\":1,", 1)} {
		if out := request(t, u, handleServiceAction, "POST", bad); out.Code != 400 {
			t.Fatal(out.Code, bad)
		}
	}
	if err := db.Model(&DeviceGroup{}).Where("id=1").Update("hide_in_status", 2).Error; err != nil {
		t.Fatal(err)
	}
	list(0)
	put(string(body), 404)
	if request(t, u, handleServiceAction, "POST", string(cmd)).Code != 404 {
		t.Fatal("managed hidden node")
	}
}

func TestServiceProofAndTimeout(t *testing.T) {
	now := time.Now().Unix()
	u, nc, r := serviceFixture(t, now)
	exec := func(action, boot string) ServiceJob {
		t.Helper()
		d, msg, err := manualService(db, u, 1, serviceCommand{Action: action, Boot: boot}, now)
		if err != nil || msg != "" {
			t.Fatal(msg, err)
		}
		return d.job
	}
	check := func(j ServiceJob, want string) {
		t.Helper()
		var got ServiceJob
		if err := db.First(&got, j.ID).Error; err != nil || got.State != want {
			t.Fatal(got, err, want)
		}
	}
	send := func(c *nodeConn, m ctlMsg) {
		t.Helper()
		if err := receiveService(db, c, m, now); err != nil {
			t.Fatal(err)
		}
	}
	j := exec("refresh", r.Boot)
	a := ctlMsg{T: "service_ack", Boot: r.Boot, SID: j.Request, D: "refreshed", Service: &r}
	send(nc, a)
	check(j, "pending") // 没有完成新的拉取
	r.Generation++
	send(&nodeConn{nodeID: 2, groupID: 1}, a)
	send(&nodeConn{nodeID: 1, groupID: 2}, a)
	check(j, "pending")
	send(nc, a)
	check(j, "succeeded")
	restart := exec("restart", r.Boot)
	send(nc, ctlMsg{T: "service_ack", SID: restart.Request, Boot: r.Boot, D: "accepted"})
	check(restart, "accepted")
	r.Receipt = restart.Request
	send(&nodeConn{nodeID: 1, groupID: 1}, ctlMsg{T: "service", Service: &r})
	check(restart, "accepted") // 同进程重连
	before := r.Boot
	r.Boot = randHex(16)
	r.Generation = 0
	next := &nodeConn{nodeID: 1, groupID: 1}
	send(next, ctlMsg{T: "service", Service: &r})
	check(restart, "accepted")
	r.Generation = 1
	send(next, ctlMsg{T: "service", Service: &r})
	check(restart, "succeeded")
	send(nc, ctlMsg{T: "service_ack", SID: restart.Request, Boot: before, D: "failed"})
	check(restart, "succeeded")
	j = exec("refresh", before)
	if err := expireServiceJobs(db, j.Deadline); err != nil {
		t.Fatal(err)
	}
	a.Service = &serviceReport{Boot: before, Generation: j.Generation + 1}
	a.SID = j.Request
	send(nc, a)
	check(j, "timeout")
}

func TestServiceConcurrentReservations(t *testing.T) {
	now := time.Now().Unix()
	u, _, r := serviceFixture(t, now)
	var group sync.WaitGroup
	results := make(chan string, 16)
	for range cap(results) {
		group.Go(func() {
			_, problem, err := manualService(db, u, 1, serviceCommand{Action: "restart", Boot: r.Boot}, now)
			if err != nil {
				t.Error(err)
			}
			results <- problem
		})
	}
	group.Wait()
	close(results)
	var count int
	for outcome := range results {
		if outcome == "" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("%d reservations for one node", count)
	}
}

func TestServiceRecoveryGuards(t *testing.T) {
	const now int64 = 300000
	n := Node{ID: 1, GroupID: 1, LastSeen: time.Unix(now, 0)}
	p := defaultServicePolicy(n)
	p.Enabled, p.AutoRestart, p.HoldSec, p.VerifySec = true, true, 10, 5
	nc := &nodeConn{nodeID: 1, groupID: 1}
	o := serviceReport{Boot: randHex(16), Faults: 1, RestartEnabled: true, Generation: 1}
	var h serviceHistory
	step := func(at int64, want, next string) serviceNode {
		t.Helper()
		row := evaluateService(n, DeviceGroup{}, p, nc, h, at)
		if row.State != want || row.next != next {
			t.Fatalf("at %d got %s %s, want %s %s", at, row.State, row.next, want, next)
		}
		return row
	}
	nc.service.observe(o, now)
	step(now+10, "observing", "") // 相同上报不能推进观察
	nc.service.observe(o, now+10)
	row := step(now+10, "observing", "refresh")
	h.refresh = ServiceJob{ID: 1, State: "succeeded", Boot: o.Boot, Generation: o.Generation, Episode: row.episode, CreatedAt: now + 10, UpdatedAt: now + 10}
	o.Generation++
	nc.service.observe(o, now+11)
	step(now+15, "verifying", "")
	o.Active = 1
	nc.service.observe(o, now+15)
	step(now+15, "blocked", "")
	o.Active, o.RestartEnabled = 0, false
	nc.service.observe(o, now+15)
	step(now+15, "blocked", "")
	o.RestartEnabled = true
	nc.service.observe(o, now+15)
	step(now+15, "verifying", "restart")
	h.groupPending = true
	step(now+15, "busy", "")
	h.groupPending = false
	h.restarts = 2
	step(now+15, "limited", "")
	h.restarts = 0
	h.lastRestart = now + 15
	step(now+15, "cooldown", "")
	h.lastRestart = 0
	p.AutoRestart = false
	step(now+15, "cooldown", "")
	p.AutoRestart = true
	n.LastSeen = time.Unix(now+35, 0)
	step(now+35, "stale", "")
	nc.service.observe(o, now+35)
	step(now+35, "observing", "")
	nc.service.observe(o, now+45)
	step(now+45, "cooldown", "") // 断联前的复查失效
	o.Faults = 0
	nc.service.observe(o, now+45)
	step(now+45, "healthy", "")
	step(now+60, "offline", "")
}

func TestServiceCopyAndPrune(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "from.db"), filepath.Join(dir, "to.db")
	prev := db
	t.Cleanup(func() { db = prev })
	db = maintenanceDB(t, src)
	n := Node{ID: 7, GroupID: 1, UID: "managed"}
	if err := db.Create(&n).Error; err != nil {
		t.Fatal(err)
	}
	p := defaultServicePolicy(n)
	p.Enabled = true
	now := time.Now()
	if err := db.Transaction(func(tx *gorm.DB) error {
		_, err := saveServicePolicy(tx, n, p, "test", now.Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := cliCopyDatabase(src, dst); err != nil {
		t.Fatal(err)
	}
	clone := maintenanceDB(t, dst)
	var got ServicePolicy
	var job ServiceJob
	if err := clone.First(&got).Error; err != nil || !got.Enabled || got.NodeID != 7 || got.Revision != 1 {
		t.Fatal(got, err)
	}
	if err := clone.First(&job).Error; err != nil || job.Action != "policy" || job.NodeID != 7 {
		t.Fatal(job, err)
	}
	if err := clone.Delete(&n).Error; err != nil {
		t.Fatal(err)
	}
	if err := pruneServiceJobs(clone, now.AddDate(0, 0, 32)); err != nil {
		t.Fatal(err)
	}
	for _, model := range []any{&ServicePolicy{}, &ServiceJob{}} {
		var count int64
		if err := clone.Model(model).Count(&count).Error; err != nil || count != 0 {
			t.Fatal(count, err)
		}
	}
}

func TestServiceGroupRestartAndLastCheck(t *testing.T) {
	now := time.Now().Unix()
	_, a, first := serviceFixture(t, now)
	b := &nodeConn{nodeID: 2, groupID: 1}
	hubMu.Lock()
	hub[2] = b
	hubMu.Unlock()
	if err := db.Create(&Node{ID: 2, GroupID: 1, UID: "other", Name: "B", LastSeen: time.Unix(now, 0)}).Error; err != nil {
		t.Fatal(err)
	}
	reports := map[*nodeConn]serviceReport{a: first, b: {Boot: randHex(16), Generation: 1, RestartEnabled: true}}
	for c, r := range reports {
		n := Node{ID: c.nodeID, GroupID: c.groupID}
		policy := defaultServicePolicy(n)
		policy.Enabled, policy.AutoRestart, policy.HoldSec, policy.VerifySec = true, true, 10, 5
		if _, err := saveServicePolicy(db, n, policy, "test", now); err != nil {
			t.Fatal(err)
		}
		r.Faults = 1
		c.service.observe(r, now)
		c.service.observe(r, now+10)
		reports[c] = r
	}
	commands, err := planServices(db, now+10)
	if err != nil || len(commands) != 2 {
		t.Fatal(len(commands), err)
	}
	for _, d := range commands {
		r := reports[d.nc]
		r.Generation++
		if d.job.Action != "refresh" {
			t.Fatal(d.job)
		}
		if err := receiveService(db, d.nc, ctlMsg{T: "service_ack", D: "refreshed", Service: &r, Boot: r.Boot, SID: d.job.Request}, now+10); err != nil {
			t.Fatal(err)
		}
		d.nc.service.observe(r, now+15)
		reports[d.nc] = r
	}
	commands, err = planServices(db, now+15)
	if err != nil || len(commands) != 1 || commands[0].job.Action != "restart" || commands[0].job.Force {
		t.Fatal(commands, err)
	}
	d := commands[0]
	if again, err := planServices(db, now+15); err != nil || len(again) != 0 {
		t.Fatal("same group got another restart", again, err)
	}
	r := reports[d.nc]
	r.Faults = 0
	r.Generation++
	if err := receiveService(db, d.nc, ctlMsg{T: "service_ack", D: "recovered", Service: &r, Boot: r.Boot, SID: d.job.Request}, now+16); err != nil {
		t.Fatal(err)
	}
	var job ServiceJob
	if err := db.First(&job, d.job.ID).Error; err != nil || job.State != "succeeded" || !strings.Contains(job.Message, "未重启") {
		t.Fatal(job, err)
	}
	if again, err := planServices(db, now+16); err != nil || len(again) != 0 {
		t.Fatal("missing group restart gap", again, err)
	}
}
