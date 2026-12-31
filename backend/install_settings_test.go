package main

import (
	"strings"
	"testing"
)

func TestNodeInstallationMirrors(t *testing.T) {
	for _, c := range []struct {
		mirrors, overseas string
		want              bool
	}{
		{"", "", true},
		{"https://a.test/\nhttps://b.test:8443,https://[::1]", "https://c.test", true},
		{"https://user:password@test.invalid", "", false},
		{"https://test.invalid:65536", "", false},
		{"https://test.invalid/download/", "", false},
		{"http://plain.invalid", "", false},
		{"", "https://a.test?proxy=secret", false},
		{strings.Repeat("https://mirror.invalid,", 7), "", false},
	} {
		if validNodeMirrors(c.mirrors, c.overseas) != c.want {
			t.Errorf("unexpected mirror validation: %+v", c)
		}
	}
}
