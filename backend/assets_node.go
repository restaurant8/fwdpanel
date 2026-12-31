package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
)

var nodePackageName = regexp.MustCompile(`^nodeclient_linux_(amd64|amd64v3|arm64)(\.tar\.gz)?$`)

// Linux 轻量模式用 ReadAt 读取运行中程序的文件，避免逐页访问 embed 数据使
// 大包常驻面板 RSS。只持有当前程序的只读描述符，替换磁盘路径不会换包，
// 在线升级 exec 时描述符和索引一起失效。其他模式及 -dist 仍用原文件系统。
func nodeDistFS(dir string) fs.FS {
	src := pickFS(dir, embeddedDist, "nodedist")
	if dir != "" || runtime.GOOS != "linux" {
		return src
	}
	return &nodeImageFS{FS: src, light: lightMode, index: sync.OnceValue(func() map[string]nodeSection {
		exe, err := os.Open("/proc/self/exe")
		if err != nil {
			return nil
		}
		files := indexNodeImage(src, exe)
		if len(files) == 0 {
			exe.Close()
		}
		return files
	})}
}

type nodeImageFS struct {
	fs.FS
	light func() bool
	index func() map[string]nodeSection
}

// 查询节点是否可升级只需要元数据，不触发程序扫描。
func (d *nodeImageFS) Stat(name string) (fs.FileInfo, error) { return fs.Stat(d.FS, name) }

func (d *nodeImageFS) Open(name string) (fs.File, error) {
	if d.light() && nodePackageName.MatchString(name) {
		if part, ok := d.index()[name]; ok && part.verified() {
			return &nodeImageFile{io.NewSectionReader(part.image, part.offset, part.info.Size()), part.info}, nil
		}
	}
	return d.FS.Open(name)
}

type nodeSection struct {
	image    io.ReaderAt
	offset   int64
	info     fs.FileInfo
	verified func() bool
}

type nodeImageFile struct {
	*io.SectionReader
	info fs.FileInfo
}

func (f *nodeImageFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *nodeImageFile) Close() error               { return nil }

// 首次实际分发时分块扫描一次。文件头只用于定位候选区间，首次打开每个包
// 都要单独校验完整长度和内嵌清单。布局不匹配或校验失败则一直回退 embed。
func indexNodeImage(src fs.FS, image io.ReaderAt) map[string]nodeSection {
	st, err := fs.Stat(src, "SHA256SUMS")
	if err != nil || st.Size() > 64<<10 {
		return nil
	}
	sums, err := fs.ReadFile(src, "SHA256SUMS")
	if err != nil {
		return nil
	}
	const headerSize = 4096 // 覆盖 Go ELF 的 build ID，区分文件头相近的 amd64 和 amd64v3。
	type candidate struct {
		header []byte
		info   fs.FileInfo
		sum    []byte
	}
	pending := make(map[string]candidate)
	for line := range strings.SplitSeq(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if !nodePackageName.MatchString(name) {
			continue
		}
		sum, err := hex.DecodeString(fields[0])
		if _, duplicate := pending[name]; duplicate || err != nil || len(sum) != sha256.Size {
			return nil
		}
		f, err := src.Open(name)
		if err != nil {
			continue
		}
		c := candidate{sum: sum}
		c.info, err = f.Stat()
		if err == nil && c.info.Mode().IsRegular() && c.info.Size() > 0 && c.info.Size() <= 128<<20 {
			c.header = make([]byte, min(c.info.Size(), headerSize))
			if _, err := io.ReadFull(f, c.header); err == nil {
				pending[name] = c
			}
		}
		f.Close()
	}

	found := make(map[string]nodeSection)
	buf := make([]byte, 128<<10)
	for base := int64(0); len(pending) > 0; {
		n, err := image.ReadAt(buf, base)
		if err != nil && err != io.EOF {
			return nil
		}
		for name, c := range pending {
			i := bytes.Index(buf[:n], c.header)
			if i < 0 {
				continue
			}
			offset := base + int64(i)
			verified := sync.OnceValue(func() bool {
				h := sha256.New()
				n, err := io.Copy(h, io.NewSectionReader(image, offset, c.info.Size()))
				return err == nil && n == c.info.Size() && bytes.Equal(h.Sum(nil), c.sum)
			})
			found[name] = nodeSection{image, offset, c.info, verified}
			delete(pending, name)
		}
		if err != nil || n < headerSize {
			break
		}
		base += int64(n - headerSize + 1) // 保留跨块的文件头
	}
	return found
}
