package main

import (
	"github.com/gin-gonic/gin"
	"net/http"
	"strings"
)

// JSON 解码前限制分块请求和声明长度。同步报表、批量导入可大于普通请求。
var proofRate = parseRate("120/5")

func limitRequest(c *gin.Context) {
	if standbyProbe(c) && !proofRate.allow(c.ClientIP()) {
		fail(c, 429, "请稍后重试")
		return
	}
	if c.Request.Body == nil {
		return
	}
	n := int64(1 << 20)
	path := c.Request.URL.Path
	switch {
	case strings.HasPrefix(path, "/api/v1/guest/pay/notify/"), strings.Contains(path, "/telegram/webhook"):
		n = 64 << 10
	case strings.HasPrefix(path, "/api/v1/node/"):
		n = 16 << 20
	case strings.Contains(path, "/rules"):
		n = 4 << 20
	}
	if c.Request.ContentLength > n {
		fail(c, 413, "请求内容过大，请分批提交")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, n)
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Content-Type-Options", "nosniff")
	if strings.HasPrefix(path, "/api/") {
		c.Header("Cache-Control", "no-store")
	}
}
