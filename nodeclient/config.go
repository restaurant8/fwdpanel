package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml"
)

type nodePorts struct {
	direct, ws, tls, udp                                    int
	publicDirect, publicWS, publicTLS, publicUDP, publicRev int
	multi                                                   bool
}

var ports nodePorts

func (p *nodePorts) register(fs *flag.FlagSet) {
	for k, v := range map[string]*int{"direct-port": &p.direct, "connect-direct-port": &p.publicDirect, "ws-port": &p.ws, "tls-port": &p.tls, "udp-port": &p.udp, "connect-ws-port": &p.publicWS, "connect-tls-port": &p.publicTLS, "connect-udp-port": &p.publicUDP, "connect-rev-port": &p.publicRev} {
		fs.IntVar(v, k, 0, "本机监听端口，connect- 前缀指定对外端口，0 使用默认值")
	}
}
func portOr(port, fallback int) int {
	if port > 0 {
		return port
	}
	return fallback
}
func (p nodePorts) local(proto string, fallback int) int {
	fallback = portOr(localTunnelPort, fallback)
	if proto == "direct" {
		return portOr(p.direct, fallback)
	}
	if proto == "tls" {
		return portOr(p.tls, fallback)
	}
	return portOr(p.ws, fallback)
}

// 显式提供连接参数时不读取其他设备的配置文件。
func loadNodeConfig(fs *flag.FlagSet, path string) error {
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	if explicit["u"] || explicit["t"] || explicit["panel"] || explicit["base-url"] || explicit["token"] {
		return nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && !explicit["config"] {
		return nil
	}
	if err != nil {
		return err
	}
	values := map[string]string{}
	if err = yaml.Unmarshal(data, &values); err != nil {
		return err
	}
	for k, v := range values {
		switch k {
		case "base-url", "token", "connect-host", "name", "enable-terminal", "enable-restart", "enable-upgrade", "enable-uninstall", "hot-upgrade", "tunnel-port", "ws-port", "tls-port", "udp-port", "rev-port", "connect-ws-port", "connect-tls-port", "connect-udp-port", "connect-rev-port", "is-outbound", "default-weight",
			"direct-port", "connect-direct-port", "use-ech", "ech-query-name", "multi-listen", "recovery-ttl":
		default:
			return fmt.Errorf("未知节点配置项 %q", k)
		}
		alias := map[string]string{"connect-host": "advertise", "default-weight": "weight", "is-outbound": "o", "use-ech": "ech"}[k]
		if explicit[k] || explicit[alias] {
			continue
		}
		if k == "use-ech" {
			k = "ech"
		}
		if fs.Set(k, v) != nil {
			return fmt.Errorf("节点配置项 %s 的格式错误", k)
		}
	}
	return nil
}
func validatePorts(fs *flag.FlagSet) error {
	var err error
	fs.Visit(func(f *flag.Flag) {
		if strings.HasSuffix(f.Name, "-port") || f.Name == "weight" || f.Name == "default-weight" {
			n, _ := strconv.Atoi(f.Value.String())
			if n < 0 || n > 65535 {
				err = fmt.Errorf("%s 需在 0 到 65535 之间", f.Name)
			}
		}
	})
	return err
}

// 同一种传输层上的多个固定监听端口不能重叠。UDP 可以和 TCP 同号。
func (p nodePorts) checkBindings(rev int) error {
	used := map[int]string{}
	for _, item := range []struct {
		name string
		port int
	}{{"direct-port", p.direct}, {"tls-port", p.tls}, {"ws-port", p.ws}, {"rev-port", rev}} {
		if item.port == 0 {
			continue
		}
		if previous, ok := used[item.port]; ok {
			return fmt.Errorf("%s 和 %s 不能共用 TCP 端口 %d", previous, item.name, item.port)
		}
		used[item.port] = item.name
	}
	return nil
}

func localGroup(path string) (json.RawMessage, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if len(b) > 65536 || json.Unmarshal(b, &fields) != nil || fields == nil {
		return nil, errors.New("group.json 需为不超过 64 KiB 的 JSON 对象")
	}
	return b, nil
}
