package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// The installer can verify panel reachability over the selected control route
// without registering a node, transmitting a token or changing recovery state.
func checkPanel(raw string) error {
	client := newPanelClient(10 * time.Second)
	defer client.CloseIdleConnections()
	start := time.Now()
	resp, err := client.Get(strings.TrimRight(raw, "/") + "/api/v1/site")
	if err != nil {
		return errors.New("无法通过当前通信设置访问面板，请检查代理、DNS 和证书")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("面板连通性检查返回 HTTP %d", resp.StatusCode)
	}
	var result struct {
		Version string `json:"version"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || json.Unmarshal(data, &result) != nil || result.Version == "" {
		return errors.New("未收到有效的面板站点信息")
	}
	fmt.Printf("面板连通性检查通过，往返耗时 %v\n", time.Since(start).Round(time.Microsecond))
	return nil
}
