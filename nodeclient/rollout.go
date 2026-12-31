package main

import (
	"bytes"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// 升级任务只描述发布物。来源和本机安装路径始终由本机决定。
type upgradeSpec struct {
	Hot       bool   `json:"hot,omitempty"`
	Version   string `json:"version"`
	Arch      string `json:"arch"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	VerifySec int    `json:"verify_sec"`
}

// 未知参数（如 URL、脚本或目标文件名）不参与任何操作，整个任务作废。
func (u *upgradeSpec) UnmarshalJSON(data []byte) error {
	type wire upgradeSpec
	var spec wire
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&spec); err != nil {
		*u = upgradeSpec{}
		return nil
	}
	*u = upgradeSpec(spec)
	return nil
}

type upgradeResult struct{ ID, State, Reason string }
type upgradeTrial struct {
	ID     string
	Spec   upgradeSpec
	UID    string
	Config string
}

// 只传本地有效配置的摘要，避免原地切换期间改动配置文件切换到另一组节点。
func startupConfigHash() string {
	h := sha256.New()
	encoder := json.NewEncoder(h)
	flag.Visit(func(f *flag.Flag) { encoder.Encode([2]string{f.Name, f.Value.String()}) })
	return hex.EncodeToString(h.Sum(nil))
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

func (u *upgradeSpec) valid() bool {
	if u == nil || u.Size < 1<<20 || u.Size > 128<<20 || u.VerifySec < 5 || u.VerifySec > 120 ||
		len(u.SHA256) != 64 || strings.ToLower(u.SHA256) != u.SHA256 || !newerNodeVersion(u.Version, version) {
		return false
	}
	_, err := hex.DecodeString(u.SHA256)
	return err == nil && u.Arch == buildArch && (buildArch == runtime.GOOS+"_"+runtime.GOARCH ||
		(buildArch == "linux_amd64v3" && runtime.GOOS == "linux" && runtime.GOARCH == "amd64"))
}

func upgradeAllowed(enable bool, panel string) bool {
	if !enable || blockSystemCommands() {
		return false
	}
	return trustedIdentitySource(panel)
}

// 只在当前用户控制的安装目录内替换普通文件，不跟随软链，不放宽文件权限。
func safeInstall(path string) os.FileInfo {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path || !filepath.IsAbs(path) {
		return nil
	}
	for _, p := range []string{filepath.Dir(path), path} {
		info, err := os.Lstat(p)
		if err != nil || info.Mode().Perm()&0022 != 0 {
			return nil
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != os.Geteuid() {
			return nil
		}
		if p == path {
			if !info.Mode().IsRegular() || info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 || info.Mode().Perm()&0100 == 0 {
				return nil
			}
			return info
		}
		if !info.IsDir() {
			return nil
		}
	}
	return nil
}

func sameInstall(exe string, info os.FileInfo) bool {
	now := safeInstall(exe)
	return now != nil && info != nil && os.SameFile(now, info) && now.Size() == info.Size() && now.ModTime() == info.ModTime() && now.Mode() == info.Mode()
}

func (t upgradeTrial) stage(exe string) string {
	return filepath.Join(exe+".rollout-"+t.ID, "nodeclient")
}

// 只清理本次新建的私有目录内两个固定文件。不能递归删除未知文件。
func (t upgradeTrial) cleanup(exe string) {
	stage := t.stage(exe)
	dir := filepath.Dir(stage)
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return
	}
	os.Remove(stage)
	os.Remove(dir)
}

func validNodeBuild(path string) bool {
	b, err := buildinfo.ReadFile(path)
	if err != nil || b.Path != "fwdpanel/nodeclient" {
		return false
	}
	settings := map[string]string{}
	for _, s := range b.Settings {
		settings[s.Key] = s.Value
	}
	if settings["GOOS"] != runtime.GOOS || settings["GOARCH"] != runtime.GOARCH {
		return false
	}
	if runtime.GOARCH != "amd64" {
		return true
	}
	level := settings["GOAMD64"]
	if buildArch == "linux_amd64v3" {
		return level == "v3"
	}
	return level == "" || level == "v1"
}

func (u upgradeSpec) verify(path string) string {
	info := safeInstall(path)
	if info == nil || info.Size() != u.Size {
		return "size"
	}
	f, err := os.Open(path)
	if err != nil {
		return "storage"
	}
	defer f.Close()
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, u.Size+1))
	if err != nil || n != u.Size {
		return "size"
	}
	if hex.EncodeToString(hash.Sum(nil)) != u.SHA256 {
		return "sha256"
	}
	if !validNodeBuild(path) {
		return "architecture"
	}
	return ""
}

func (t upgradeTrial) download(panel, exe string, mode os.FileMode) (reason string) {
	if !upgradeAllowed(true, panel) || !serviceID.MatchString(t.ID) || !t.Spec.valid() {
		return "invalid"
	}
	req, err := http.NewRequest(http.MethodGet, panel+"/download/nodeclient_"+buildArch, nil)
	if err != nil {
		return "download"
	}
	req.Header.Set("Accept-Encoding", "identity")
	client := newPanelClient(70 * time.Second)
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		return "download"
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "download"
	}
	if res.ContentLength >= 0 && res.ContentLength != t.Spec.Size {
		return "size"
	}
	stage := t.stage(exe)
	if os.Mkdir(filepath.Dir(stage), 0700) != nil {
		return "storage"
	}
	defer func() {
		if reason != "" {
			t.cleanup(exe)
		}
	}()
	f, err := os.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "storage"
	}
	n, err := io.Copy(f, io.LimitReader(res.Body, t.Spec.Size+1))
	if err != nil || n != t.Spec.Size {
		f.Close()
		return "size"
	}
	if f.Chmod(mode.Perm()) != nil || f.Sync() != nil {
		f.Close()
		return "storage"
	}
	if f.Close() != nil {
		return "storage"
	}
	return t.Spec.verify(stage)
}

func (s *serviceState) setUpgrade(id, state, reason string) {
	s.mu.Lock()
	s.upgrade = upgradeResult{id, state, reason}
	s.mu.Unlock()
	notifyService(s.updates)
}

func (c *control) upgradeAck(j *serviceJob, result string) bool {
	return c.writeTo(j.ws, ctlMsg{T: "rollout_ack", SID: j.sid, Boot: c.service.boot, D: result, Service: c.reportService()})
}

func (c *control) upgradeBlock() string {
	if c.in.failureCount()+c.service.out.failureCount() != 0 {
		return "listener"
	}
	c.tmu.Lock()
	terminal := len(c.terms) != 0
	c.tmu.Unlock()
	if terminal || tcpConns.Load() != 0 || udpConns.Load() != 0 {
		return "active"
	}
	return ""
}

func (c *control) queueUpgrade(m ctlMsg) {
	s := c.service
	if s == nil || !serviceID.MatchString(m.SID) {
		return
	}
	c.wmu.Lock()
	ws := c.ws
	c.wmu.Unlock()
	if ws == nil {
		return
	}
	j := &serviceJob{ws: ws, sid: m.SID}
	s.mu.Lock()
	old, seen := s.upgrade, s.recent[m.SID] != ""
	s.mu.Unlock()
	switch {
	case m.Boot != s.boot:
		c.upgradeAck(j, "stale")
	case !s.upgradeEnabled || !upgradeAllowed(true, c.panelURL()):
		c.upgradeAck(j, "disabled")
	case m.D != "" || m.Force || m.Auto || !m.Upgrade.valid():
		c.upgradeAck(j, "invalid")
	case old.ID == m.SID || seen:
		if old.ID == m.SID && old.State == "staging" {
			c.upgradeAck(j, "staging")
		} else {
			c.upgradeAck(j, "stale")
		}
	case !c.maintenance.TryLock():
		c.upgradeAck(j, "busy")
	case s.previous.Load() != nil || c.uninstallInProgress():
		c.maintenance.Unlock()
		c.upgradeAck(j, "busy")
	default:
		reason := c.upgradeBlock()
		if m.Upgrade.Hot {
			if c.hotEligible() {
				reason = ""
			} else {
				reason = "active"
			}
		}
		if reason != "" {
			c.maintenance.Unlock()
			if reason == "active" {
				c.upgradeAck(j, reason)
			} else {
				c.upgradeAck(j, "failed")
			}
			return
		}
		j.upgrade = &upgradeTrial{ID: m.SID, UID: c.uid, Spec: *m.Upgrade, Config: startupConfigHash()}
		s.setUpgrade(j.sid, "staging", "")
		go c.stageUpgrade(j)
	}
}

func (c *control) failUpgrade(j *serviceJob, reason string) {
	c.service.setUpgrade(j.sid, "failed", reason)
	c.service.remember(j.sid, "failed")
	c.upgradeAck(j, "failed")
}

// 下载过程不阻塞控制通道与转发。完成后主循环再全量同步一次，确认流量已上报。
func (c *control) stageUpgrade(j *serviceJob) {
	s := c.service
	reason := ""
	switch {
	case !c.upgradeAck(j, "accepted"):
		reason = "stale"
	case !sameInstall(s.executable, s.image):
		reason = "storage"
	default:
		reason = j.upgrade.download(c.panelURL(), s.executable, s.image.Mode())
	}
	if reason != "" {
		c.failUpgrade(j, reason)
		c.maintenance.Unlock()
		return
	}
	j.deadline = time.Now().Add(serviceWindow)
	s.requests <- j
}

func (c *control) finishUpgrade(j *serviceJob, synced bool) {
	reason := "disconnected"
	if synced {
		if j.upgrade.Spec.Hot {
			reason = c.handoff(j)
		} else {
			reason = c.beginUpgrade(j, syscall.Exec)
		}
	}
	j.upgrade.cleanup(c.service.executable)
	c.failUpgrade(j, reason)
}

func (c *control) beginUpgrade(j *serviceJob, replace func(string, []string, []string) error) string {
	s := c.service
	if !upgradeAllowed(s.upgradeEnabled, c.panelURL()) {
		return "disabled"
	}
	if !sameInstall(s.executable, s.image) {
		return "storage"
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.ws == nil || c.ws != j.ws || !time.Now().Before(j.deadline) {
		return "stale"
	}
	s.repairMu.Lock()
	defer s.repairMu.Unlock()
	admissionMu.Lock()
	defer admissionMu.Unlock()
	if reason := c.upgradeBlock(); reason != "" {
		return reason
	}
	if hasUnreportedTraffic() {
		return "active"
	}
	ack := ctlMsg{T: "rollout_ack", SID: j.sid, Boot: s.boot, D: "staging"}
	if !c.writeLocked(j.ws, ack, time.Now().Add(2*time.Second)) || !time.Now().Before(j.deadline) {
		return "stale"
	}
	data, _ := json.Marshal(j.upgrade)
	if s.worker != nil {
		s.worker.replace("next " + string(data))
	} else {
		replace(s.executable, os.Args, append(os.Environ(), watchEnv+"="+string(data)))
	}
	return "launch"
}
