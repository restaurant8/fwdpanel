package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// 面板在线升级：管理员在仪表盘点「一键升级」，面板从 GitHub Releases 下载最新的发布包，
// 核对 sha256 后替换自己的程序并原地重启。数据库、域名/端口等启动参数都不变。
// 旧程序保留为 panel.bak，升级后起不来时可以手动换回去。

// updateRepo 是发布包所在的 GitHub 仓库，可用启动参数 -update-repo 修改；留空则关闭在线升级。
var updateRepo = "restaurant8/fwdpanel"

var panelHTTP *http.Server
var restartComplete = make(chan struct{})
var updateClient = &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
	if len(via) >= 8 || req.URL.Scheme != "https" || req.URL.User != nil {
		return errors.New("无效的发布包重定向")
	}
	return nil
}}

var latestCache struct {
	mu  sync.Mutex
	tag string
	at  time.Time
}

// latestTag 返回仓库最新发布的标签（如 v0.9.1）。用 releases/latest 的跳转地址取，不走有频率限制的 API。
func latestTag(refresh bool) (string, error) {
	latestCache.mu.Lock()
	defer latestCache.mu.Unlock()
	if !refresh && latestCache.tag != "" && time.Since(latestCache.at) < 10*time.Minute {
		return latestCache.tag, nil
	}
	c := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Get("https://github.com/" + updateRepo + "/releases/latest")
	if err != nil {
		return "", errors.New("连接发布服务失败")
	}
	res.Body.Close()
	tag, err := stableReleaseTag(res, updateRepo)
	if err != nil {
		return "", err
	}
	latestCache.tag, latestCache.at = tag, time.Now()
	return latestCache.tag, nil
}

// 只接受当前仓库的正式版标签。下载校验清单和程序时固定使用同一标签。
func stableReleaseTag(res *http.Response, repo string) (string, error) {
	if res.StatusCode < 300 || res.StatusCode >= 400 {
		return "", fmt.Errorf("GitHub 未返回最新正式版（HTTP %d）", res.StatusCode)
	}
	loc, err := res.Location()
	if err != nil || loc.Scheme != "https" || !strings.EqualFold(loc.Host, "github.com") {
		return "", errors.New("最新版本的跳转地址无效")
	}
	dir, tag := path.Split(loc.Path)
	if !strings.EqualFold(dir, "/"+repo+"/releases/tag/") || len(tag) > 64 {
		return "", errors.New("最新版本的仓库或标签无效")
	}
	version := releaseVersion.FindStringSubmatch(tag)
	if version == nil || version[4] != "" {
		return "", errors.New("最新发布不是有效的正式版")
	}
	return tag, nil
}

// 与节点滚动升级使用同一套版本规则，同版本号的正式版高于预发布版。
func newerVersion(target, current string) bool {
	return newerNodeVersion(target, current)
}

func updateSupported() string {
	switch {
	case updateRepo == "":
		return "在线升级已关闭（启动参数 -update-repo 为空）"
	case runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64"):
		return "在线升级只支持 Linux amd64 / arm64"
	}
	return ""
}

func handleAdminUpdateInfo(c *gin.Context) {
	out := gin.H{"current": panelVersion, "latest": "", "has_update": false, "unsupported": updateSupported()}
	if updateRepo != "" {
		tag, err := latestTag(c.Query("refresh") == "1")
		if err != nil {
			out["error"] = err.Error()
		} else {
			out["latest"], out["has_update"] = strings.TrimPrefix(tag, "v"), newerVersion(tag, panelVersion)
			out["url"] = "https://github.com/" + updateRepo + "/releases/tag/" + tag
		}
	}
	c.JSON(200, out)
}

var updateMu sync.Mutex

func handleAdminUpdateApply(c *gin.Context) {
	if msg := updateSupported(); msg != "" {
		fail(c, 400, msg)
		return
	}
	if !updateMu.TryLock() {
		fail(c, 409, "正在升级中，请稍候")
		return
	}
	committed := false
	defer func() {
		if !committed {
			updateMu.Unlock()
		}
	}()
	tag, err := latestTag(true)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	if !newerVersion(tag, panelVersion) {
		fail(c, 400, "已经是最新版本")
		return
	}
	exe, err := downloadPanel(tag, func() error {
		return adminWrite(c, func(*gorm.DB) error { return nil })
	})
	if err != nil {
		fail(c, 502, "升级失败，请核对发布包校验信息和程序目录权限")
		return
	}
	committed = true
	log.Printf("管理员 #%d 升级面板到 %s", me(c).ID, tag)
	c.JSON(200, gin.H{"ok": true, "version": strings.TrimPrefix(tag, "v")})
	go func() {
		if panelHTTP != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			_ = panelHTTP.Shutdown(ctx)
			cancel()
		}
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
		// 原地换成新程序：进程号不变，启动参数不变；失败的话退出，交给 systemd 重新拉起
		log.Printf("重启失败: %v", syscall.Exec(exe, os.Args, os.Environ()))
		os.Exit(1)
	}()
}

// downloadPanel 下载并校验 tag 版本的发布包，把里面的 panel 换到当前程序的位置，返回程序路径。
func downloadPanel(tag string, authorize func() error) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	base := "https://github.com/" + updateRepo + "/releases/download/" + tag + "/"
	pkg := "fwdpanel_linux_" + runtime.GOARCH + ".tar.gz"

	res, err := updateClient.Get(base + "sha256sums.txt")
	if err != nil {
		return "", err
	}
	sums, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	res.Body.Close()
	want := ""
	for _, line := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && strings.TrimPrefix(f[1], "*") == pkg {
			want = f[0]
		}
	}
	if res.StatusCode != 200 || want == "" {
		return "", fmt.Errorf("发布 %s 里没有 %s 的校验值", tag, pkg)
	}

	res, err = updateClient.Get(base + pkg)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", fmt.Errorf("下载 %s 失败 (HTTP %d)", pkg, res.StatusCode)
	}
	f, err := os.CreateTemp(filepath.Dir(exe), ".panel-download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := sha256.New()
	if n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(res.Body, 256<<20+1)); err != nil || n > 256<<20 {
		return "", fmt.Errorf("下载中断: %v", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return "", errors.New("校验失败，下载的文件不完整")
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", err
	}
	defer gz.Close()
	tr := tar.NewReader(io.LimitReader(gz, 320<<20))
	var tmp string
	for {
		hdr, err := tr.Next()
		if err != nil {
			return "", errors.New("发布包里没有 panel 程序")
		}
		if hdr.Name != "fwdpanel/panel" {
			continue
		}
		if hdr.Typeflag != tar.TypeReg || hdr.Size > 256<<20 || hdr.Size < 1<<20 {
			return "", errors.New("面板文件类型或大小无效")
		}
		out, err := os.CreateTemp(filepath.Dir(exe), ".panel-new-*")
		if err != nil {
			return "", err
		}
		tmp = out.Name()
		defer os.Remove(tmp)
		n, err := io.Copy(out, tr)
		if err == nil {
			err = out.Chmod(0700)
		}
		if err == nil {
			err = out.Sync()
		}
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
		if err != nil || n != hdr.Size {
			return "", fmt.Errorf("解压失败: %v", err)
		}
		break
	}
	// 下载可能耗时数分钟。落盘替换前重新验证操作人，期间不持有数据库锁。
	if err := authorize(); err != nil {
		return "", err
	}
	// 留一份旧程序，升级后有问题可以手动换回
	backup := tmp + ".bak"
	if err := os.Link(exe, backup); err != nil {
		return "", err
	}
	defer os.Remove(backup)
	if err := os.Rename(backup, exe+".bak"); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, exe); err != nil {
		return "", err
	}
	return exe, nil
}
