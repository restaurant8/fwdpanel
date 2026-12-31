package main

import (
	"encoding/binary"
	"io"
	"log"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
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
		go func() {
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
		buf := make([]byte, udpMaxSize)
		for {
			var n int
			var err error
			if framed {
				n, err = readFrame(up, buf)
			} else {
				n, err = up.Read(buf)
			}
			if err != nil {
				return
			}
			idle.touch()
			for _, lim := range lims {
				lim.down.wait(n)
			}
			if _, err := pc.WriteTo(buf[:n], client); err != nil {
				return
			}
			addTraffic(l.id, int64(n))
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
		if len(pp) > 0 && len(pp)+size > 65507 {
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
		tun.Close()
		<-done
		udpConns.Add(-1)
	}()
	go func() {
		defer close(done)
		defer tun.Close()
		defer up.Close()
		buf := make([]byte, udpMaxSize+2)
		for {
			n, err := up.Read(buf[2:])
			if err != nil {
				return
			}
			idle.touch()
			err = sendPacket(tun, buf[:2+n], framed)
			if err != nil {
				return
			}
			addTraffic(rule, int64(n))
		}
	}()
	buf := make([]byte, udpMaxSize)
	for {
		var n int
		var err error
		if framed {
			n, err = readFrame(tun, buf)
		} else {
			n, err = tun.Read(buf)
		}
		if err != nil {
			return
		}
		idle.touch()
		if _, err := up.Write(buf[:n]); err != nil {
			return
		}
		addTraffic(rule, int64(n))
	}
}
