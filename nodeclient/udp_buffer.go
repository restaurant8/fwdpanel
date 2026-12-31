package main

import (
	"net"
	"sync"
	"syscall"
)

// 只在描述符可读时借用整包缓冲。遇到 EAGAIN 先归还，再由 Go netpoll 等待。
// 前两个字节留给流式隧道长度。一个 reader 仅属于一个转发协程。
type datagramBuffer [udpMaxSize + 2]byte

var datagramBuffers = sync.Pool{New: func() any { return new(datagramBuffer) }}

type socketReader struct {
	raw  syscall.RawConn
	read func(uintptr) bool
	buf  *datagramBuffer
	n    int
	err  error
}

func newSocketReader(c *net.UDPConn) *socketReader {
	raw, err := c.SyscallConn()
	if err != nil {
		return nil
	}
	r := &socketReader{raw: raw}
	r.read = r.receive
	return r
}

func (r *socketReader) release() {
	if r.buf != nil {
		datagramBuffers.Put(r.buf)
		r.buf = nil
	}
}
func (r *socketReader) receive(fd uintptr) bool {
	if r.buf == nil {
		r.buf = datagramBuffers.Get().(*datagramBuffer)
	}
	for {
		r.n, r.err = syscall.Read(int(fd), r.buf[2:])
		if r.err != syscall.EINTR {
			break
		}
	}
	if r.err == syscall.EAGAIN || r.err == syscall.EWOULDBLOCK {
		r.release()
		return false
	}
	return true
}

func (r *socketReader) next() ([]byte, error) {
	if err := r.raw.Read(r.read); err != nil {
		return nil, err
	}
	if r.err != nil {
		return nil, r.err
	}
	return r.buf[2 : r.n+2], nil
}
