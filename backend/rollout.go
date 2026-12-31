package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strings"

	"gorm.io/gorm"
)

// 面板只记已确认的目标、版本和包摘要。下载地址由节点自行按面板和本机架构构造。
type upgradeSpec struct {
	Hot       bool   `json:"hot,omitempty"`
	Version   string `json:"version"`
	Arch      string `json:"arch"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	VerifySec int    `json:"verify_sec"`
}

type RolloutPlan struct {
	OperatorID      uint          `json:"-"`
	OperatorKeyHash string        `gorm:"size:64" json:"-"`
	ID              uint64        `gorm:"primaryKey" json:"id"`
	Action          string        `gorm:"size:16" json:"action"`
	State           string        `gorm:"index;size:16" json:"state"`
	Operator        string        `gorm:"size:64" json:"operator"`
	TargetVersion   string        `gorm:"size:64" json:"target_version"`
	BatchSize       int           `json:"batch_size"`
	IntervalSec     int           `json:"interval_sec"`
	VerifySec       int           `json:"verify_sec"`
	WaitSec         int           `json:"wait_sec"`
	CreatedAt       int64         `gorm:"autoCreateTime:false" json:"created_at"`
	UpdatedAt       int64         `gorm:"autoUpdateTime:false;index" json:"updated_at"`
	NextAt          int64         `json:"next_at"`
	PausedAt        int64         `json:"-"`
	Message         string        `json:"message"`
	Items           []RolloutItem `gorm:"-" json:"items"`
}

type RolloutItem struct {
	ID          uint64 `gorm:"primaryKey" json:"-"`
	PlanID      uint64 `gorm:"uniqueIndex:idx_rollout_node" json:"-"`
	NodeID      uint   `gorm:"uniqueIndex:idx_rollout_node;index:idx_rollout_state" json:"node_id"`
	NodeName    string `json:"node_name"`
	GroupID     uint   `json:"group_id"`
	GroupName   string `json:"group_name"`
	Batch       int    `json:"batch"`
	FromVersion string `gorm:"size:128" json:"from_version"`
	Arch        string `gorm:"size:32" json:"arch"`
	State       string `gorm:"size:16;index:idx_rollout_state,priority:1" json:"state"`
	Message     string `json:"message"`
	StartedAt   int64  `json:"started_at"`
	FinishedAt  int64  `json:"finished_at"`
	WaitSince   int64  `json:"-"`
	Deadline    int64  `json:"-"`
	JobID       uint64 `json:"-"`
	Boot        string `gorm:"size:32" json:"-"`
	Request     string `gorm:"size:32;index" json:"-"`
	Digest      string `gorm:"size:64" json:"-"`
	Size        int64  `json:"-"`
}

var (
	openPlans             = []string{"running", "paused", "cancelling"}
	openSteps             = []string{"queued", "waiting", "sent", "verifying"}
	errRolloutUnavailable = errors.New("节点不可用")
)

func (i RolloutItem) pending() bool   { return i.State == "queued" || i.State == "waiting" }
func (i RolloutItem) executing() bool { return i.State == "sent" || i.State == "verifying" }
func (i RolloutItem) bad() bool {
	return i.State == "failed" || i.State == "rolled_back" || i.State == "timeout"
}
func (i *RolloutItem) finish(state, msg string, now int64) {
	i.State, i.Message, i.FinishedAt = state, msg, now
}

// 计划内的节点互斥。同一组已有重启或升级在执行时，单机管理和自动自愈也遵守限制。
func rolloutReservations(tx *gorm.DB, own uint64, groups map[uint]bool) (map[uint]uint64, error) {
	type reservation struct {
		PlanID          uint64
		NodeID, GroupID uint
		State, Action   string
	}
	var rows []reservation
	err := tx.Table("rollout_items AS ri").Select("ri.plan_id,ri.node_id,ri.group_id,ri.state,rp.action").
		Joins("JOIN rollout_plans AS rp ON rp.id = ri.plan_id").
		Where("ri.state IN ? AND ri.plan_id <> ? AND rp.state IN ?", openSteps, own, openPlans).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := map[uint]uint64{}
	for _, r := range rows {
		out[r.NodeID] = r.PlanID
		if (r.State == "sent" || r.State == "verifying") && r.Action != "refresh" {
			groups[r.GroupID] = true
		}
	}
	return out, nil
}

var releaseVersion = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

func compareNumber(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	return strings.Compare(a, b)
}

func newerNodeVersion(target, current string) bool {
	a, b := releaseVersion.FindStringSubmatch(target), releaseVersion.FindStringSubmatch(current)
	if a == nil || b == nil || len(target) > 64 || len(current) > 64 {
		return false
	}
	for _, v := range []string{a[4], b[4]} {
		for _, part := range strings.Split(v, ".") {
			if len(part) > 1 && part[0] == '0' && strings.Trim(part, "0123456789") == "" {
				return false
			}
		}
	}
	for i := 1; i <= 3; i++ {
		if n := compareNumber(a[i], b[i]); n != 0 {
			return n > 0
		}
	}
	if a[4] == "" || b[4] == "" {
		return a[4] == "" && b[4] != ""
	}
	left, right := strings.Split(a[4], "."), strings.Split(b[4], ".")
	for i := range min(len(left), len(right)) {
		x, y := left[i], right[i]
		if x == y {
			continue
		}
		xn, yn := strings.Trim(x, "0123456789") == "", strings.Trim(y, "0123456789") == ""
		if xn != yn {
			return !xn
		}
		if xn {
			return compareNumber(x, y) > 0
		}
		return x > y
	}
	return len(left) > len(right)
}

func upgradeFile(arch string) (string, int64) {
	switch arch {
	case "linux_amd64", "linux_amd64v3", "linux_arm64", "darwin_arm64", "darwin_amd64":
	default:
		return "", 0
	}
	if distFS == nil {
		return "", 0
	}
	name := "nodeclient_" + arch
	st, err := fs.Stat(distFS, name)
	if err != nil || !st.Mode().IsRegular() || st.Size() < 1<<20 || st.Size() > 128<<20 {
		return "", 0
	}
	return name, st.Size()
}

func snapshotUpgrade(arch string) (upgradeSpec, error) {
	name, size := upgradeFile(arch)
	if name == "" {
		return upgradeSpec{}, errors.New("面板缺少适用架构的节点程序")
	}
	f, err := distFS.Open(name)
	if err != nil {
		return upgradeSpec{}, err
	}
	defer f.Close()
	hash := sha256.New()
	count, err := io.Copy(hash, io.LimitReader(f, size+1))
	if err != nil || count != size {
		return upgradeSpec{}, errors.New("读取升级包失败，文件可能已变化")
	}
	return upgradeSpec{Version: nodeVersion, Arch: arch, Size: size, SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}

type rolloutNode struct {
	serviceNode
	CanUpgrade     bool   `json:"can_upgrade"`
	UpgradeProblem string `json:"upgrade_problem"`
}

func upgradeProblem(n serviceNode) string {
	switch {
	case n.PlanID != 0:
		return fmt.Sprintf("已加入计划 #%d", n.PlanID)
	case !n.Online || !n.Connected:
		return "节点或控制连接离线"
	case n.Arch == "":
		return "旧节点未上报回滚能力，请手动升级一次"
	case !n.CanRefresh:
		return "上报过期或已有任务"
	case n.Faults != 0:
		return "请先修复监听故障"
	case n.groupBusy:
		return "同组有维护任务正在执行"
	case !newerNodeVersion(nodeVersion, n.Version):
		return "已是目标版本、版本更高或版本号无效"
	case !n.UpgradeEnabled:
		return "节点未授权滚动升级"
	}
	if file, _ := upgradeFile(n.Arch); file == "" {
		return "面板缺少对应架构的升级包"
	}
	return ""
}

// 同组的破坏性动作不能在同一批，每台设备按用户提交顺序分配到最早可用批次。
// 升级首台单独验证，之后再提高并发。
func assignRolloutBatches(p *RolloutPlan) {
	first := 0
	if p.Action == "upgrade" && len(p.Items) > 0 {
		p.Items[0].Batch = 1
		first = 1
	}
	var groups []map[uint]bool
	var counts []int
	for k := first; k < len(p.Items); k++ {
		item := &p.Items[k]
		b := 0
		for b < len(groups) && (counts[b] >= p.BatchSize || p.Action != "refresh" && groups[b][item.GroupID]) {
			b++
		}
		if b == len(groups) {
			groups = append(groups, map[uint]bool{})
			counts = append(counts, 0)
		}
		counts[b]++
		groups[b][item.GroupID] = true
		item.Batch = b + 1 + first
	}
}
