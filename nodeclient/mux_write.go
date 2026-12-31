package main

import (
	"encoding/binary"
	"io"
	"net"
)

// yamux v0 的单个发送协程先写 12 字节帧头，紧接着写完整 DATA 载荷。
// 只在该协程内合并同一帧的两次写，减少小 TLS 记录和 WebSocket 消息。
// 控制帧和空 DATA 必须立即发出。不等待下一帧，也不改变帧的内容或顺序。
const (
	muxHeaderSize = 12
	muxBatchSize  = 32 << 10
)

type muxWriter struct {
	net.Conn
	header      [muxHeaderSize]byte
	body        uint32
	batch       []byte
	passthrough bool
}

func (w *muxWriter) writeAll(p []byte) (int, error) {
	n, err := w.Conn.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

func (w *muxWriter) Write(p []byte) (int, error) {
	if w.passthrough || len(p) == 0 {
		return w.writeAll(p)
	}
	if w.body > 0 {
		size := w.body
		w.body = 0
		if uint64(len(p)) != uint64(size) {
			// 库变更或拆写时退回普通写入。已接受的帧头仍须先交付。
			w.passthrough = true
			if size <= muxBatchSize {
				if _, err := w.writeAll(w.header[:]); err != nil {
					return 0, err
				}
			}
			return w.writeAll(p)
		}
		if size > muxBatchSize {
			return w.writeAll(p)
		}
		need := muxHeaderSize + len(p)
		if cap(w.batch) < need {
			w.batch = make([]byte, max(1024, need))
		}
		copy(w.batch, w.header[:])
		copy(w.batch[muxHeaderSize:], p)
		n, err := w.writeAll(w.batch[:need])
		return max(0, n-muxHeaderSize), err
	}
	if len(p) != muxHeaderSize || p[0] != 0 || p[1] > 3 {
		w.passthrough = true
		return w.writeAll(p)
	}
	if p[1] == 0 {
		w.body = binary.BigEndian.Uint32(p[8:])
		if w.body > 0 && w.body <= muxBatchSize {
			copy(w.header[:], p)
			return len(p), nil
		}
	}
	return w.writeAll(p)
}
