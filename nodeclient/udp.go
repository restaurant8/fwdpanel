package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	udpIdle    = 90 * time.Second // 一个 UDP 会话多久没有数据就回收
	udpMaxSize = 65535
)

// UDP 包经隧道（字节流）传输时，每个包前面加 2 字节大端长度。
func writeFrame(w io.Writer, p []byte) error {
	buf := make([]byte, 2+len(p))
	copy(buf[2:], p)
	return sendPacket(w, buf, true)
}

func readFrame(r io.Reader, buf []byte) (int, error) {
	// 长流直接复用接收缓冲区，避免每帧单独分配头部。
	hdr := buf
	if len(hdr) < 2 {
		hdr = make([]byte, 2)
	}
	if _, err := io.ReadFull(r, hdr[:2]); err != nil {
		return 0, err
	}
	n := int(binary.BigEndian.Uint16(hdr[:2]))
	if n > len(buf) {
		return 0, io.ErrShortBuffer
	}
	_, err := io.ReadFull(r, buf[:n])
	return n, err
}

// 流式隧道一次读取已经到达的多帧，不等后续帧。小包直接借用读缓冲，
// 首次遇到超出缓冲的帧才另配大包空间。原生数据报保持一次读一个包。
type udpReader struct {
	src      io.Reader
	stream   *bufio.Reader
	consumed int
	buf      []byte
}

func newUDPReader(src io.Reader, framed bool, limit int) udpReader {
	if framed {
		return udpReader{stream: bufio.NewReader(src)}
	}
	return udpReader{src: src, buf: make([]byte, limit)}
}

// 返回的切片只在下次读取前有效。调用方同步转发完成后再读下一包。
func (r *udpReader) next() ([]byte, error) {
	if r.stream == nil {
		n, err := r.src.Read(r.buf)
		return r.buf[:n], err
	}
	if r.consumed != 0 {
		r.stream.Discard(r.consumed) // 上次 Peek 成功，已在缓冲区内。
		r.consumed = 0
	}
	hdr, err := r.stream.Peek(2)
	if err != nil {
		if len(hdr) != 0 && err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	size := 2 + int(binary.BigEndian.Uint16(hdr))
	if size > r.stream.Size() {
		if r.buf == nil {
			r.buf = make([]byte, udpMaxSize)
		}
		n, err := readFrame(r.stream, r.buf)
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		return r.buf[:n], nil
	}
	b, err := r.stream.Peek(size)
	if err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	r.consumed = size
	return b[2:], nil
}

// b 的前两个字节是保留区，不属于负载。
func sendPacket(w io.Writer, b []byte, framed bool) error {
	if len(b) < 2 || len(b)-2 > udpMaxSize {
		return io.ErrShortBuffer
	}
	if framed {
		binary.BigEndian.PutUint16(b, uint16(len(b)-2))
	} else {
		b = b[2:]
	}
	n, err := w.Write(b)
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return err
}

// 单个数据报超出路径 MTU 或 DTLS 的转义上限时，丢弃该包并保留会话。
// 字节流可能已写入半帧，任何写错误都必须结束该流。
func dropOversizedUDP(err error, framed bool) bool {
	return !framed && (err == errUDPControlTooLarge || errors.Is(err, syscall.EMSGSIZE))
}

func (l *ruleListener) serveUDP(pc *net.UDPConn) {
	var mu sync.Mutex
	var queued atomic.Int64
	sessions := map[netip.AddrPort]*udpSession{}
	defer func() {
		// 智能绑定改变或套接字失效时，只回收这个监听上的会话和待发包。
		mu.Lock()
		left := sessions
		sessions = nil
		mu.Unlock()
		for _, s := range left {
			s.stop()
		}
	}()
	buf := make([]byte, udpMaxSize)
	for {
		n, addr, err := pc.ReadFromUDPAddrPort(buf)
		if err != nil {
			if l.in != nil {
				if p := l.in.pause.Load(); p != nil && errors.Is(err, os.ErrDeadlineExceeded) {
					p.stopped <- struct{}{}
					<-p.resume
					continue
				}
			}
			return
		}
		mu.Lock()
		s := sessions[addr]
		if s != nil {
			mu.Unlock()
			s.enqueue(buf[:n])
			continue
		}
		s = newUDPSession(&queued)
		if !s.enqueue(buf[:n]) {
			mu.Unlock()
			continue
		}
		sessions[addr] = s
		if l.in != nil {
			l.in.udpLive.Add(1)
		}
		go func() {
			if l.in != nil {
				defer l.in.udpLive.Add(-1)
			}
			l.runUDPSession(pc, net.UDPAddrFromAddrPort(addr), s)
			s.stop()
			mu.Lock()
			delete(sessions, addr)
			mu.Unlock()
		}()
		mu.Unlock()
	}
}

func (l *ruleListener) runUDPSession(pc net.PacketConn, client net.Addr, s *udpSession) {
	cfg := l.cfg.Load()
	ip, _, _ := net.SplitHostPort(client.String())
	release, ok := l.admit(cfg, ip)
	if !ok {
		return
	}
	defer release()

	// 连接上游。UDP 无法判断目标是否存活，直连时总是用策略给出的第一个目标。
	var up net.Conn
	var err error
	framed := false
	for _, target := range l.targetOrder(cfg, ip) {
		drop := l.reserveTarget(cfg, target)
		if cfg.Out != nil {
			up, framed, err = dialUDPGroup(cfg.Out, tunnelHello{Rule: cfg.ID, Target: target, Net: "udp"})
		} else {
			up, err = dialOut("udp", target, dialTimeout)
		}
		if err == nil {
			if drop != nil {
				defer drop()
			}
			break
		}
		if drop != nil {
			drop()
		}
	}
	if err != nil || up == nil {
		log.Printf("规则 #%d UDP 连接失败: %v", l.id, err)
		return
	}
	if !l.track(up) {
		return
	}
	defer l.untrack(up)
	if !s.attach(up) {
		up.Close()
		return
	}
	startSession(&udpConns)
	lims := l.lims(cfg)
	limit := udpMaxSize
	if !framed && cfg.Out != nil {
		limit = udpDTLSPayload
	}
	idle := watchDatagrams(udpIdle, up)
	defer idle.stop()

	// 等待两个方向都完成流量记账，避免节点切换时把仍在工作的会话计为空闲。
	done := make(chan struct{})
	defer func() {
		s.stop()
		<-done
		udpConns.Add(-1)
	}()
	go func() {
		defer close(done)
		defer s.stop()
		reader := newUDPReader(up, framed, limit)
		for {
			data, err := reader.next()
			if err != nil {
				return
			}
			idle.touch()
			for _, lim := range lims {
				lim.down.wait(len(data))
			}
			if n, err := pc.WriteTo(data, client); err != nil || n != len(data) {
				if dropOversizedUDP(err, false) {
					continue
				}
				return
			}
			addTraffic(l.id, int64(len(data)))
		}
	}()

	// Proxy Protocol v2 的 UDP 模式将真实客户端地址放在每个报文前。
	var pp []byte
	if cfg.SendPP == 3 {
		pp = udpProxyHeader(client.String(), pc.LocalAddr().String())
	}
	// 客户端 -> 上游
	for {
		pkt := s.dequeue()
		if pkt == nil {
			return
		}
		size := len(pkt.data) - udpHeadroom
		if len(pp)+size > limit || (len(pp) > 0 && len(pp)+size > 65507) {
			pkt.release()
			continue
		}
		idle.touch()
		for _, lim := range lims {
			lim.up.wait(size)
		}
		b := pkt.data[udpHeadroom-2-len(pp):]
		copy(b[2:], pp)
		err = sendPacket(up, b, framed)
		pkt.release()
		if err != nil {
			if dropOversizedUDP(err, framed) {
				continue
			}
			return
		}
		addTraffic(l.id, int64(size))
	}
}

// relayUDP 在出口转发数据报，只有流式传输才需要长度前缀。
func relayUDP(tun net.Conn, up net.Conn, rule uint, framed bool) {
	relayUDPWithIdle(tun, up, rule, framed, udpIdle)
}

func relayUDPWithIdle(tun net.Conn, up net.Conn, rule uint, framed bool, interval time.Duration) {
	idle := watchDatagrams(interval, tun, up)
	defer idle.stop()
	startSession(&udpConns)
	done := make(chan struct{})
	defer func() {
		up.Close()
		closeUDPTransport(tun)
		<-done
		udpConns.Add(-1)
	}()
	go func() {
		defer close(done)
		defer closeUDPTransport(tun)
		defer up.Close()
		// 多读一个字节用于识别超出 DTLS 上限的回包，禁止把截断的前缀发给客户端。
		size := udpMaxSize
		if !framed {
			size = udpDTLSPayload + 1
		}
		buf := make([]byte, size+2)
		for {
			n, err := up.Read(buf[2:])
			if err != nil {
				return
			}
			if !framed && n > udpDTLSPayload {
				continue
			}
			idle.touch()
			err = sendPacket(tun, buf[:2+n], framed)
			if err != nil {
				if dropOversizedUDP(err, framed) {
					continue
				}
				return
			}
			addTraffic(rule, int64(n))
		}
	}()
	reader := newUDPReader(tun, framed, udpDTLSPayload)
	for {
		data, err := reader.next()
		if err != nil {
			return
		}
		idle.touch()
		if n, err := up.Write(data); err != nil || n != len(data) {
			if dropOversizedUDP(err, false) {
				continue
			}
			return
		}
		addTraffic(rule, int64(len(data)))
	}
}
