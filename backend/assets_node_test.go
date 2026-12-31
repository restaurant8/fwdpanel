package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/gin-gonic/gin"
)

func TestNodeImageDownloadAndUpgrade(t *testing.T) {
	const raw, v3, archive = "nodeclient_linux_amd64", "nodeclient_linux_amd64v3", "nodeclient_linux_arm64.tar.gz"
	a := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	b := bytes.Clone(a)
	b[3976]++ // 前两个包的开头几乎一样，模拟不同的 Go build ID。
	z := []byte("short archive")
	sums := fmt.Sprintf("%x  %s\n%x *%s\n%x  %s\n", sha256.Sum256(a), raw, sha256.Sum256(b), v3, sha256.Sum256(z), archive)
	src := fstest.MapFS{
		raw:          {Data: a},
		v3:           {Data: b},
		archive:      {Data: z},
		"SHA256SUMS": {Data: []byte(sums)},
		"install.sh": {Data: []byte("install")},
	}
	// 第一份文件头跨扫描块，最后一个包后面还有不应暴露的内容。
	image := bytes.Join([][]byte{make([]byte, (128<<10)-16), a, b, z, []byte("trailer")}, nil)
	var light atomic.Bool
	var scans atomic.Int32
	d := &nodeImageFS{FS: src, light: light.Load, index: sync.OnceValue(func() map[string]nodeSection {
		scans.Add(1)
		return indexNodeImage(src, bytes.NewReader(image))
	})}
	old := distFS
	distFS = d
	t.Cleanup(func() { distFS = old })

	before, err := d.Open(raw)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	light.Store(true)
	if _, size := upgradeFile("linux_amd64"); size != int64(len(a)) {
		t.Fatal(size)
	}
	if _, err := fs.ReadFile(d, "install.sh"); err != nil || scans.Load() != 0 {
		t.Fatal("metadata, scripts and performance mode must not scan the image")
	}

	var wg sync.WaitGroup
	for range 4 {
		for _, name := range []string{raw, v3, archive} {
			wg.Go(func() {
				f, err := d.Open(name)
				if err != nil {
					t.Error(err)
					return
				}
				defer f.Close()
				part, ok := f.(*nodeImageFile)
				if !ok {
					t.Errorf("%s unexpectedly used embed", name)
					return
				}
				if _, err := part.Seek(-8, io.SeekEnd); err != nil {
					t.Error(err)
				}
				want := src[name].Data
				if tail, err := io.ReadAll(part); err != nil || !bytes.Equal(tail, want[len(want)-8:]) {
					t.Errorf("wrong section boundary for %s", name)
				}
			})
		}
	}
	wg.Wait()
	spec, err := snapshotUpgrade("linux_amd64v3")
	if err != nil || spec.SHA256 != fmt.Sprintf("%x", sha256.Sum256(b)) || scans.Load() != 1 {
		t.Fatalf("upgrade snapshot %+v, scans=%d, err=%v", spec, scans.Load(), err)
	}
	r := gin.New()
	r.GET("/download/:file", handleDownload)
	req := httptest.NewRequest("GET", "/download/"+v3, nil)
	req.Header.Set("Range", "bytes=3974-3979")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 206 || !bytes.Equal(w.Body.Bytes(), b[3974:3980]) || w.Header().Get("Cache-Control") != "no-cache" {
		t.Fatal("incorrect download range or cache policy")
	}

	during, err := d.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer during.Close()
	light.Store(false)
	for f, want := range map[fs.File][]byte{before: a, during: z} {
		if got, err := io.ReadAll(f); err != nil || !bytes.Equal(got, want) {
			t.Fatal("mode changes must preserve existing readers")
		}
	}
	after, err := d.Open(raw)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	if _, cached := after.(*nodeImageFile); cached {
		t.Fatal("performance mode did not switch back to embed")
	}
}

func TestNodeImageFallback(t *testing.T) {
	const name = "nodeclient_linux_arm64"
	data := bytes.Repeat([]byte("node"), 2048)
	sum := fmt.Sprintf("%x  %s\n", sha256.Sum256(data), name)
	tampered := bytes.Clone(data)
	tampered[len(data)-1]++
	for _, tc := range []struct {
		sums  string
		image []byte
	}{
		{"", data}, {sum + sum, data}, {"bad  " + name, data},
		{sum, nil}, {sum, data[:5000]}, {sum, tampered},
	} {
		src := fstest.MapFS{name: {Data: data}, "SHA256SUMS": {Data: []byte(tc.sums)}}
		d := &nodeImageFS{FS: src, light: func() bool { return true }, index: sync.OnceValue(func() map[string]nodeSection {
			return indexNodeImage(src, bytes.NewReader(tc.image))
		})}
		for range 2 {
			f, err := d.Open(name)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(f)
			f.Close()
			if _, cached := f.(*nodeImageFile); cached || err != nil || !bytes.Equal(got, data) {
				t.Fatal("unverified package did not fall back to embed")
			}
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("override"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := fs.ReadFile(nodeDistFS(dir), name); err != nil || string(got) != "override" {
		t.Fatal("-dist must take precedence")
	}
}
