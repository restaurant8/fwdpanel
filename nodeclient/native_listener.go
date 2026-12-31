package main

import (
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/dtls/v3/pkg/protocol"
	"github.com/pion/dtls/v3/pkg/protocol/handshake"
	"github.com/pion/dtls/v3/pkg/protocol/recordlayer"
	"github.com/pion/transport/v5/deadline"
	"github.com/pion/transport/v5/packetio"
)

// Pion 的默认 PacketListener 在 Accept 前即为每个来源创建可增长的队列。
// 本层只分发 UDP 包，先做有界准入。DTLS 协商、Cookie、鉴权和加解密仍全部由 Pion 完成。
type nativeListener struct {
	socket  *net.UDPConn
	mu      sync.Mutex
	peers   map[netip.AddrPort]*nativePeer
	pending chan *nativePeer
	done    chan struct{}
	closing bool
}

type nativePeer struct {
	parent             *nativeListener
	addr               netip.AddrPort
	remote             *net.UDPAddr
	queue              *packetio.Buffer
	writeDeadline      *deadline.Deadline
	closed             atomic.Bool
	accepted, verified bool // 受 parent.mu 保护
}

func listenNative(addr *net.UDPAddr) (*nativeListener, error) {
	sock, err := net.ListenUDP("udp", addr)
	if err != nil {
		return nil, err
	}
	l := &nativeListener{socket: sock, peers: make(map[netip.AddrPort]*nativePeer), pending: make(chan *nativePeer, min(handshakeLimit, 128)), done: make(chan struct{})}
	go l.read()
	return l, nil
}

func (l *nativeListener) read() {
	var buf [8193]byte // 与原 DTLS 记录上限一致，多看一个字节避免截断。
	var delay time.Duration
	for {
		n, from, err := l.socket.ReadFromUDPAddrPort(buf[:])
		if err != nil {
			if retryListen(err, &delay) {
				continue
			}
			l.shutdown(true)
			return
		}
		delay = 0
		if n >= len(buf) {
			continue
		}
		l.dispatch(from, buf[:n])
	}
}

func dtlsStart(data []byte) bool {
	var rec recordlayer.Header
	var hello handshake.Header
	if rec.Unmarshal(data) != nil || rec.ContentType != protocol.ContentTypeHandshake || rec.Epoch != 0 {
		return false
	}
	records, err := recordlayer.UnpackDatagram(data)
	return err == nil && len(records) > 0 &&
		hello.Unmarshal(records[0][recordlayer.FixedHeaderSize:]) == nil && hello.Type == handshake.TypeClientHello &&
		hello.FragmentLength > 0 && hello.FragmentLength <= uint32(len(records[0])-recordlayer.FixedHeaderSize-handshake.HeaderLength) && hello.Length <= 65535 && hello.FragmentOffset+hello.FragmentLength <= hello.Length
}

func (l *nativeListener) dispatch(addr netip.AddrPort, data []byte) {
	l.mu.Lock()
	p := l.peers[addr]
	if p == nil {
		if l.closing || len(l.pending) >= cap(l.pending) || !dtlsStart(data) || !nativeHandshakes.acquire(addr.Addr()) {
			l.mu.Unlock()
			return
		}
		q := packetio.NewBuffer()
		q.SetLimitCount(16)
		q.SetLimitSize(32 << 10)
		p = &nativePeer{parent: l, addr: addr, remote: net.UDPAddrFromAddrPort(addr), queue: q, writeDeadline: deadline.New()}
		l.peers[addr] = p
		l.pending <- p
	}
	l.mu.Unlock()
	// 满时只丢当前包，不阻塞共享读循环。
	_, _ = p.queue.Write(data, nil)
}

func (l *nativeListener) Accept() (net.PacketConn, net.Addr, error) {
	select {
	case p := <-l.pending:
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.closing {
			return nil, nil, net.ErrClosed
		}
		p.accepted = true
		return p, p.remote, nil
	case <-l.done:
		return nil, nil, net.ErrClosed
	}
}

func (l *nativeListener) authenticated(remote net.Addr) bool {
	a, ok := remote.(*net.UDPAddr)
	if !ok {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	p := l.peers[a.AddrPort()]
	if p == nil || p.remote != a || !p.accepted || p.verified || l.closing {
		return false
	}
	p.verified = true
	nativeHandshakes.release(p.addr.Addr())
	p.queue.SetLimitCount(128)
	p.queue.SetLimitSize(128 << 10)
	return true
}

func (l *nativeListener) Addr() net.Addr { return l.socket.LocalAddr() }
func (l *nativeListener) Close() error   { l.shutdown(false); return nil }

// 正常换监听时已建立且仍获授权的会话可以排空。底层读取永久失败时主动唤醒全部读写。
func (l *nativeListener) shutdown(failed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closing {
		l.closing = true
		close(l.done)
	}
	for _, p := range l.peers {
		if failed || !p.verified {
			p.closeLocked()
		}
	}
	for {
		select {
		case <-l.pending:
		default:
			if len(l.peers) == 0 {
				l.socket.Close()
			}
			return
		}
	}
}

func (p *nativePeer) closeLocked() {
	if p.closed.Swap(true) {
		return
	}
	if !p.verified {
		nativeHandshakes.release(p.addr.Addr())
	}
	delete(p.parent.peers, p.addr)
	p.queue.Close()
}
func (p *nativePeer) Close() error {
	l := p.parent
	l.mu.Lock()
	p.closeLocked()
	if l.closing && len(l.peers) == 0 {
		l.socket.Close()
	}
	l.mu.Unlock()
	return nil
}
func (p *nativePeer) ReadFrom(buf []byte) (int, net.Addr, error) {
	n, _, err := p.queue.Read(buf, nil)
	if p.closed.Load() {
		return 0, nil, net.ErrClosed
	}
	return n, p.remote, err
}
func (p *nativePeer) WriteTo(buf []byte, _ net.Addr) (int, error) {
	if p.closed.Load() {
		return 0, net.ErrClosed
	}
	if p.writeDeadline.Err() != nil {
		return 0, os.ErrDeadlineExceeded
	}
	// 各自会话只能回写到最初收到请求的对端。
	return p.parent.socket.WriteToUDPAddrPort(buf, p.addr)
}
func (p *nativePeer) LocalAddr() net.Addr                { return p.parent.Addr() }
func (p *nativePeer) SetReadDeadline(t time.Time) error  { return p.queue.SetReadDeadline(t) }
func (p *nativePeer) SetWriteDeadline(t time.Time) error { p.writeDeadline.Set(t); return nil }
func (p *nativePeer) SetDeadline(t time.Time) error {
	p.SetWriteDeadline(t)
	return p.SetReadDeadline(t)
}
