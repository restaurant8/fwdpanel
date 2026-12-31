package main

import (
	"strings"
	"testing"
	"time"
)

// 任一目标从管理范围消失时，不仅要隐藏详情，还要真正阻断其余派发。
func TestRolloutRecheckWholeScope(t *testing.T) {
	for _, change := range []string{"hidden", "removed", "operator disabled", "demoted", "API key rotated", "local opt-out", "paused"} {
		t.Run(change, func(t *testing.T) {
			now := time.Now().Unix()
			u, _, r, req := rolloutFixture(t, now)
			r.Boot = randHex(16)
			next := addRolloutNode(t, 2, r, now)
			req.Targets = append(req.Targets, rolloutTarget{2, r.Boot})
			if change == "API key rotated" {
				req.probe = true
				u.APIKey = randHex(16)
				if err := db.Model(u).Update("api_key", u.APIKey).Error; err != nil {
					t.Fatal(err)
				}
			}
			p, err := createRollout(db, u, req, now)
			if err != nil {
				t.Fatal(err)
			}
			if change == "paused" {
				if _, err = controlRollout(db, u, p.ID, "pause", now); err != nil {
					t.Fatal(err)
				}
			}
			switch change {
			case "hidden", "paused":
				err = db.Model(&DeviceGroup{}).Where("id=?", 1).Update("hide_in_status", 2).Error
			case "removed":
				err = db.Delete(&Node{}, 2).Error
			case "operator disabled":
				err = db.Model(u).Update("enabled", false).Error
			case "demoted":
				err = db.Model(u).Update("admin", false).Error
			case "API key rotated":
				err = db.Model(u).Update("api_key", randHex(16)).Error
			case "local opt-out":
				r.UpgradeEnabled = false
				next.service.observe(r, now)
			}
			if err != nil {
				t.Fatal(err)
			}
			got := rolloutStep(t, p.ID, now, 0)
			if got.State != "cancelled" || got.Items[0].State != "cancelled" || got.Items[1].State != "cancelled" || !strings.Contains(got.Message, "停止派发") {
				t.Fatal(got.State, got.Message)
			}
		})
	}
}

func TestRolloutStopsAfterCanaryRemoved(t *testing.T) {
	now := time.Now().Unix()
	u, _, r, req := rolloutFixture(t, now)
	r.Boot = randHex(16)
	addRolloutNode(t, 2, r, now)
	req.Targets = append(req.Targets, rolloutTarget{2, r.Boot})
	p, err := createRollout(db, u, req, now)
	if err != nil {
		t.Fatal(err)
	}
	first := rolloutStep(t, p.ID, now, 1).Items[0]
	if err = db.Model(&first).Updates(map[string]any{"state": "succeeded", "finished_at": now}).Error; err != nil {
		t.Fatal(err)
	}
	if err = db.Delete(&Node{}, first.NodeID).Error; err != nil {
		t.Fatal(err)
	}
	got := rolloutStep(t, p.ID, now+3, 0)
	if got.Items[0].State != "succeeded" || got.Items[1].State != "cancelled" {
		t.Fatal(got.Items)
	}
}

func TestRevokedWhileDispatchQueued(t *testing.T) {
	for _, action := range []string{"upgrade", "restart", "refresh"} {
		t.Run(action, func(t *testing.T) {
			now := time.Now().Unix()
			u, _, r, req := rolloutFixture(t, now)
			r.Boot = randHex(16)
			addRolloutNode(t, 2, r, now)
			req.Targets = append(req.Targets, rolloutTarget{2, r.Boot})
			req.Action = action
			req.BatchSize = 1
			if action != "upgrade" {
				req.TargetVersion = ""
			}
			p, err := createRollout(db, u, req, now)
			if err != nil {
				t.Fatal(err)
			}
			queued, err := stepRollout(db, p.ID, now)
			if err != nil || len(queued) != 1 {
				t.Fatal(err, len(queued))
			}
			var item RolloutItem
			if err = db.Where("plan_id=? AND node_id=?", p.ID, 1).First(&item).Error; err != nil {
				t.Fatal(err)
			}
			if !rolloutCanSend(db, p.ID, 1, item.Request, item.JobID) {
				t.Fatal("valid send blocked")
			}
			if err = db.Delete(&Node{}, 2).Error; err != nil {
				t.Fatal(err)
			}
			// 虚构连接无网络套接字，派发必须在尝试写入之前停止。
			queued[0]()
			got := rolloutStep(t, p.ID, now+1, 0)
			if got.Items[0].State != "failed" || got.Items[1].State != "cancelled" {
				t.Fatal(got.Items)
			}
		})
	}
}
