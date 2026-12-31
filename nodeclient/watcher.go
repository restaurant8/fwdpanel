package main

import (
	"bufio"
	"encoding/json"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// 看护进程仍是原节点的 PID。试运行期间旧程序一直在原位置，磁盘上没有
// 半安装的节点。独立运行和 systemd 都由同一主进程接收停止通知。
const (
	watchEnv    = "FWDPANEL_UPGRADE_WATCH"
	workerEnv   = "FWDPANEL_UPGRADE_TRIAL"
	rollbackEnv = "FWDPANEL_UPGRADE_ROLLBACK"
)

// 沿用原进程内的身份，本次切换不创建、覆盖或重写节点 ID 文件。
func trialUID() string {
	if uid := os.Getenv(managerEnv); uid != "" {
		return uid
	}
	for _, key := range []string{watchEnv, workerEnv} {
		var t upgradeTrial
		if raw := os.Getenv(key); raw != "" && json.Unmarshal([]byte(raw), &t) == nil && serviceID.MatchString(t.ID) {
			return t.UID
		}
	}
	return ""
}

type upgradeWorker struct {
	link     *net.UnixConn
	phases   chan string
	syncOK   atomic.Bool
	events   *os.File
	commands *os.File
}

func (w *upgradeWorker) send(line string) bool {
	_, err := w.events.WriteString(line + "\n")
	return err == nil
}

func (w *upgradeWorker) replace(command string) {
	// 只在父进程已接到请求后才退出，下一轮由原 PID 原地重启，不嵌套看护。
	if w.send(command) {
		os.Exit(0)
	}
}

func (w *upgradeWorker) heartbeat(r *serviceReport) {
	switch {
	case r.Faults != 0:
		w.send("listener")
	case w.syncOK.Load() && r.Generation > 0 && r.SyncAgeSec <= 12:
		w.send("ready")
	}
}

func (s *serviceState) verifying() bool {
	if s.worker == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.upgrade.State == "verifying"
}

func (s *serviceState) upgradeSync(ok bool) {
	if !s.verifying() {
		return
	}
	s.worker.syncOK.Store(ok)
	if !ok {
		s.worker.send("lost")
	}
}

func (c *control) configureUpgrade(enable bool) {
	s := c.service
	exe, err := os.Executable()
	var info os.FileInfo
	if err == nil && upgradeAllowed(enable, c.panelURL()) {
		info = safeInstall(exe)
	}
	if info != nil {
		s.executable, s.image, s.upgradeEnabled = exe, info, true
	}
	if enable && !s.upgradeEnabled {
		log.Print("未开放滚动升级，请检查本机权限、面板地址和执行限制")
	}
	rollback := os.Getenv(rollbackEnv)
	os.Unsetenv(rollbackEnv)
	if sid, reason, ok := strings.Cut(rollback, " "); ok && serviceID.MatchString(sid) {
		s.setUpgrade(sid, "rolled_back", reason)
	}
	raw := os.Getenv(workerEnv)
	os.Unsetenv(workerEnv)
	managed := os.Getenv(managerEnv) != ""
	os.Unsetenv(managerEnv)
	if raw == "" && !managed {
		return
	}
	if managed {
		syscall.CloseOnExec(5)
		if raw != "" {
			syscall.CloseOnExec(6)
		}
		w := &upgradeWorker{events: os.NewFile(3, "events"), commands: os.NewFile(4, "commands"), phases: make(chan string, 2)}
		syscall.CloseOnExec(3)
		syscall.CloseOnExec(4)
		w.link, err = unixChannel(os.NewFile(5, "control"))
		if err != nil {
			log.Fatal("看护通道不可用")
		}
		s.worker = w
		go func() {
			scan := bufio.NewScanner(w.commands)
			for scan.Scan() {
				w.phases <- scan.Text()
			}
			os.Exit(1)
		}()
		if raw == "" {
			return
		}
	}
	var t upgradeTrial
	if json.Unmarshal([]byte(raw), &t) != nil || !serviceID.MatchString(t.ID) {
		log.Fatal("升级验证参数无效")
	}
	w := s.worker
	if !managed {
		w = &upgradeWorker{events: os.NewFile(3, "events"), commands: os.NewFile(4, "commands")}
		syscall.CloseOnExec(3)
		syscall.CloseOnExec(4)
	}
	exe, ok := strings.CutSuffix(filepath.Dir(exe), ".rollout-"+t.ID)
	switch {
	case !s.upgradeEnabled || !ok || safeInstall(exe) == nil || t.Spec.Hot != managed:
		w.send("disabled")
	case version != t.Spec.Version:
		w.send("wrong_version")
	case buildArch != t.Spec.Arch:
		w.send("architecture")
	case t.Config != startupConfigHash():
		w.send("invalid")
	case c.uid != t.UID:
		w.send("wrong_uid")
	default:
		s.executable, s.worker = exe, w
		c.maintenance.Lock()
		s.setUpgrade(t.ID, "verifying", "")
		if managed {
			g, identity, err := inheritListeners(&t, c.panelURL())
			if err != nil {
				os.Exit(1)
			}
			startupIdentity = identity
			s.previous.Store(g)
			c.in.previous, s.out.previous = g, g
			return
		}
		go func() {
			// 管道也负责检测主进程意外退出。后台不可遗留仍在监听的子进程。
			commands := bufio.NewScanner(w.commands)
			if commands.Scan() && commands.Text() == "commit" {
				s.setUpgrade(t.ID, "succeeded", "")
				c.maintenance.Unlock()
				commands.Scan()
			}
			os.Exit(1)
		}()
		return
	}
	os.Exit(1)
}

func watchUpgrade(enable bool, panel, uid string) bool {
	raw := os.Getenv(watchEnv)
	os.Unsetenv(watchEnv)
	if raw == "" {
		return false
	}
	var t upgradeTrial
	if json.Unmarshal([]byte(raw), &t) != nil || !serviceID.MatchString(t.ID) {
		return false
	}
	exe, err := os.Executable()
	if err != nil || !upgradeAllowed(enable, panel) || !t.Spec.valid() || uid != t.UID || t.Config != startupConfigHash() || safeInstall(exe) == nil {
		os.Setenv(rollbackEnv, t.ID+" disabled")
		return false
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGHUP, os.Interrupt)
	defer signal.Stop(stop)
	reason := t.supervise(exe, raw, stop)
	if reason != "" {
		t.cleanup(exe)
	}
	select {
	case <-stop:
		return true
	default:
	}
	if reason == "" {
		return true
	}
	log.Printf("候选版本未通过验证 (%s)，恢复原程序", reason)
	// 看护进程尚未启动控制连接与监听，可直接沿用原进程及其已加载的配置。
	os.Setenv(rollbackEnv, t.ID+" "+reason)
	return false
}

// 只有候选进程在健康窗口两端都能成功向面板上报，才提交。面板中断、进程
// 假死均由本地单调时钟判定，不能通过快速重复发送心跳提前确认。
type upgradeWindow struct {
	started, first, last time.Time
	duration             time.Duration
}

func (v *upgradeWindow) expired(now time.Time) string {
	if now.Sub(v.started) >= v.duration+45*time.Second {
		return "timeout"
	}
	if v.last.IsZero() {
		if now.Sub(v.started) >= 30*time.Second {
			return "timeout"
		}
	} else if now.Sub(v.last) >= 12*time.Second {
		return "disconnected"
	}
	return ""
}

func (v *upgradeWindow) ready(now time.Time) bool {
	if v.first.IsZero() {
		v.first = now
	}
	v.last = now
	return now.Sub(v.first) >= v.duration
}

// 确认替换成功且已把结果交给仍在运行的候选前，保留原文件的硬链接。
// 新版本已经就绪，提交不再重启，面板看到的启动标识和底层连接均保持不变。
func (t upgradeTrial) promote(exe string, original, candidate os.FileInfo, commands *os.File, confirm func() bool) string {
	stage := t.stage(exe)
	if !sameInstall(exe, original) || !sameInstall(stage, candidate) {
		return "storage"
	}
	if reason := t.Spec.verify(stage); reason != "" {
		return reason
	}
	backup := filepath.Join(filepath.Dir(stage), "previous")
	if os.Link(exe, backup) != nil {
		return "commit"
	}
	if os.Rename(stage, exe) != nil {
		os.Remove(backup)
		return "commit"
	}
	if _, err := commands.WriteString("commit\n"); err != nil || (confirm != nil && !confirm()) {
		if err := os.Rename(backup, exe); err != nil {
			log.Printf("自动恢复文件失败，已保留备份 %s: %v", backup, err)
		} else {
			t.cleanup(exe)
		}
		return "commit"
	}
	os.Remove(backup)
	t.cleanup(exe)
	return ""
}

func (t upgradeTrial) supervise(exe, raw string, stop <-chan os.Signal) string {
	stage := t.stage(exe)
	original, candidate := safeInstall(exe), safeInstall(stage)
	if original == nil || candidate == nil {
		return "storage"
	}
	if reason := t.Spec.verify(stage); reason != "" {
		return reason
	}
	events, out, err := os.Pipe()
	if err != nil {
		return "launch"
	}
	defer events.Close()
	defer out.Close()
	in, commands, err := os.Pipe()
	if err != nil {
		return "launch"
	}
	defer in.Close()
	defer commands.Close()
	cmd := exec.Command(stage, os.Args[1:]...)
	cmd.Args[0] = os.Args[0]
	cmd.Env = append(os.Environ(), workerEnv+"="+raw)
	cmd.ExtraFiles = []*os.File{out, in}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err = cmd.Start(); err != nil {
		return "launch"
	}
	out.Close()
	in.Close()

	// 先读完退出前发出的最后一个事件，再判断是否需要恢复。
	messages := make(chan string)
	quit := make(chan struct{})
	defer close(quit)
	go func() {
		defer close(messages)
		scan := bufio.NewScanner(events)
		for scan.Scan() {
			select {
			case messages <- scan.Text():
			case <-quit:
				return
			}
		}
	}()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		if done != nil {
			cmd.Process.Kill()
			<-done
		}
	}()
	window := upgradeWindow{started: time.Now(), duration: time.Duration(t.Spec.VerifySec) * time.Second}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	committed := false
	var follow string
	for {
		select {
		case <-stop:
			if !committed {
				defer t.cleanup(exe)
			}
			cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-done:
				done = nil
			case <-time.After(3 * time.Second):
			}
			return ""
		case now := <-tick.C:
			if reason := window.expired(now); reason != "" {
				return reason
			}
		case msg, ok := <-messages:
			if !ok {
				select {
				case err = <-done:
					done = nil
				case <-time.After(3 * time.Second):
					if !committed {
						return "exit"
					}
					return ""
				}
				if !committed {
					return "exit"
				}
				if err == nil && follow != "" && sameInstall(exe, candidate) {
					if err := syscall.Exec(exe, os.Args, append(os.Environ(), follow)); err != nil {
						log.Printf("无法重新启动已安装的节点程序: %v", err)
						os.Exit(1)
					}
				}
				if err != nil {
					os.Exit(1)
				}
				return ""
			}
			if committed {
				if sid, ok := strings.CutPrefix(msg, "restart "); ok && serviceID.MatchString(sid) {
					follow = receiptEnv + "=" + sid
				} else if data, ok := strings.CutPrefix(msg, "next "); ok {
					var next upgradeTrial
					if json.Unmarshal([]byte(data), &next) == nil && serviceID.MatchString(next.ID) && next.UID == t.UID && next.Spec.valid() && newerNodeVersion(next.Spec.Version, t.Spec.Version) {
						follow = watchEnv + "=" + data
					}
				}
				continue
			}
			now := time.Now()
			if reason := window.expired(now); reason != "" {
				return reason
			}
			switch msg {
			case "lost":
				window.first = time.Time{}
			case "ready":
				if window.ready(now) {
					if reason := t.promote(exe, original, candidate, commands, nil); reason != "" {
						return reason
					}
					committed = true
					tick.Stop()
				}
			case "wrong_version", "wrong_uid", "architecture", "disabled", "listener", "invalid":
				return msg
			default:
				return "invalid"
			}
		}
	}
}
