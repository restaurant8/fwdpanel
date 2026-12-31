package main

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"sync"
	"testing"
	"time"
)

// 单路径 UDP 回环代理。只按外层记录类型和顺序做受控丢包，无法读取密文内容。
// 每个样本使用独立的源端口，使出口确实建立新的 DTLS 会话。
type dtlsImpairment struct {
	name                                        string
	dropHello, dropServer, dropSetup, dropReply int
	lateReply, lateSetup                        time.Duration
}

func dtlsLossPath(remote string, scenario dtlsImpairment) (string, func(), error) {
	peer, err := netip.ParseAddrPort(remote)
	if err != nil {
		return "", nil, err
	}
	path, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return "", nil, err
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		var client netip.AddrPort
		var buf [8192]byte
		delays := [...]time.Duration{10, 19, 13, 16, 11, 17, 15, 12}
		for i := 0; ; i++ {
			n, addr, err := path.ReadFromUDPAddrPort(buf[:])
			if err != nil {
				return
			}
			if n == 0 {
				continue
			}
			down := addr == peer
			dst := peer
			if down {
				dst = client
			} else {
				client = addr
			}
			delay := delays[i%len(delays)] * time.Millisecond
			var drop *int
			switch buf[0] {
			case 22: // DTLS handshake
				drop = &scenario.dropHello
				if down {
					drop = &scenario.dropServer
				}
			case 23: // 第一个应用记录为会话建立请求或确认
				drop = &scenario.dropSetup
				if !down && scenario.lateSetup > 0 {
					delay = scenario.lateSetup
					scenario.lateSetup = 0
				}
				if down {
					drop = &scenario.dropReply
					if scenario.lateReply > 0 {
						delay = scenario.lateReply
						scenario.lateReply = 0
					}
				}
			default:
				if buf[0] == 21 { // close_notify 直接送达。
					path.WriteToUDPAddrPort(buf[:n], dst)
					continue
				}
			}
			if drop != nil && *drop > 0 {
				*drop--
				continue
			}
			msg := bytes.Clone(buf[:n])
			wg.Go(func() {
				time.Sleep(delay)
				path.WriteToUDPAddrPort(msg, dst)
			})
		}
	})
	return path.LocalAddr().String(), func() { path.Close(); wg.Wait() }, nil
}

// 保持代理端口可用直到出口收到 close_notify 并退出转发。
// 若客户端关闭后立即关闭代理，最后一个控制报文可能仍在本机内核队列中。
func waitUDPDrain(t *testing.T) {
	t.Helper()
	until := time.Now().Add(2 * time.Second)
	for udpConns.Load() != 0 {
		if time.Now().After(until) {
			t.Errorf("DTLS relay not drained: %d", udpConns.Load())
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func measuredDTLSSetup(path, key, target string) (time.Duration, error) {
	start := time.Now()
	raw, err := openDatagram(path, key, start.Add(dialTimeout))
	if err != nil {
		return time.Since(start), err
	}
	defer raw.Close()
	c, err := requestDatagram(raw, tunnelHello{Rule: 1, Target: target, Net: "udp"})
	if err != nil {
		return time.Since(start), err
	}
	c.SetDeadline(time.Now().Add(2 * time.Second))
	ping := []byte("application-ping")
	var reply [2048]byte
	if _, err := c.Write(ping); err != nil {
		return time.Since(start), err
	}
	n, err := c.Read(reply[:])
	if err == nil && !bytes.Equal(reply[:n], ping) {
		err = fmt.Errorf("unexpected datagram of %d bytes", n)
	}
	return time.Since(start), err
}

// 可选的固定丢包对照。每次记录从发起 DTLS 握手到收到第一个业务回包的总时长。
func TestDTLSLossProfile(t *testing.T) {
	if os.Getenv("FWDPANEL_TEST_DTLS") != "1" {
		t.Skip("set FWDPANEL_TEST_DTLS=1 to measure DTLS setup under loss")
	}
	const key = "local-dtls"
	for _, scenario := range []dtlsImpairment{
		{name: "jitter"},
		{name: "drop-client-hello", dropHello: 1},
		{name: "drop-server-hello", dropServer: 1},
		{name: "drop-two-client-hellos", dropHello: 2},
		{name: "drop-request", dropSetup: 1},
		{name: "drop-reply", dropReply: 1},
		{name: "drop-request-and-reply", dropSetup: 1, dropReply: 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			const count = 12
			target, packets := countedDatagramEcho(t)
			e := localEgress(t, "direct", key, []string{target}, true)
			addr := e.udp.Addr().String()
			var paths [count]string
			// 预先绑定全部代理端口，保留到该组结束，避免复用前一会话的源端口。
			for i := range count {
				path, closePath, err := dtlsLossPath(addr, scenario)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(closePath)
				paths[i] = path
			}
			var rows [count]time.Duration
			var errors [count]error
			var workers sync.WaitGroup
			before := packets.Load()
			for i := range count {
				workers.Go(func() { rows[i], errors[i] = measuredDTLSSetup(paths[i], key, target) })
			}
			workers.Wait()
			waitUDPDrain(t)
			delivered := packets.Load() - before
			var failed int
			var first error
			for _, err := range errors {
				if err != nil {
					failed++
					if first == nil {
						first = err
					}
				}
			}
			slices.Sort(rows[:])
			t.Logf("scenario=%s ok=%d/%d delivered=%d p50=%v p95=%v firstErr=%v", scenario.name, count-failed, count, delivered, rows[count/2-1], rows[count-1], first)
			if failed != 0 || delivered != count {
				t.Error("failed or repeated datagrams")
			}
		})
	}
}
