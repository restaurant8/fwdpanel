package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.getoutline.org/sdk/transport/shadowsocks"
)

func TestAdvancedProxyLinks(t *testing.T) {
	b64 := base64.RawURLEncoding.EncodeToString
	for _, link := range []string{
		"ss://" + b64([]byte("aes-256-gcm:p@ss:word")) + "@example.test:8388/#tag",
		"ss://" + b64([]byte("aes-128-gcm:p@ss@127.0.0.1:1234")),
		"ss://chacha20-ietf-poly1305:p%23ss@[::1]:8388",
		"trojan://p%3Ass%40word@example.test?type=tcp&security=tls&sni=example.test&alpn=h2,http%2F1.1",
		"tuic://00010203-0405-0607-0809-0a0b0c0d0e0f:pass@127.0.0.1:443?alpn=h3&sni=example.test",
	} {
		p, err := parsePanelProxy(link, true)
		if err != nil {
			t.Fatalf("valid %s: %v", strings.Split(link, ":")[0], err)
		}
		if _, err := parsePanelProxy(p.String(), true); err != nil {
			t.Fatal(err)
		}
		if _, err := parsePanelProxy(link, false); err == nil {
			t.Error("unexpected advanced link for standard proxy variable")
		}
	}
	for _, link := range []string{
		"ss://legacy:secret@127.0.0.1:443", "ss://aes-128-gcm:secret@panel.test:65536",
		"ss://aes-256-gcm:secret@127.0.0.1:443/?plugin=bad",
		"trojan://secret@127.0.0.1:443?allowInsecure=true",
		"trojan://secret@127.0.0.1:443?type=ws", "trojan://secret@127.0.0.1:0",
		"tuic://invalid:secret@127.0.0.1:443", "tuic://00010203-0405-0607-0809-0a0b0c0d0e0f:secret@127.0.0.1?insecure=1",
	} {
		if _, err := parsePanelProxy(link, true); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatal("invalid link accepted or credentials exposed")
		}
	}
}

func TestAdvancedProxyRoundTrip(t *testing.T) {
	fixture := httptest.NewTLSServer(nil)
	cert := fixture.TLS.Certificates
	roots := x509.NewCertPool()
	roots.AddCert(fixture.Certificate())
	fixture.Close()
	for _, scheme := range []string{"ss", "trojan", "tuic"} {
		t.Run(scheme, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			const dest = "panel.invalid:443"
			// The proxy, not the node's DNS, receives this name.
			want := append([]byte{3, 13}, []byte("panel.invalid")...)
			want = append(want, 1, 187)
			exchange := func(r io.Reader, w io.Writer, header []byte) error {
				raw := make([]byte, len(header)+4)
				if _, err := io.ReadFull(r, raw); err != nil {
					return err
				}
				if !bytes.Equal(raw, append(header, "ping"...)) {
					return fmt.Errorf("%s frame mismatch", scheme)
				}
				_, err := w.Write([]byte("pong"))
				return err
			}
			var link string
			tlsConfig := &tls.Config{Certificates: cert, NextProtos: []string{"h3"}}
			if scheme == "tuic" {
				server, err := quic.ListenAddr("127.0.0.1:0", tlsConfig, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer server.Close()
				link = "tuic://00010203-0405-0607-0809-0a0b0c0d0e0f:word@" + server.Addr().String()
				go func() {
					c, err := server.Accept(ctx)
					if err != nil {
						done <- err
						return
					}
					uni, err := c.AcceptUniStream(ctx)
					if err != nil {
						done <- err
						return
					}
					raw, err := io.ReadAll(io.LimitReader(uni, 51))
					if err != nil {
						done <- err
						return
					}
					id := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
					tlsState := c.ConnectionState().TLS
					key, err := tlsState.ExportKeyingMaterial(string(id), []byte("word"), 32)
					if err != nil || !bytes.Equal(raw, append(append([]byte{5, 0}, id...), key...)) {
						done <- fmt.Errorf("TUIC auth mismatch")
						return
					}
					stream, err := c.AcceptStream(ctx)
					if err != nil {
						done <- err
						return
					}
					done <- exchange(stream, stream, append([]byte{5, 1, 0}, want[1:]...))
				}()
			} else {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				link = "ss://aes-256-gcm:word@" + ln.Addr().String()
				if scheme == "trojan" {
					link = "trojan://word@" + ln.Addr().String()
				}
				go func() {
					raw, err := ln.Accept()
					if err != nil {
						done <- err
						return
					}
					defer raw.Close()
					raw.SetDeadline(time.Now().Add(4 * time.Second))
					if scheme == "ss" {
						key, _ := shadowsocks.NewEncryptionKey("aes-256-gcm", "word")
						done <- exchange(shadowsocks.NewReader(raw, key), shadowsocks.NewWriter(raw, key), want)
					} else {
						c := tls.Server(raw, tlsConfig)
						header := fmt.Appendf(nil, "%x\r\n\x01", sha256.Sum224([]byte("word")))
						done <- exchange(c, c, append(append(header, want...), '\r', '\n'))
					}
				}()
			}
			u, err := url.Parse(link)
			if err != nil {
				t.Fatal(err)
			}
			p, err := parseAdvancedProxy(u)
			if err != nil {
				t.Fatal(err)
			}
			if p.tls != nil {
				p.tls.RootCAs = roots
			}
			dialCtx, cancelDial := context.WithCancel(ctx)
			defer cancelDial()
			c, err := p.dial(dialCtx, dest)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			cancelDial() // a successful dial must survive the caller's context cleanup
			c.SetDeadline(time.Now().Add(4 * time.Second))
			if _, err = c.Write([]byte("ping")); err != nil {
				t.Fatal(err)
			}
			var reply [4]byte
			_, err = io.ReadFull(c, reply[:])
			if serverErr := <-done; serverErr != nil {
				t.Fatal(serverErr)
			}
			if err != nil || string(reply[:]) != "pong" {
				t.Fatalf("response %q: %v", reply, err)
			}
		})
	}
}
