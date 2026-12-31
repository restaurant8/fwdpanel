//go:build !linux

package main

import (
	"context"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// macOS 的计数器通过系统工具读取。没有所需工具或权限时显式标记缺测。
func (st *sysStatus) readCPUTimes() (busy, total uint64) { return }

func statusCommand(path string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/usr/sbin:/bin:/sbin"}
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func parseDarwinTraffic(data string, interfaces []string) (rx, tx uint64, valid bool) {
	for _, row := range strings.Split(data, "\n") {
		f := strings.Fields(row)
		if len(f) < 10 || !strings.HasPrefix(f[2], "<Link#") || strings.HasSuffix(f[0], "*") {
			continue
		}
		if (len(interfaces) > 0 && !slices.Contains(interfaces, f[0])) || (len(interfaces) == 0 && strings.HasPrefix(f[0], "lo")) {
			continue
		}
		// 无硬件地址的网卡少一列，从行尾读取字节计数。
		r, e1 := strconv.ParseUint(f[len(f)-5], 10, 64)
		t, e2 := strconv.ParseUint(f[len(f)-2], 10, 64)
		if e1 == nil && e2 == nil {
			rx += r
			tx += t
			valid = true
		}
	}
	return
}

func readNet() (rx, tx uint64, valid bool) {
	if runtime.GOOS != "darwin" {
		return
	}
	return parseDarwinTraffic(statusCommand("/usr/sbin/netstat", "-ibn"), env.countIfaces)
}

var recentCPU struct {
	sync.Mutex
	at, started time.Time
	pct         float64
}

// 首行是开机以来平均值，仅使用第二行的一秒区间。采集中不阻塞同步和心跳。
func darwinCPU() (float64, bool) {
	recentCPU.Lock()
	defer recentCPU.Unlock()
	now := time.Now()
	if now.Sub(recentCPU.started) >= 5*time.Second {
		recentCPU.started = now
		go func() {
			output := statusCommand("/usr/sbin/iostat", "-c", "2", "-w", "1", "-n", "0")
			lines := strings.Split(output, "\n")
			if len(lines) < 4 {
				return
			}
			fields := strings.Fields(lines[len(lines)-1])
			if len(fields) != 6 {
				return
			}
			idle, err := strconv.ParseFloat(fields[2], 64)
			if err == nil && idle >= 0 && idle <= 100 {
				recentCPU.Lock()
				recentCPU.at, recentCPU.pct = time.Now(), 100-idle
				recentCPU.Unlock()
			}
		}()
	}
	if now.Sub(recentCPU.at) > 45*time.Second {
		return 0, false
	}
	return recentCPU.pct, true
}

func sysctl(name string) string {
	return statusCommand("/usr/sbin/sysctl", "-n", name)
}

func readMem() (used, total uint64) {
	total, _ = strconv.ParseUint(sysctl("hw.memsize"), 10, 64)
	if runtime.GOOS != "darwin" || total == 0 {
		return 0, 0
	}
	return darwinMemory(statusCommand("/usr/bin/vm_stat"), total)
}

func darwinMemory(output string, total uint64) (uint64, uint64) {
	lines := strings.Split(output, "\n")
	head, _, _ := strings.Cut(lines[0], " bytes")
	_, size, ok := strings.Cut(head, "page size of ")
	page, err := strconv.ParseUint(size, 10, 64)
	if !ok || err != nil || page == 0 {
		return 0, 0
	}
	var pages uint64
	found := 0
	for _, line := range lines[1:] {
		name, count, _ := strings.Cut(line, ":")
		switch name {
		case "Pages active", "Pages wired down", "Pages occupied by compressor":
			v, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(count), "."), 10, 64)
			if err != nil || v > total/page {
				return 0, 0
			}
			pages += v
			found++
		}
	}
	if found != 3 || pages > total/page {
		return 0, 0
	}
	return pages * page, total
}

func (s *sampler) readSystem(st *sysStatus) {
	if s.at.IsZero() && runtime.GOOS == "darwin" {
		s.platform = strings.TrimSpace("macOS " + sysctl("kern.osproductversion"))
		s.cpuModel = sysctl("machdep.cpu.brand_string")
	}
	st.Platform, st.CPUModel = s.platform, s.cpuModel
	st.MemUsed, st.MemTotal = readMem()
	st.parseLoads(strings.Trim(sysctl("vm.loadavg"), "{} "))
	// kern.boottime 形如 "{ sec = 1700000000, usec = 0 } ..."
	_, rest, ok := strings.Cut(sysctl("kern.boottime"), "sec = ")
	if !ok {
		return
	}
	num, _, _ := strings.Cut(rest, ",")
	sec, err := strconv.ParseInt(num, 10, 64)
	if now := time.Now().Unix(); err == nil && sec > 0 && sec <= now {
		st.BootTime, st.Uptime = sec, now-sec
	}
}

func readDisk() (used, total uint64) {
	var st syscall.Statfs_t
	if syscall.Statfs("/", &st) != nil {
		return
	}
	total = st.Blocks * uint64(st.Bsize)
	used = total - st.Bavail*uint64(st.Bsize)
	return
}
