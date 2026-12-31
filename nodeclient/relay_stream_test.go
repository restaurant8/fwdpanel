package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

type relayTestConn struct {
	net.Conn
	src    io.Reader
	reads  []int
	out    bytes.Buffer
	closed bool
}

func (c *relayTestConn) Read(b []byte) (int, error) {
	c.reads = append(c.reads, len(b))
	return c.src.Read(b)
}
func (c *relayTestConn) Write(b []byte) (int, error)     { return c.out.Write(b) }
func (c *relayTestConn) SetReadDeadline(time.Time) error { return nil }
func (c *relayTestConn) CloseWrite() error {
	c.closed = true
	return nil
}

func TestRelayBufferGrowth(t *testing.T) {
	defer restoreTraffic(takeTraffic())
	for _, n := range []int{0, 4095, 4096, 4097, 128<<10 + 1} {
		data := bytes.Repeat([]byte("abcdefghijk"), n/11+1)[:n]
		src, dst := &relayTestConn{src: bytes.NewReader(data)}, &relayTestConn{}
		relayPipe(dst, src, 973, nil, true)
		if !bytes.Equal(dst.out.Bytes(), data) || !dst.closed {
			t.Fatal("lost data or half-close", n)
		}
		if got := takeTraffic()[973]; got != int64(n) {
			t.Fatal("incorrect traffic accounting", n, got)
		}
		for i, size := range src.reads {
			want := 4 << 10
			if n >= want && i > 0 {
				want = 32 << 10
			}
			if size != want {
				t.Fatal("unexpected read sizes", n, src.reads)
			}
		}
	}
}

func TestTunnelErrorReplyLimit(t *testing.T) {
	line := "ERR " + strings.Repeat("x", 251)
	for _, tc := range []struct {
		input string
		want  error
	}{
		{line + "\n", nil},
		{line + "x\n", errLineTooLong},
		{line, io.EOF},
	} {
		r := strings.NewReader(tc.input)
		c := &relayTestConn{src: r}
		got, err := readTunnelReply(c, 256)
		if !errors.Is(err, tc.want) || (err == nil && got != line) || len(tc.input)-r.Len() > 256 || len(c.reads) > 3 {
			t.Fatal("unexpected error reply", got, err, c.reads)
		}
	}
}

func TestSniffHTTPFragmentedFields(t *testing.T) {
	filter := &filterCfg{AllowedHost: []string{"ok.test"}, BlockedPath: []string{"/private"}}
	pad := strings.Repeat("X-Test: value\r\n", 250)
	for _, tc := range []struct {
		data string
		pass bool
	}{
		{"GET  /public?q=1 HTTP/1.1\r\n" + pad + "hOsT: OK.test:443\r\n\r\nHost: other.test\r\n", true},
		{"POST /PRIVATE?q=1 HTTP/1.1\r\n" + pad + "Host: ok.test\r\n", false},
		{"GET / HTTP/1.1\r\n" + pad + "\r\nHost: ok.test\r\n", false},
	} {
		for _, r := range []io.Reader{strings.NewReader(tc.data), iotest.OneByteReader(strings.NewReader(tc.data))} {
			c, ok := screen(&relayTestConn{src: r}, filter, false)
			if ok != tc.pass {
				t.Fatal("unexpected filter decision", ok)
			}
			if ok {
				got, err := io.ReadAll(c)
				if err != nil || string(got) != tc.data {
					t.Fatal("payload changed", err)
				}
			}
		}
	}
}
