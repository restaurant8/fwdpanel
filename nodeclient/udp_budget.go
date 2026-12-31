package main

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// 在启动时估算一次容量。给 TCP、控制连接、日志和监听保留至少一半描述符。
// 内存按每个会话 128 KiB（含内核套接字和握手余量）估算，队列另留 1/16。
type udpCapacity struct {
	node, user, rule int
	bytes            int64
}

func sizeUDP(memory, files uint64) udpCapacity {
	n := int(min(memory/(128<<10), files/2, 1<<20))
	n = max(n, 1)
	return udpCapacity{node: n, user: max(1, n*3/4), rule: max(1, n/2), bytes: int64(min(memory/16, 1<<31))}
}

func nodeCapacity() udpCapacity {
	memory := uint64(debug.SetMemoryLimit(-1))
	if runtime.GOOS == "linux" {
		if _, m := readMem(); m > 0 {
			memory = min(memory, m)
		}
		for _, file := range []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"} {
			if raw, err := os.ReadFile(file); err == nil {
				if v, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64); err == nil && v > 0 {
					memory = min(memory, v)
				}
			}
		}
	}
	if memory >= 1<<60 {
		memory = 1 << 30
	}
	files := uint64(16384)
	var r syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r) == nil {
		files = uint64(r.Cur)
	}
	return sizeUDP(memory, files)
}

type udpQuota struct {
	sync.Mutex
	max          udpCapacity
	count        int
	users, rules map[uint]int
	pending      atomic.Int64
}

var udpResources = udpQuota{max: nodeCapacity()}

// 只在建连和释放时加锁。转发已建立的会话不检查外部状态。
func (q *udpQuota) acquire(user, rule uint) bool {
	q.Lock()
	defer q.Unlock()
	if q.count >= q.max.node || (user != 0 && q.users[user] >= q.max.user) || q.rules[rule] >= q.max.rule {
		return false
	}
	if q.rules == nil {
		q.rules = make(map[uint]int)
		q.users = make(map[uint]int)
	}
	q.count++
	q.users[user]++
	q.rules[rule]++
	return true
}

func (q *udpQuota) release(user, rule uint) {
	q.Lock()
	q.count--
	if q.users[user]--; q.users[user] == 0 {
		delete(q.users, user)
	}
	if q.rules[rule]--; q.rules[rule] == 0 {
		delete(q.rules, rule)
	}
	q.Unlock()
}

func (q *udpQuota) reserve(n int64) bool {
	if q.pending.Add(n) > q.max.bytes {
		q.pending.Add(-n)
		return false
	}
	return true
}

// 尚未认证的握手限制不计入已验证业务会话。按来源 IP 而非源端口计算，
// 在身份验证完成后立即释放，慢目标和探测不会长期占用其他来源的握手名额。
type handshakeSlots struct {
	sync.Mutex
	total, limit, perIP int
	peers               map[netip.Addr]int
}

func newHandshakeSlots(limit int) *handshakeSlots {
	return &handshakeSlots{limit: limit, perIP: max(4, limit/4), peers: make(map[netip.Addr]int)}
}

func (s *handshakeSlots) acquire(ip netip.Addr) bool {
	s.Lock()
	defer s.Unlock()
	ip = ip.Unmap()
	if s.total >= s.limit || s.peers[ip] >= s.perIP {
		return false
	}
	s.total++
	s.peers[ip]++
	return true
}
func (s *handshakeSlots) release(ip netip.Addr) {
	s.Lock()
	ip = ip.Unmap()
	s.total--
	if s.peers[ip]--; s.peers[ip] == 0 {
		delete(s.peers, ip)
	}
	s.Unlock()
}

var handshakeLimit = min(1024, max(32, udpResources.max.node/16))
var nativeHandshakes = newHandshakeSlots(handshakeLimit)
var tunnelHandshakes = newHandshakeSlots(handshakeLimit)
var entryHandshakes = newHandshakeSlots(handshakeLimit)

func peerAddr(c net.Conn) netip.Addr {
	switch v := c.RemoteAddr().(type) {
	case *net.TCPAddr:
		return v.AddrPort().Addr().Unmap()
	case *net.UDPAddr:
		return v.AddrPort().Addr().Unmap()
	default:
		p, _ := netip.ParseAddrPort(v.String())
		return p.Addr().Unmap()
	}
}

// 描述符或内核缓冲暂时耗尽时，保留原监听并退避。永久错误仍交给重绑逻辑。
func retryListen(err error, delay *time.Duration) bool {
	if errors.Is(err, net.ErrClosed) {
		return false
	}
	var e net.Error
	if !(errors.As(err, &e) && e.Temporary()) && !errors.Is(err, syscall.EMFILE) &&
		!errors.Is(err, syscall.ENFILE) && !errors.Is(err, syscall.ENOBUFS) &&
		!errors.Is(err, syscall.ENOMEM) && !errors.Is(err, syscall.ECONNABORTED) {
		return false
	}
	*delay = min(time.Second, max(5*time.Millisecond, 2*(*delay)))
	time.Sleep(*delay)
	return true
}
