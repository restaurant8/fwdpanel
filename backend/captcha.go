package main

import (
	"bytes"
	"encoding/base64"
	"github.com/dchest/captcha"
	"github.com/gin-gonic/gin"
)

func handleCaptcha(c *gin.Context) {
	if !registerAllowed() || loadSite().CaptchaPolicy != 1 {
		fail(c, 403, "注册验证码未启用")
		return
	}
	id := captcha.NewLen(5)
	var png bytes.Buffer
	if err := captcha.WriteImage(&png, id, 156, 52); err != nil {
		fail(c, 500, "验证码生成失败")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, gin.H{"id": id, "image": "data:image/png;base64," + base64.StdEncoding.EncodeToString(png.Bytes())})
}

func verifyCaptcha(id, value string) bool {
	return id != "" && len(value) == 5 && captcha.VerifyString(id, value)
}
