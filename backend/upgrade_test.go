package main

import (
	"net/http"
	"testing"
)

func TestPanelLatestRelease(t *testing.T) {
	const repo = "owner/project"
	const base = "https://github.com/" + repo + "/releases/"
	req, err := http.NewRequest(http.MethodGet, base+"latest", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status int
		url    string
		want   string
	}{
		{302, base + "tag/v1.10.0", "v1.10.0"},
		{302, "/owner/project/releases/tag/1.2.3", "1.2.3"},
		{302, base + "tag/v1.2.3-rc.1", ""},
		{302, base + "tag/v1.2.3-dev", ""},
		{302, base + "tag/v1.2.3/extra", ""},
		{302, "/other/project/releases/tag/v1.2.3", ""},
		{302, "https://example.org/owner/project/releases/tag/v1.2.3", ""},
		{302, "", ""},
		{404, base + "tag/v1.2.3", ""},
	} {
		res := &http.Response{Request: req, StatusCode: tc.status, Header: make(http.Header)}
		res.Header.Set("Location", tc.url)
		got, err := stableReleaseTag(res, repo)
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("HTTP %d %q: got %q, %v; want %q", tc.status, tc.url, got, err, tc.want)
		}
	}
}

func TestPanelUpgradeOrder(t *testing.T) {
	for _, current := range []string{"1.9.9", "1.10.0-dev", "1.10.0-rc.1"} {
		if !newerVersion("v1.10.0", current) {
			t.Errorf("missed upgrade from %s", current)
		}
	}
	for _, current := range []string{"1.10.0", "1.10.0+build", "1.11.0-dev", "1.10.1"} {
		if newerVersion("v1.10.0", current) {
			t.Errorf("unexpected upgrade from %s", current)
		}
	}
}
