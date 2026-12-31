package main

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
)

// 建连时只能先接收 UDP 包。给首批小包更多余量，恢复转发后沿用原排队上限，
// 避免限速或上游堵塞时长期积压。两层字节预算均按缓冲区容量计，含帧头预留区。
const (
	udpSetupPackets  = 512
	udpActivePackets = 128
	udpSessionBytes  = 512 << 10
	udpSocketBytes   = 32 << 20
	udpHeadroom      = 2 + 52 // 流式帧头和最长的 IPv6 Proxy Protocol v2 地址头
	udpSmall         = udpHeadroom + 256
	udpMTU           = udpHeadroom + 1536
)

type queuedPacket struct {
	data []byte
	next *queuedPacket
}

var (
	smallPackets = sync.Pool{New: func() any { return &queuedPacket{data: make([]byte, udpSmall)} }}
	mtuPackets   = sync.Pool{New: func() any { return &queuedPacket{data: make([]byte, udpMTU)} }}
)

func packetCapacity(n int) int {
	n += udpHeadroom
	switch {
	case n <= udpSmall:
		return udpSmall
	case n <= udpMTU:
		return udpMTU
	default:
		return n
	}
}

func queuePacket(p []byte) *queuedPacket {
	var pkt *queuedPacket
	switch capacity := packetCapacity(len(p)); capacity {
	case udpSmall:
		pkt = smallPackets.Get().(*queuedPacket)
	case udpMTU:
		pkt = mtuPackets.Get().(*queuedPacket)
	default:
		pkt = &queuedPacket{data: make([]byte, capacity)}
	}
	pkt.data = pkt.data[:udpHeadroom+len(p)]
	copy(pkt.data[udpHeadroom:], p)
	return pkt
}

func (p *queuedPacket) release() {
	p.next = nil
	switch cap(p.data) {
	case udpSmall:
		smallPackets.Put(p)
	case udpMTU:
		mtuPackets.Put(p)
	}
}

// 每个源地址一个 FIFO。直接串联缓冲区，空闲会话不预留 512 个指针。
// 入口套接字是唯一生产者，写向上游的协程是唯一消费者。
type udpSession struct {
	mu           sync.Mutex
	head, tail   *queuedPacket
	count, bytes int
	socketBytes  *atomic.Int64
	ready        sync.Cond
	up           net.Conn
	closed       bool
	ctx          context.Context
	cancel       context.CancelFunc
}

func newUDPSession(total *atomic.Int64) *udpSession {
	s := &udpSession{socketBytes: total}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.ready.L = &s.mu
	return s
}

// 满载时只丢新包，不阻塞其他客户端，不覆盖尚未发送的数据。只有本套接字
// 的读循环会增加 socketBytes，其他会话的出队或清理只会减小它。
func (s *udpSession) enqueue(data []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := packetCapacity(len(data))
	if s.closed || s.count >= udpSetupPackets || (s.up != nil && s.count >= udpActivePackets) ||
		s.bytes+n > udpSessionBytes || s.socketBytes.Load()+int64(n) > udpSocketBytes || !udpResources.reserve(int64(n)) {
		return false
	}
	p := queuePacket(data)
	s.bytes += n
	s.count++
	s.socketBytes.Add(int64(n))
	if s.tail != nil {
		s.tail.next = p
	} else {
		s.head = p
		s.ready.Signal()
	}
	s.tail = p
	return true
}

func (s *udpSession) dequeue() *queuedPacket {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.head == nil && !s.closed {
		s.ready.Wait()
	}
	if s.closed {
		return nil
	}
	p := s.head
	s.head = p.next
	p.next = nil
	if s.head == nil {
		s.tail = nil
	}
	s.count--
	s.bytes -= cap(p.data)
	s.socketBytes.Add(-int64(cap(p.data)))
	udpResources.pending.Add(-int64(cap(p.data)))
	return p
}

// 绑定地址发生变化时，旧套接字可能先于隧道握手关闭。
func (s *udpSession) attach(up net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.up = up
	return true
}

func (s *udpSession) stop() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.cancel()
	s.ready.Signal()
	pending, up := s.head, s.up
	s.head, s.tail, s.up = nil, nil, nil
	s.socketBytes.Add(-int64(s.bytes))
	udpResources.pending.Add(-int64(s.bytes))
	s.count, s.bytes = 0, 0
	s.mu.Unlock()
	for pending != nil {
		next := pending.next
		pending.release()
		pending = next
	}
	if up != nil {
		closeUDPTransport(up)
	}
}
