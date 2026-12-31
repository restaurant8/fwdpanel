package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// 只有开启滚动升级并通过本机安装检查的节点才使用固定的主进程。
// 每次接管直接启动一个同级进程，避免多次升级产生多层父子进程。
// 3/4 是原来的事件和命令管道，5 是本机传递文件描述符的私有通道。
// 候选另从 6 接收与上一代直连的套接字。没有对外监听或落地的交接文件。
const managerEnv = "FWDPANEL_MANAGED_UID"

func localPair() (*net.UnixConn, *os.File, error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, nil, err
	}
	for _, fd := range fds {
		syscall.CloseOnExec(fd)
	}
	a := os.NewFile(uintptr(fds[0]), "local")
	b := os.NewFile(uintptr(fds[1]), "peer")
	c, err := unixChannel(a)
	if err != nil {
		b.Close()
		return nil, nil, err
	}
	return c, b, nil
}
func unixChannel(f *os.File) (*net.UnixConn, error) {
	defer f.Close()
	c, err := net.FileConn(f)
	if err != nil {
		return nil, err
	}
	if u, ok := c.(*net.UnixConn); ok {
		return u, nil
	}
	c.Close()
	return nil, errors.New("交接管道类型错误")
}
func sendFile(c *net.UnixConn, f *os.File) error {
	raw, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var writeErr error
	// File.Fd 可能将共享文件描述符改成阻塞模式。只在 Control 的生存期内取整数。
	if err = raw.Control(func(fd uintptr) { _, _, writeErr = c.WriteMsgUnix([]byte{1}, syscall.UnixRights(int(fd)), nil) }); err != nil {
		return err
	}
	return writeErr
}
func receiveFile(c *net.UnixConn) (*os.File, error) {
	var data [1]byte
	rights := make([]byte, syscall.CmsgSpace(4))
	n, m, flags, _, err := c.ReadMsgUnix(data[:], rights)
	if err != nil {
		return nil, err
	}
	msgs, err := syscall.ParseSocketControlMessage(rights[:m])
	if err != nil || len(msgs) != 1 {
		return nil, errors.New("缺少监听文件")
	}
	fds, err := syscall.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) != 1 || flags&syscall.MSG_CTRUNC != 0 || n != 1 || data[0] != 1 {
		for _, fd := range fds {
			syscall.Close(fd)
		}
		return nil, errors.New("监听文件无效")
	}
	syscall.CloseOnExec(fds[0])
	return os.NewFile(uintptr(fds[0]), "handoff"), nil
}

type managedProcess struct {
	cmd      *exec.Cmd
	commands *os.File
	link     *net.UnixConn
	messages chan string
	done     chan struct{}
	stop     chan struct{}
}

func spawnManaged(path, uid, raw string, peer *os.File) (*managedProcess, error) {
	events, out, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer out.Close()
	in, commands, err := os.Pipe()
	if err != nil {
		events.Close()
		return nil, err
	}
	defer in.Close()
	link, file, err := localPair()
	if err != nil {
		events.Close()
		commands.Close()
		return nil, err
	}
	defer file.Close()
	cmd := exec.Command(path, os.Args[1:]...)
	cmd.Args[0] = os.Args[0]
	cmd.Env = append(os.Environ(), managerEnv+"="+uid)
	cmd.ExtraFiles = []*os.File{out, in, file}
	if peer != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, peer)
		cmd.Env = append(cmd.Env, workerEnv+"="+raw)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err = cmd.Start(); err != nil {
		events.Close()
		commands.Close()
		link.Close()
		return nil, err
	}
	p := &managedProcess{cmd: cmd, commands: commands, link: link, messages: make(chan string), done: make(chan struct{}), stop: make(chan struct{})}
	go func() {
		defer events.Close()
		defer close(p.messages)
		scan := bufio.NewScanner(events)
		for scan.Scan() {
			select {
			case p.messages <- scan.Text():
			case <-p.stop:
				return
			}
		}
	}()
	go func() { cmd.Wait(); close(p.done) }()
	return p, nil
}
func (p *managedProcess) close() {
	if p == nil {
		return
	}
	close(p.stop)
	p.commands.Close()
	p.link.Close()
	select {
	case <-p.done:
	default:
		p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
			p.cmd.Process.Kill()
			<-p.done
		}
	}
}

func runManager(enabled bool, panel, uid string) bool {
	if !enabled || os.Getenv(managerEnv) != "" || os.Getenv(workerEnv) != "" || !upgradeAllowed(true, panel) {
		return false
	}
	exe, err := os.Executable()
	if err != nil || safeInstall(exe) == nil {
		return false
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGHUP, os.Interrupt)
	defer signal.Stop(signals)
	current, err := spawnManaged(exe, uid, "", nil)
	if err != nil {
		log.Printf("无法启动升级看护，继续使用原升级方式")
		return false
	}
	os.Unsetenv(receiptEnv)
	os.Unsetenv(rollbackEnv)
	var retired *managedProcess
	var drained <-chan struct{}
	defer func() { current.close(); retired.close() }()
	for {
		select {
		case <-signals:
			return true
		case <-drained:
			retired.close()
			retired, drained = nil, nil
		case line, ok := <-current.messages:
			if !ok {
				// 非预期退出必须让 systemd 看到失败。
				current.close()
				retired.close()
				os.Exit(1)
			}
			op, raw, _ := strings.Cut(line, " ")
			if op == "hot" {
				current.link.SetReadDeadline(time.Now().Add(5 * time.Second))
				fd, err := receiveFile(current.link)
				if err != nil {
					continue
				}
				// 当前进程在收到旧进程的最后一份流量后才再次开放升级。
				if retired != nil {
					select {
					case <-drained:
						retired.close()
						retired, drained = nil, nil
					case <-time.After(time.Second):
						fd.Close()
						continue
					}
				}
				original := safeInstall(exe)
				next, stop := validateManaged(exe, uid, raw, fd, current.done, signals)
				if stop {
					return true
				}
				if next != nil {
					retired, drained = current, current.done
					current = next
				} else if !current.resumed(raw) {
					// 候选已经被回收。原进程可能在退役后丢失了确认或意外
					// 退出，必须先确认它停止，再用恢复过的原程序重新接管。
					current.close()
					current = nil
					if !sameInstall(exe, original) {
						log.Fatal("无法确认已恢复的原节点程序，已停止接管")
					}
					var trial upgradeTrial
					if json.Unmarshal([]byte(raw), &trial) == nil && serviceID.MatchString(trial.ID) {
						os.Setenv(rollbackEnv, trial.ID+" handoff")
					}
					current, err = spawnManaged(exe, uid, "", nil)
					os.Unsetenv(rollbackEnv)
					if err != nil {
						log.Fatal("恢复原节点进程失败")
					}
				}
				continue
			}
			// 继续兼容等待空闲后升级与显式重启，原始 PID 负责原地替换。
			envVar := ""
			if op == "restart" && serviceID.MatchString(raw) {
				envVar = receiptEnv + "=" + raw
			}
			if op == "next" {
				var t upgradeTrial
				if json.Unmarshal([]byte(raw), &t) == nil && t.UID == uid && serviceID.MatchString(t.ID) && !t.Spec.Hot && t.Spec.valid() {
					envVar = watchEnv + "=" + raw
				}
			}
			if envVar == "" {
				continue
			}
			select {
			case <-current.done:
			case <-time.After(3 * time.Second):
				continue
			}
			if !current.cmd.ProcessState.Success() || safeInstall(exe) == nil {
				continue
			}
			current.close()
			current = nil
			retired.close()
			retired = nil
			if err := syscall.Exec(exe, os.Args, append(os.Environ(), envVar)); err != nil {
				log.Fatal("节点无法重新启动")
			}
		}
	}
}

// 仅接受本次旧进程的明确回执。失败时两个候选都不得继续持有监听。
func (p *managedProcess) resumed(raw string) bool {
	var t upgradeTrial
	if json.Unmarshal([]byte(raw), &t) != nil || !serviceID.MatchString(t.ID) {
		return false
	}
	select {
	case <-p.done:
		return false
	case msg, ok := <-p.messages:
		return ok && msg == "resumed "+t.ID
	case <-time.After(handoffPhase + handoffGrace):
		return false
	}
}

// 旧进程先关闭监听、发出快照，候选再经看护确认。只要尚未收到
// activate，候选的接收门就不会开放。写入命令不能证明对方已接管，
// 还要等候选明确确认监听已开放，才可以删除备份。
func (p *managedProcess) activate() bool {
	sent := false
	timer := time.NewTimer(handoffPhase + handoffGrace)
	defer timer.Stop()
	for {
		select {
		case <-p.done:
			return false
		case <-timer.C:
			return false
		case msg, ok := <-p.messages:
			if !ok {
				return false
			}
			switch msg {
			case "ready":
				continue
			case "retired":
				if sent {
					return false
				}
				if _, err := p.commands.WriteString("activate\n"); err != nil {
					return false
				}
				sent = true
				timer.Reset(handoffPhase + handoffGrace)
			case "activated":
				select {
				case <-p.done:
					return false
				default:
					return sent
				}
			default:
				return false
			}
		}
	}
}

// 候选只能在本地规定的验证期结束、旧进程确认能交接后提交。
// 失败前旧进程一直持有监听，关闭候选管道即可恢复旧节点的控制循环。
func validateManaged(exe, uid, raw string, peer *os.File, oldDone <-chan struct{}, signals <-chan os.Signal) (winner *managedProcess, stop bool) {
	defer peer.Close()
	var t upgradeTrial
	if json.Unmarshal([]byte(raw), &t) != nil || t.UID != uid || !serviceID.MatchString(t.ID) || !t.Spec.Hot || !t.Spec.valid() {
		return nil, false
	}
	stage := t.stage(exe)
	old, next := safeInstall(exe), safeInstall(stage)
	if old == nil || next == nil || t.Spec.verify(stage) != "" {
		return nil, false
	}
	p, err := spawnManaged(stage, uid, raw, peer)
	if err != nil {
		return nil, false
	}
	peer.Close()
	defer func() {
		if winner == nil {
			p.close()
		}
	}()
	w := upgradeWindow{started: time.Now(), duration: time.Duration(t.Spec.VerifySec) * time.Second}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	preparing := false
	for {
		select {
		case <-signals:
			return nil, true
		case <-oldDone:
			return nil, false
		case now := <-tick.C:
			if w.expired(now) != "" {
				return nil, false
			}
		case msg, ok := <-p.messages:
			now := time.Now()
			if !ok || w.expired(now) != "" {
				return nil, false
			}
			switch msg {
			case "ready":
				if w.ready(now) && !preparing {
					preparing = true
					if _, err := p.commands.WriteString("prepare2\n"); err != nil {
						return nil, false
					}
				}
			case "prepared":
				if !preparing || w.first.IsZero() || t.promote(exe, old, next, p.commands, p.activate) != "" {
					return nil, false
				}
				return p, false
			default:
				return nil, false
			}
		}
	}
}
