package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const dialTimeout = 8 * time.Second

var errLineTooLong = errors.New("握手数据过长")

// readLine 逐字节读到换行为止，不会多读后面的业务数据。
func readLine(c io.Reader, max int) (string, error) {
	buf := make([]byte, 0, 128)
	one := make([]byte, 1)
	for len(buf) < max {
		if _, err := io.ReadFull(c, one); err != nil {
			return "", err
		}
		if one[0] == '\n' {
			return string(buf), nil
		}
		buf = append(buf, one[0])
	}
	return "", errLineTooLong
}

type closeWriter interface{ CloseWrite() error }

func startSession(counter *atomic.Int64) {
	admissionMu.Lock()
	counter.Add(1)
	admissionMu.Unlock()
}

// relay 在两条连接之间双向转发并统计流量，直到两个方向都结束。
// client -> up 算上行，lims 里的限速器按方向分别生效。
func relay(client, up net.Conn, rule uint, lims []*limPair) {
	relayCounted(client, up, rule, lims, &tcpConns)
}

// 读握手行时一次读取多个字节。若同一次读还收到了 payload，保留读取器交给下游。
// 1024 字节含换行，和原有服务端报文上限一致。
var headerReaders = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, 1024) }}

func readTunnelHeader(c net.Conn) (string, net.Conn, error) {
	r := headerReaders.Get().(*bufio.Reader)
	r.Reset(c)
	raw, err := r.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		err = errLineTooLong
	}
	var line string
	if err == nil {
		line = string(raw[:len(raw)-1])
		if r.Buffered() > 0 {
			return line, &peekConn{c, r}, nil
		}
	}
	r.Reset(nil)
	headerReaders.Put(r)
	return line, c, err
}

// 成功响应恒为三个字节。只取到换行，后续同包的服务端首帧仍由业务读取。
func readTunnelReply(c net.Conn, max int) (string, error) {
	var first [3]byte
	if _, err := io.ReadFull(c, first[:]); err != nil {
		return "", err
	}
	if first == [3]byte{'O', 'K', '\n'} {
		return "OK", nil
	}
	if bytes.IndexByte(first[:], '\n') >= 0 {
		return "", errors.New("隧道回复无效")
	}
	// 非 OK 的回复会结束本次连接，可以成块读取错误行。仍限制读取总长度。
	limit := &io.LimitedReader{R: c, N: int64(max - len(first))}
	r := headerReaders.Get().(*bufio.Reader)
	r.Reset(limit)
	rest, err := r.ReadString('\n')
	r.Reset(nil)
	headerReaders.Put(r)
	if err != nil {
		if limit.N <= 0 {
			return "", errLineTooLong
		}
		return "", err
	}
	return string(first[:]) + rest[:len(rest)-1], nil
}

var (
	relaySmallBuffers = sync.Pool{New: func() any { return new([4 << 10]byte) }}
	relayBuffers      = sync.Pool{New: func() any { return new([32 << 10]byte) }}
)

// 正常 EOF 只关闭写方向，以便请求发完后还能接收完整响应。
// 写失败、重置等硬错误必须唤醒另一侧，包括 Close 仅为半关闭的复用流。
func relayPipe(dst, src net.Conn, rule uint, lims []*limPair, up bool) {
	// 上下行独立按需扩容，空闲和小报文方向无需一直占用大缓冲。
	pool := &relaySmallBuffers
	storage := pool.Get()
	defer func() { pool.Put(storage) }()
	buf := storage.(*[4 << 10]byte)[:]
	for {
		n, err := src.Read(buf)
		if n > 0 {
			for _, l := range lims {
				l.dir(up).wait(n)
			}
			wrote, writeErr := dst.Write(buf[:n])
			if wrote > 0 {
				addTraffic(rule, int64(wrote))
			}
			if writeErr != nil || wrote != n {
				break
			}
		}
		if err == io.EOF {
			if cw, ok := dst.(closeWriter); ok {
				if cw.CloseWrite() == nil {
					return
				}
			} else if dst.Close() == nil {
				return
			}
			break
		}
		if err != nil {
			break
		}
		if n == len(buf) && pool == &relaySmallBuffers {
			pool.Put(storage)
			pool = &relayBuffers
			storage = pool.Get()
			buf = storage.(*[32 << 10]byte)[:]
		}
	}
	dst.SetReadDeadline(time.Now())
	src.Close()
	dst.Close()
}

// 链式出口中间一跳转交 UDP 流量时使用 UDP 计数。
func relayCounted(client, up net.Conn, rule uint, lims []*limPair, counter *atomic.Int64) {
	startSession(counter)
	defer counter.Add(-1)
	var wg sync.WaitGroup
	wg.Go(func() { relayPipe(up, client, rule, lims, true) })
	relayPipe(client, up, rule, lims, false)
	wg.Wait()
	client.Close()
	up.Close()
}
