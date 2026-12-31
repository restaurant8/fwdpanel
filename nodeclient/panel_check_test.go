package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/quic-go/quic-go"
)

func TestPanelCheck(t *testing.T) {
	original := env
	t.Cleanup(func() { env = original })
	env.ech = ""
	env.proxy = nil
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Method != "GET" {
			t.Error("unexpected credentials or mutation")
		}
		switch r.URL.Path {
		case "/api/v1/site":
			w.Write([]byte(`{"version":"test"}`))
		case "/error/api/v1/site":
			http.Error(w, "private-error", 503)
		default:
			w.Write([]byte("<html/>"))
		}
	}))
	defer server.Close()
	if err := checkPanel(server.URL); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/error", "/html"} {
		if err := checkPanel(server.URL + path); err == nil || strings.Contains(err.Error(), "private-error") {
			t.Errorf("unexpected result %v", err)
		}
	}
	env.proxy = func(*http.Request) (*url.URL, error) { return nil, errors.New("private-error") }
	if err := checkPanel(server.URL); err == nil || strings.Contains(err.Error(), "private-error") {
		t.Fatal("failed preflight leaked information or connected directly")
	}
}

func TestTUICCloseReason(t *testing.T) {
	for _, err := range []error{
		&quic.ApplicationError{ErrorCode: 1, ErrorMessage: "private-error"},
		&quic.TransportError{ErrorCode: 2, ErrorMessage: "private-error"},
	} {
		if strings.Contains(tuicStreamErr(err).Error(), "private-error") {
			t.Fatal("unsafe proxy error")
		}
	}
}
