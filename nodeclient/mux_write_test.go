package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
)

type writeLog struct {
	net.Conn
	Buffer bytes.Buffer
	sizes  []int
	short  int
}

func (w *writeLog) Write(p []byte) (int, error) {
	w.sizes = append(w.sizes, len(p))
	if w.short > 0 && w.short < len(p) {
		p = p[:w.short]
	}
	return w.Buffer.Write(p)
}
func muxTestHeader(t byte, size int) []byte {
	b := make([]byte, 12)
	b[1] = t
	binary.BigEndian.PutUint32(b[4:], 1)
	binary.BigEndian.PutUint32(b[8:], uint32(size))
	return b
}
func TestMuxWriterBoundaries(t *testing.T) {
	log := new(writeLog)
	w := &muxWriter{Conn: log}
	var want bytes.Buffer
	send := func(p []byte, immediate bool) {
		t.Helper()
		want.Write(p)
		n := len(log.sizes)
		if wrote, err := w.Write(p); err != nil || wrote != len(p) {
			t.Fatalf("write %d: %v", wrote, err)
		}
		if immediate != (n != len(log.sizes)) {
			t.Fatal("frame not flushed as expected")
		}
		if immediate && !bytes.Equal(want.Bytes(), log.Buffer.Bytes()) {
			t.Fatal("frame contents changed")
		}
	}
	for _, kind := range []byte{1, 2, 3} {
		send(muxTestHeader(kind, 32), true)
	}
	send(muxTestHeader(0, 0), true)
	for _, size := range []int{3, 12, muxBatchSize, muxBatchSize + 1, 16} {
		header := muxTestHeader(0, size)
		send(header, size > muxBatchSize)
		clear(header)
		payload := bytes.Repeat([]byte{42}, size)
		if size == 12 {
			payload = muxTestHeader(0, 8)
		}
		send(payload, true)
	}
	if w.passthrough || cap(w.batch) > muxBatchSize+muxHeaderSize {
		t.Fatal("unexpected buffer state")
	}
	send(muxTestHeader(0, 16), false)
	send([]byte("abcd"), true)
	send([]byte("efghijklmnop"), true)
	send(muxTestHeader(0, 12), true)
	if !w.passthrough {
		t.Fatal("split payload must disable coalescing")
	}
}
func TestMuxWriterShortWrite(t *testing.T) {
	for _, cut := range []int{5, 12, 16} {
		w := &muxWriter{Conn: &writeLog{short: cut}}
		w.Write(muxTestHeader(0, 32))
		n, err := w.Write(make([]byte, 32))
		if !errors.Is(err, io.ErrShortWrite) || n != max(0, cut-12) {
			t.Fatal("short write wasn't propagated", n, err)
		}
	}
}
