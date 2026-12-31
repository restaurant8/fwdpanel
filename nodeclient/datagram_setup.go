package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"time"

	"github.com/pion/dtls/v3"
)

// 两端均通过 DTLS ALPN 确认新版后，才允许在同一会话里重发建连请求。
// 老端没有 ALPN，必须维持原有 JSON + 单次 OK，避免重复请求进入业务层。
const (
	udpSetupALPN     = "fwdpanel-udp/2"
	udpSetupInterval = 300 * time.Millisecond
	udpSetupAttempts = 5 // 0、300、900、2100、4500 ms，仍受原 8 秒总超时约束
	udpSetupPrefix   = "\x00FWP\x02"
	udpSetupStart    = udpSetupPrefix + "S"
	udpSetupOK       = udpSetupPrefix + "K"
	udpSetupEscape   = 'E'
	udpSetupData     = udpSetupPrefix + "E"
	udpSetupLimit    = 1024
	udpControlLimit  = udpSetupLimit + len(udpSetupStart)
	// Pion DTLS v3.1.16 的入站上限是 8192，扣除 DTLS 1.2 记录头和当前 GCM 套件开销。
	udpDTLSPayload = 8192 - 13 - 8 - 16
)

func negotiatedUDPSetup(c net.Conn) (bool, error) {
	d, ok := c.(*dtls.Conn)
	if !ok {
		return false, nil
	}
	state, ok := d.ConnectionState()
	if !ok || (state.NegotiatedProtocol != "" && state.NegotiatedProtocol != udpSetupALPN) {
		return false, errors.New("无效的 UDP 会话协议")
	}
	return state.NegotiatedProtocol == udpSetupALPN, nil
}

func sendDatagramSetup(c net.Conn, body []byte, retry bool) error {
	deadline := time.Now().Add(dialTimeout)
	if err := c.SetDeadline(deadline); err != nil {
		return err
	}
	ack := "OK"
	attempts := 1
	if retry {
		ack, attempts = udpSetupOK, udpSetupAttempts
	}
	var reply [16]byte
	for i := 0; ; i++ {
		if n, err := c.Write(body); err != nil {
			return err
		} else if n != len(body) {
			return io.ErrShortWrite
		}
		until := deadline
		if next := time.Now().Add(udpSetupInterval << i); i+1 < attempts && next.Before(deadline) {
			until = next
		}
		if err := c.SetReadDeadline(until); err != nil {
			return err
		}
		n, err := c.Read(reply[:])
		if err != nil {
			var timeout net.Error
			if until.Before(deadline) && time.Now().Before(deadline) && errors.As(err, &timeout) && timeout.Timeout() {
				continue
			}
			return err
		}
		switch string(reply[:n]) {
		case ack:
			return c.SetDeadline(time.Time{})
		case "ERR", "DENY":
			return fmt.Errorf("%w: %s", errDatagramTarget, reply[:n])
		default:
			return errors.New("无效的 UDP 隧道回复")
		}
	}
}

// 每条 DTLS 连接只允许一个已授权的目标。重复/迟到的原请求只能触发补发确认，
// 不会重新解析目标、重复拨号、记账或作为业务报文转发。客户端同样滤除迟到的确认。
// 普通报文原样透传。只转义可能被解释为控制帧或已转义数据的报文。
type datagramSession struct {
	net.Conn
	request []byte // 仅出口保存已校验的原始请求
	replies atomic.Uint32
}

// 控制帧最多 udpControlLimit 字节。大于此长度时，每多一个字节就必须多
// 匹配一个转义字节，才可能来自前一长度的编码。避免普通大包额外增加字节。
func reservedUDPFrame(p []byte) bool {
	if !bytes.HasPrefix(p, []byte(udpSetupPrefix)) {
		return false
	}
	for i := 0; i < len(p)-udpControlLimit; i++ {
		if p[len(udpSetupPrefix)+i] != udpSetupEscape {
			return false
		}
	}
	return true
}

var errUDPControlTooLarge = errors.New("UDP 控制前缀转义后超出 DTLS 报文上限")

func (s *datagramSession) Write(p []byte) (int, error) {
	if !reservedUDPFrame(p) {
		return s.Conn.Write(p)
	}
	// 极限长报文若连同整条转义序列也完全相同，不能再插入字节。
	if len(p) >= udpDTLSPayload {
		return 0, errUDPControlTooLarge
	}
	packet := make([]byte, len(p)+1)
	copy(packet, udpSetupData)
	copy(packet[len(udpSetupData):], p[len(udpSetupPrefix):])
	if n, err := s.Conn.Write(packet); err != nil {
		return 0, err
	} else if n != len(packet) {
		return 0, io.ErrShortWrite
	}
	return len(p), nil
}

func (s *datagramSession) Read(p []byte) (int, error) {
	// 中继使用 udpMaxSize 的缓冲，直接复用。短缓冲也需容纳控制报文和转义字节。
	packet := p
	if len(p) < udpDTLSPayload {
		packet = make([]byte, max(udpControlLimit, len(p)+1))
	}
	for {
		n, err := s.Conn.Read(packet)
		if err != nil {
			return 0, err
		}
		b := packet[:n]
		if reservedUDPFrame(b) {
			switch {
			case bytes.HasPrefix(b, []byte(udpSetupData)):
				copy(b[len(udpSetupPrefix):], b[len(udpSetupData):])
				b = b[:n-1]
			case s.request != nil && bytes.Equal(b, s.request):
				if s.replies.Add(1) < udpSetupAttempts {
					if _, err := s.Conn.Write([]byte(udpSetupOK)); err != nil {
						return 0, err
					}
				}
				continue
			case s.request == nil && string(b) == udpSetupOK:
				continue
			default:
				return 0, errors.New("无效的 UDP 会话控制报文")
			}
		}
		if len(b) > len(p) {
			return 0, io.ErrShortBuffer
		}
		return copy(p, b), nil
	}
}
