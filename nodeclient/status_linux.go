package main

import (
	"bufio"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func (s *sampler) readSystem(st *sysStatus) {
	if s.at.IsZero() {
		s.platform = hostLabel("/etc/os-release", "=", "PRETTY_NAME")
		s.cpuModel = hostLabel("/proc/cpuinfo", ":", "model name", "Hardware", "Processor")
	}
	st.Platform, st.CPUModel = s.platform, s.cpuModel
	// /proc/loadavg 给出的是线程数。只低频枚举进程目录，不读各进程的状态或命令行。
	if time.Since(s.processesAt) >= 30*time.Second {
		s.processes = processCount()
		s.processesAt = time.Now()
	}
	st.Processes = s.processes
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		st.parseLoads(string(b))
	}
	st.Uptime = readUptime()
	st.readMemory()
}

// 只采集指定的展示字段，不执行 os-release 中的内容，也不上报序列号等信息。
func hostLabel(path, sep string, keys ...string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), sep)
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if !ok || value == "" || len(value) > 160 {
			continue
		}
		for _, wanted := range keys {
			if strings.TrimSpace(key) == wanted {
				return value
			}
		}
	}
	return ""
}

func processCount() int {
	dir, err := os.Open("/proc")
	if err != nil {
		return 0
	}
	defer dir.Close()
	count := 0
	for {
		names, err := dir.Readdirnames(256)
		for _, name := range names {
			if _, err := strconv.ParseUint(name, 10, 32); err == nil {
				count++
			}
		}
		if err == io.EOF {
			return count
		}
		if err != nil {
			return 0
		}
	}
}

func (st *sysStatus) readCPUTimes() (busy, total uint64) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return
	}
	data := string(b)
	if _, rest, ok := strings.Cut(data, "\nbtime "); ok {
		stamp, _, _ := strings.Cut(rest, "\n")
		st.BootTime, _ = strconv.ParseInt(stamp, 10, 64)
	}
	line, _, _ := strings.Cut(data, "\n")
	f := strings.Fields(line)
	if len(f) < 5 || f[0] != "cpu" {
		return
	}
	for i, s := range f[1:] {
		v, _ := strconv.ParseUint(s, 10, 64)
		total += v
		if i != 3 && i != 4 { // idle, iowait
			busy += v
		}
	}
	return
}

func readMem() (used, total uint64) {
	var st sysStatus
	st.readMemory()
	return st.MemUsed, st.MemTotal
}

func (st *sysStatus) readMemory() {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return
	}
	var total, avail, swap, free uint64
	var hasAvail, hasFree bool
	for line := range strings.SplitSeq(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		v, err := strconv.ParseUint(f[1], 10, 54)
		if err != nil {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			total = v * 1024
		case "MemAvailable:":
			avail, hasAvail = v*1024, true
		case "SwapTotal:":
			swap = v * 1024
		case "SwapFree:":
			free, hasFree = v*1024, true
		}
	}
	if hasAvail && avail <= total {
		st.MemUsed, st.MemTotal = total-avail, total
	}
	if hasFree && swap > 0 && free <= swap {
		used := swap - free
		st.SwapUsed, st.SwapTotal = &used, swap
	}
}

func readUptime() int64 {
	b, _ := os.ReadFile("/proc/uptime")
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return int64(v)
}

// 选择默认路由对应的网卡，兼容只有内网地址的 NAT 主机。
// 用户指定 COUNT_INTERFACE 时完全按配置统计，读不到路由时沿用非回环口。
func defaultRouteIfaces() map[string]bool {
	out := map[string]bool{}
	if data, err := os.ReadFile("/proc/net/route"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Fields(line)
			if len(f) >= 8 && f[1] == "00000000" && f[7] == "00000000" {
				out[f[0]] = true
			}
		}
	}
	if data, err := os.ReadFile("/proc/net/ipv6_route"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Fields(line)
			if len(f) >= 10 && f[0] == strings.Repeat("0", 32) && f[1] == "00" && f[9] != "lo" {
				out[f[9]] = true
			}
		}
	}
	if is, err := net.Interfaces(); err == nil {
		for _, i := range is {
			if i.Flags&net.FlagUp == 0 {
				delete(out, i.Name)
			}
		}
	}
	return out
}

// readNet 返回选中网卡累计的收、发字节数。
func readNet() (rx, tx uint64, valid bool) {
	b, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return
	}
	var defaults map[string]bool
	if len(env.countIfaces) == 0 {
		defaults = defaultRouteIfaces()
	}
	for _, line := range strings.Split(string(b), "\n") {
		name, rest, ok := strings.Cut(line, ":")
		name = strings.TrimSpace(name)
		if !ok || name == "lo" || (len(defaults) > 0 && !defaults[name]) {
			continue
		}
		if len(env.countIfaces) > 0 {
			wanted := false
			for _, w := range env.countIfaces {
				wanted = wanted || w == name
			}
			if !wanted {
				continue
			}
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			continue
		}
		r, errRx := strconv.ParseUint(f[0], 10, 64)
		t, errTx := strconv.ParseUint(f[8], 10, 64)
		if errRx != nil || errTx != nil {
			continue
		}
		valid = true
		rx += r
		tx += t
	}
	return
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
