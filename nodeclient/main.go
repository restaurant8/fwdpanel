// nodeclient 是对接面板的节点端。
// 同一个程序既可以做入口也可以做出口，角色由对接密钥所属的设备组决定。
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

var version = "1.0.4"

// localTunnelPort 是启动参数 -tunnel-port 指定的出口隧道端口，0 表示用设备组的设置。
var localTunnelPort int

type tunnelOptions struct {
	SNI  string   `json:"sni"`
	ALPN []string `json:"alpn"`
}
type outCfg struct {
	NonceHello   bool `json:"nonce_hello,omitempty"`
	peers        *peerPins
	Schedule     string         `json:"schedule"`
	NodeIDs      []uint         `json:"node_ids"`
	CapacityMbps []int          `json:"capacity_mbps"`
	UDPAddrs     []string       `json:"udp_addrs"`
	TLS          *tunnelOptions `json:"tls"`
	Proto        string         `json:"proto"` // tls、http 或 ws
	Key          string         `json:"key"`
	Addrs        []string       `json:"addrs"`
	Weights      []int          `json:"weights"`  // 与 Addrs 一一对应，缺省为 1
	Mux          bool           `json:"mux"`      // 连接复用
	WSHost       string         `json:"ws_host"`  // ws: 自定义 Host 头（经 CDN 时用）
	WSPath       string         `json:"ws_path"`  // ws: 自定义路径
	Fallback     *outCfg        `json:"fallback"` // 故障转移组
	// 反向隧道：不主动连出口，而是用出口连进来的连接。GroupID 是这个出口组的 ID
	Reverse bool `json:"reverse"`
	GroupID uint `json:"group_id"`
	// 故障判定：连续失败 MaxFail 次后，在 FailTimeout 秒内不再分配新连接
	MaxFail     int `json:"max_fail"`
	FailTimeout int `json:"fail_timeout"`
}

type ruleCfg struct {
	PublicOnly   bool       `json:"public_only,omitempty"`
	limits       []*limPair // 入口发布的本地速率桶，不进入同步或恢复数据
	TLSFromGroup uint       `json:"tls_from_group,omitempty"`
	fromPeers    *peerPins
	SmartBind    bool   `json:"udp_smart_bind"`
	OriginTLS    bool   `json:"origin_tls,omitempty"`
	OriginName   string `json:"origin_name,omitempty"`
	MaxFail      int    `json:"max_fail,omitempty"`
	FailTimeout  int    `json:"fail_timeout,omitempty"`

	ID         uint       `json:"id"`
	ListenPort int        `json:"listen_port"`
	Targets    []string   `json:"targets"`
	LB         string     `json:"lb"`
	Proto      string     `json:"proto"`
	UserID     uint       `json:"user_id"`
	UserSpeed  int64      `json:"user_speed"`
	RuleSpeed  int64      `json:"rule_speed"`
	IPLimit    int        `json:"ip_limit"`
	RuleIPs    int        `json:"rule_ip_limit"`
	ConnLimit  int        `json:"conn_limit"`
	AcceptPP   bool       `json:"accept_pp"`
	SendPP     int        `json:"send_pp"`
	UserConns  int        `json:"user_conn_limit"`
	Next       *outCfg    `json:"next"` // 出口侧：链式出口里本跳之后的下一跳
	Out        *outCfg    `json:"out"`
	Filter     *filterCfg `json:"filter"` // 入站屏蔽
	TLS        *tlsCfg    `json:"tls"`    // TLS 入站
}

type syncResp struct {
	PanelBackups    *panelBackups            `json:"panel_backups,omitempty"`
	PanelMove       *panelMove               `json:"panel_move,omitempty"`
	TLSPeers        map[uint]map[uint]string `json:"tls_peers,omitempty"`
	ReversePins     map[string]string        `json:"reverse_pins,omitempty"`
	Global          []globalHint             `json:"global,omitempty"`
	GlobalTTL       int                      `json:"global_ttl,omitempty"`
	EnableUDP       bool                     `json:"enable_udp"`
	TunnelALPN      []string                 `json:"tunnel_alpn"`
	Type            string                   `json:"type"`
	Interval        int                      `json:"interval"`
	TunnelPort      int                      `json:"tunnel_port"`
	FixedTunnelPort bool                     `json:"fixed_tunnel_port,omitempty"`
	TunnelKey       string                   `json:"tunnel_key"`
	TunnelProto     string                   `json:"tunnel_proto"`
	// 出口侧：本组的 ID，以及需要主动连过去的入口反向地址
	GroupID uint      `json:"group_id"`
	Reverse []string  `json:"reverse"`
	Rules   []ruleCfg `json:"rules"`
}

type ruleStatus struct {
	OK  bool   `json:"ok"`
	Msg string `json:"msg"`
}

type syncReq struct {
	PanelBackup     *backupReport   `json:"panel_backup,omitempty"`
	PanelURL        string          `json:"panel_url,omitempty"`
	PanelMoveStatus string          `json:"panel_move_status,omitempty"`
	TLSSPKI         string          `json:"tls_spki,omitempty"`
	GlobalCapable   bool            `json:"global_capable,omitempty"`
	OpsCapable      bool            `json:"ops_capable,omitempty"`
	Decisions       []routeDecision `json:"decisions,omitempty"`
	RouteReport     bool            `json:"route_report,omitempty"`
	ActiveChecks    bool            `json:"active_checks,omitempty"`
	Routes          []routeMetric   `json:"routes,omitempty"`
	Truncated       bool            `json:"routes_truncated,omitempty"`
	Heartbeat       bool            `json:"heartbeat,omitempty"`
	DirectPort      int             `json:"direct_port,omitempty"`
	PortReport      bool            `json:"port_report,omitempty"`
	WSPort          int             `json:"ws_port,omitempty"`
	TLSPort         int             `json:"tls_port,omitempty"`
	UDPPort         int             `json:"udp_port,omitempty"`
	LocalGroup      json.RawMessage `json:"local_group,omitempty"`

	UID       string              `json:"uid"`
	Name      string              `json:"name"`
	Version   string              `json:"version"`
	Advertise string              `json:"advertise"`
	Conns     int64               `json:"conns"`     // TCP 连接数 + UDP 会话数
	ConnsUDP  int64               `json:"conns_udp"` // 其中的 UDP 会话数
	Rules     map[uint]ruleStatus `json:"rules"`
	Traffic   map[uint]int64      `json:"traffic"`
	TrafficID string              `json:"traffic_id,omitempty"`
	Status    sysStatus           `json:"status"`
	Terminal  bool                `json:"terminal"`
	// 出口节点自己指定的隧道端口和权重（0 表示用设备组的设置 / 默认权重 1）
	TunnelPort int    `json:"tunnel_port"`
	Weight     int    `json:"weight"`
	RevPort    int    `json:"rev_port"` // 入口的反向隧道监听端口
	IPv6       string `json:"ipv6"`     // 本机的公网 IPv6 地址，没有则为空
	IPv4       string `json:"ipv4"`     // 本机的公网 IPv4 地址，探测不到则为空（面板用它看到的来源地址）
}

// ---------- 流量与连接数统计 ----------

var (
	tcpConns        atomic.Int64 // 正在转发的 TCP 连接数
	udpConns        atomic.Int64 // 正在转发的 UDP 会话数（一个客户端地址算一个，空闲超时后结束）
	trafficMu       sync.Mutex
	traffic         = map[uint]int64{}
	inflightTraffic map[uint]int64
	trafficSeq      int64
	trafficID       string
)

func addTraffic(rule uint, n int64) {
	trafficMu.Lock()
	traffic[rule] += n
	trafficMu.Unlock()
}

// 同时最多保留一个未确认批次和一份新增量。普通同步失败时原样重发，
// 否则丢失响应后把新流量混入旧批次，会导致重复计费或漏记新流量。
func attachTraffic(req *syncReq, boot string) {
	trafficMu.Lock()
	defer trafficMu.Unlock()
	if inflightTraffic == nil && len(traffic) > 0 {
		inflightTraffic, traffic = traffic, map[uint]int64{}
		trafficSeq++
		trafficID = fmt.Sprintf("%s%016x", boot, trafficSeq)
	}
	req.Traffic, req.TrafficID = inflightTraffic, trafficID
}

func ackTraffic(id string) {
	trafficMu.Lock()
	if id == trafficID {
		inflightTraffic, trafficID = nil, ""
	}
	trafficMu.Unlock()
}

func hasUnreportedTraffic() bool {
	trafficMu.Lock()
	defer trafficMu.Unlock()
	return len(inflightTraffic) != 0 || len(traffic) != 0
}

// ---------- 主循环 ----------

func loadUID(path string) string {
	if b, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(b)) > 0 {
		return string(bytes.TrimSpace(b))
	}
	b := make([]byte, 12)
	rand.Read(b)
	uid := hex.EncodeToString(b)
	if err := os.WriteFile(path, []byte(uid+"\n"), 0o600); err != nil {
		log.Printf("无法保存节点 ID 到 %s: %v（重启后会被识别为新节点）", path, err)
	}
	return uid
}

// 显式通信代理可能隐藏节点公网地址，不能另行直连第三方探测服务。
func skipPublicProbe() bool {
	return os.Getenv("LOCAL_DEMO") == "1" || os.Getenv("NO_PUBLIC_IP") == "1" || os.Getenv("NYA_PROXY") != ""
}

func main() {
	if len(os.Args) == 3 && os.Args[1] == "--uninstall-worker" {
		if err := runUninstallWorker(os.Args[2]); err != nil {
			log.Fatal(err)
		}
		return
	}
	panel := flag.String("panel", "", "面板地址，例如 http://1.2.3.4:8080")
	token := flag.String("token", "", "设备组对接密钥")
	advertise := flag.String("advertise", "", "（出口）入口连接本机时使用的地址，默认使用面板看到的 IP")
	idFile := flag.String("id-file", "node_id", "保存节点 ID 的文件")
	recoveryTTL := flag.Duration("recovery-ttl", 24*time.Hour, "失联冷启动恢复有效期，最多 168h，0 关闭（环境变量 NODE_RECOVERY_TTL）")
	name := flag.String("name", "", "节点名称，默认使用主机名")
	hotUpgrade := flag.Bool("hot-upgrade", true, "允许滚动升级时交接 TCP 监听，需同时开启 enable-upgrade")
	enableUpgrade := flag.Bool("enable-upgrade", false, "允许面板滚动升级本节点（安装器新装默认开启，仅 HTTPS 或直连本机面板）")
	enableRestart := flag.Bool("enable-restart", false, "允许面板管理员重启本节点进程（安装器新装默认开启）")
	enableUninstall := flag.Bool("enable-uninstall", false, "允许面板管理员远程卸载本节点（安装器新装默认开启，仅限托管服务）")
	enableTerm := flag.Bool("enable-terminal", false, "允许面板管理员通过在线终端在本机执行命令（安装器新装默认开启，以本进程的用户身份）")
	weight := flag.Int("weight", 1, "（出口）负载均衡权重，默认 1")
	advertise6 := flag.String("advertise6", "", "（出口）本机的 IPv6 地址，默认自动探测")
	revPort := flag.Int("rev-port", 0, "（入口）反向隧道监听端口。设置后，内网里的出口可以主动连到本入口")
	flag.IntVar(&localTunnelPort, "tunnel-port", 0, "（出口）隧道监听端口，默认使用设备组的设置")
	ports.register(flag.CommandLine)
	flag.StringVar(panel, "base-url", "", "面板地址")
	flag.StringVar(panel, "u", "", "面板地址")
	flag.StringVar(token, "t", "", "设备组对接密钥")
	flag.StringVar(advertise, "connect-host", "", "对外地址")
	flag.IntVar(weight, "default-weight", 1, "出口权重")
	outbound := flag.Bool("is-outbound", false, "作为出口端运行并校验设备组类型")
	flag.BoolVar(outbound, "o", false, "作为出口端运行并校验设备组类型")
	useECH := flag.Bool("ech", false, "面板通信启用 TLS ECH")
	queryName := flag.String("ech-query-name", "", "查询面板 ECH 的域名，留空使用面板主机名")
	flag.BoolVar(&ports.multi, "multi-listen", false, "为出口同时分配 Direct、WS 和 TLS 端口，仅启用组内选定的协议")
	config := flag.String("config", "config.yml", "节点 YAML 配置")
	preflight := flag.Bool("check-panel", false, "按通信代理设置检测面板后退出，不注册节点")
	checkProxy := flag.Bool("check-proxy", false, "只检查环境变量 NYA_PROXY 的格式")
	checkAddress := flag.Bool("check-address", false, "只检查环境变量 NODE_PANEL_URL 的格式")
	showVersion := flag.Bool("version", false, "显示版本")
	flag.Usage = func() { fmt.Fprintln(flag.CommandLine.Output(), "Version:", version); flag.PrintDefaults() }
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	// 本机菜单保存前使用实际解析器检查。避免把链接放进参数、日志或历史记录。
	if *checkProxy || *checkAddress {
		if *checkProxy {
			if _, err := parsePanelProxy(os.Getenv("NYA_PROXY"), true); err != nil {
				log.Fatal("通信代理链接格式无效")
			}
		}
		if *checkAddress {
			if origin, err := panelOverride(); err != nil || origin == "" {
				log.Fatal("面板通信地址格式无效")
			}
		}
		return
	}
	if err := loadEnv(); err != nil {
		log.Fatal(err)
	}
	if err := loadNodeConfig(flag.CommandLine, *config); err != nil {
		log.Fatal(err)
	}
	if err := validatePorts(flag.CommandLine); err != nil {
		log.Fatal(err)
	}
	checkRole, legacy, explicitMulti, explicitTTL := false, false, false, false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "o", "is-outbound":
			checkRole = true
		case "panel":
			legacy = true
		case "multi-listen":
			explicitMulti = true
		case "recovery-ttl":
			explicitTTL = true
		}
	})
	if raw := os.Getenv("NODE_RECOVERY_TTL"); raw != "" && !explicitTTL {
		d, err := time.ParseDuration(raw)
		if err != nil {
			log.Fatal("NODE_RECOVERY_TTL 应为时长，例如 24h 或 0")
		}
		*recoveryTTL = d
	}
	if !explicitMulti {
		ports.multi = *outbound && !legacy && localTunnelPort == 0
	}
	if ports.multi && localTunnelPort != 0 {
		log.Fatal("多端口模式请分别设置 direct-port、ws-port 和 tls-port")
	}
	if ports.multi {
		if err := ports.checkBindings(*revPort); err != nil {
			log.Fatal(err)
		}
	}
	override, err := panelOverride()
	if err != nil {
		log.Fatal(err)
	}
	if override != "" {
		*panel = override
	}
	if *preflight {
		if err := configurePanel(*panel, *useECH, *queryName, legacy); err != nil {
			log.Fatal(err)
		}
		if err := checkPanel(*panel); err != nil {
			log.Fatal(err)
		}
		return
	}
	local, err := localGroup("group.json")
	if err != nil {
		log.Fatal(err)
	}
	if *panel == "" || *token == "" {
		fmt.Fprintln(os.Stderr, "用法: nodeclient [-o] -t <对接密钥> -u <面板地址>（兼容 -token 和 -panel）\n或者在当前目录放一个 config.yml（base-url 和 token）后不带参数运行")
		os.Exit(2)
	}
	if blockSystemCommands() && *enableTerm {
		log.Printf("DISABLE_EXECUTE 或本机演示模式已禁用在线终端")
		*enableTerm = false
	}
	if *name == "" {
		*name, _ = os.Hostname()
	}

	uid := env.uuid
	if uid == "" {
		uid = trialUID()
	}
	if uid == "" {
		uid = loadUID(*idFile)
	}
	address, err := loadPanelAddress(*panel, *idFile, *token, uid, override != "", *useECH)
	if err != nil {
		log.Fatal(err)
	}
	if err := configurePanel(address.base, *useECH, *queryName, legacy); err != nil {
		log.Fatal(err)
	}
	url := address.base + syncPath
	if watchUpgrade(*enableUpgrade, address.base, uid) || runManager(*enableUpgrade && *hotUpgrade, address.base, uid) {
		return
	}
	skipPublicIP := skipPublicProbe()
	scope := recoveryScope(*outbound, checkRole, *revPort, local)
	storeForPanel := func() *recoveryStore {
		s, err := newRecoveryStore(*idFile, address.base+syncPath, *token, uid, scope, *recoveryTTL)
		if err != nil {
			log.Fatal(err)
		}
		return s
	}
	store := storeForPanel()
	cached, err := store.load(time.Now())
	if err != nil {
		log.Printf("跳过失联恢复: %v", err)
	}
	identity, err := freshNodeIdentity()
	if err != nil {
		log.Fatalf("生成节点 TLS 身份失败: %v", err)
	}
	pin := spkiPin(identity.Leaf)
	if !trustedIdentitySource(url) {
		log.Print("非直连回环地址的 HTTP 面板无法认证节点指纹，节点间 TLS 隧道将拒绝连接，请改用 HTTPS 面板")
		pin = ""
	}
	client := newPanelClient(15 * time.Second)
	in := newIngress()
	out := &egress{}
	svc := newService(in, out, *enableRestart)
	ctl := &control{service: svc, url: address.base, token: *token, uid: uid, enableTerm: *enableTerm, enableUninstall: *enableUninstall, in: in,
		nudge: make(chan struct{}, 1), terms: map[string]*termSession{}}
	ctl.configureUpgrade(*enableUpgrade)
	var phases <-chan string
	if svc.worker != nil {
		phases = svc.worker.phases
	}
	if in.previous != nil {
		identity = startupIdentity
		if pin != "" {
			pin = spkiPin(identity.Leaf)
		}
		cached = nil
	}
	svc.invalidate = func() { store.discard() }
	if env.healthCheck {
		go runHealthCheck()
	}
	if *enableRestart {
		if svc.restartEnabled {
			log.Printf("已允许面板管理员重启本节点进程")
		} else {
			log.Printf("远程重启未开放，请检查 DISABLE_EXECUTE 和本机执行文件")
		}
	}
	log.Printf("nodeclient %s 启动，节点 ID %s", version, uid)
	if *enableTerm {
		log.Printf("已开启在线终端：面板管理员可以在本机执行命令")
	}
	var job *serviceJob
	ctlStarted := false
	var probe sampler
	var lastSyncMS float64
	roles := map[string]string{"in": "入口", "out": "出口", "chain": "链式出口", "monitor": "仅监控"}

	wasOK := false
	first := true
	var offline recoveryLease
	// 当前地址已返回的授权立即生效并持久化，不能等待可能耗时数秒的
	// 备用地址探测或迁移。切换成功后用新地址绑定、保存试同步的新授权。
	var requestedHints uint64
	applySync := func(resp *syncResp, req *syncReq) {
		offline.cancel()
		if checkRole && *outbound != (resp.Type == "out") {
			if in.previous != nil {
				writeLocal(in.previous.ch, "reject")
				os.Exit(1)
			}
			store.discard()
			log.Fatal("is-outbound 与面板设备组角色不符")
		}
		var hash [32]byte
		if svc.worker != nil && svc.worker.link != nil {
			hash = forwardingHash(resp)
		}
		if svc.verifying() && in.previous != nil {
			if changed := in.previous.changedConfig(resp, hash); changed != nil {
				if writeLocal(in.previous.ch, "changed") == nil {
					writeLocal(in.previous.ch, changed)
				}
				os.Exit(1)
			}
		}
		if svc.last != nil && hash != svc.auth {
			svc.updateDrain(resp)
		}
		svc.auth, svc.last = hash, resp
		setGlobalIfCurrent(resp.Global, resp.GlobalTTL, &requestedHints)
		ctl.applyForwarding(resp, req, *revPort)
		if in.previous != nil {
			return
		}
		if err := store.save(time.Now(), resp, identity, out); err != nil {
			// 更新失败时旧快照可能已被部分撤权，不保留旧文件。
			store.discard()
			log.Printf("保存节点恢复配置失败: %v", err)
		}
	}
	journal := newTrafficStore(*idFile, *token, uid)
	if in.previous == nil {
		if err := journal.restore(); err != nil {
			log.Print("无法恢复未确认流量，请核对节点身份、文件权限和保留时间")
		}
	}
	var retry retryBackoff
	for {
		req := syncReq{TLSSPKI: pin, UID: uid, Name: *name, Version: version, Advertise: *advertise,
			Conns: tcpConns.Load() + udpConns.Load() + svc.draining(), ConnsUDP: udpConns.Load(), Rules: in.statuses(),
			Status: probe.collect(), Terminal: *enableTerm && trustedIdentitySource(address.base), TunnelPort: localTunnelPort, Weight: *weight, RevPort: in.reversePort(), IPv6: *advertise6}
		req.PanelURL, req.PanelMoveStatus = address.origin, address.status
		req.PanelBackup = address.backup.report()
		req.Status.PanelSyncMS = lastSyncMS
		req.RouteReport, req.ActiveChecks = true, env.healthCheck
		req.Routes, req.Truncated = reportRoutes()
		req.GlobalCapable, req.OpsCapable, req.Decisions = true, true, decisionSnapshot()
		req.Heartbeat = ctl.connected()
		req.LocalGroup = local
		req.PortReport = true
		out.reportPorts(&req)
		if first && in.previous != nil {
			p := &in.previous.ports
			req.DirectPort, req.WSPort, req.TLSPort, req.UDPPort, req.Rules = p.DirectPort, p.WSPort, p.TLSPort, p.UDPPort, p.Rules
		}
		if req.IPv6 == "" && !skipPublicIP {
			req.IPv6 = detectIPv6()
		}
		if !skipPublicIP && *advertise == "" {
			req.IPv4 = detectIPv4()
		}
		if in.previous == nil {
			attachTraffic(&req, svc.boot)
			if err := journal.checkpoint(&req); err != nil {
				log.Print("未能持久化当前流量批次，将继续在内存中重试")
			}
		}
		// 先向面板请求最新授权。只有暂时失联才能恢复，不能让旧规则抢在撤权响应前监听。
		attempt := *client
		if address.backup.enabled() {
			attempt.Timeout = min(attempt.Timeout, 6*time.Second)
		}
		if cached != nil {
			attempt.Timeout = min(attempt.Timeout, 4*time.Second)
		}
		if !offline.until.IsZero() {
			attempt.Timeout = min(attempt.Timeout, max(time.Nanosecond, time.Until(offline.until)))
		}
		started := time.Now()
		wasFirst := first
		requestedHints = hintRevision()
		resp, err := address.sync(&attempt, *token, &req, first)
		lastSyncMS = 0
		if err != nil && in.previous != nil {
			if syncRejected(err) {
				writeLocal(in.previous.ch, "reject")
			}
			svc.worker.send("lost")
			os.Exit(1)
		}
		if err == nil {
			// 只有正常同步成功才能确认本批。切换候选的试同步从不携带流量。
			ackTraffic(req.TrafficID)
			journal.ack(req.TrafficID)
			lastSyncMS = float64(max(1, time.Since(started).Microseconds())) / 1000
		}
		if first {
			first = false
			valid := cached != nil && time.Now().Before(cached.until)
			restore := valid && temporarySyncFailure(err)
			if restore {
				identity = cached.identity
				pin = spkiPin(identity.Leaf)
				req.TLSSPKI = pin
			}
			if valid && cached.config.Type == "out" && (restore || err == nil && resp.Type == "out") {
				// 在线重启仍更换 TLS 身份并只用新规则。尽量保留原动态端口，
				// 让尚未拿到新地址的入口继续访问；固定端口与冲突回退优先。
				out.lostPort = cached.ports
			}
			startupIdentity = identity
			go ctl.repairListeners()
			if restore {
				ctl.applyForwarding(cached.config, &req, *revPort)
				offline = ctl.expireRecoveryAt(cached.until, store)
				log.Printf("面板暂时不可达，已从本地恢复 %d 条%s规则，有效至 %s",
					len(cached.config.Rules), roles[cached.config.Type], cached.until.Format(time.RFC3339))
			}
			cached = nil
		}
		if err == nil {
			applySync(resp, &req)
			address.backup.update(resp.PanelBackups, resp.Type)
		} else if syncRejected(err) {
			// 明确撤权不属于失联，先停止监听再处理控制连接和备用地址。
			offline.cancel()
			svc.updateDrain(nil)
			svc.last = nil
			ctl.stopForwarding()
			store.discard()
		}
		if in.previous == nil && (err != nil || resp.PanelMove == nil) {
			if next := address.tryBackups(ctl, client, &req, time.Now(), offline.until, wasFirst, ctlStarted, err); next != nil {
				resp, err = next, nil
				lastSyncMS = 0
				store = storeForPanel()
				applySync(resp, &req)
			}
		}
		delay := 10 * time.Second
		if err != nil {
			svc.upgradeSync(false)
			if syncRejected(err) {
				ctl.wmu.Lock()
				if ctl.ws != nil {
					ctl.ws.Close()
				}
				ctl.wmu.Unlock()
			}
			// 与面板失联不影响现有规则，继续按上一次的配置运行
			expireGlobal()
			delay = retry.next()
			log.Printf("同步失败，%v 后重试: %v", delay.Round(time.Millisecond), err)
			wasOK = false
		} else {
			if !wasOK {
				log.Printf("已连接面板，角色: %s", roles[resp.Type])
				wasOK = true
			}
			retry = 0
			if resp.Interval > 0 {
				delay = time.Duration(resp.Interval) * time.Second
			}
			if in.previous == nil {
				if next := address.migrate(ctl, client, &req, resp); next != nil {
					store = storeForPanel()
					applySync(next, &req)
				}
				ctl.setBackupGuard(address.backup, client)
				address.backup.warm(ctl, client, time.Now())
			}
			if address.backup.enabled() && !ctl.connected() {
				delay = min(delay, 3*time.Second)
			}
			if req.PanelMoveStatus != address.status || req.PanelURL != address.origin {
				delay = min(delay, time.Second)
			} else if address.status == "pending" || address.status == "failed" {
				delay = min(delay, 5*time.Second)
			}
			svc.upgradeSync(true)
			svc.synced()
			if !ctlStarted {
				// 首次同步并应用配置后才建立控制连接，首份报告即包含真实的监听状态。
				ctlStarted = true
				go ctl.run()
			}
		}
		if svc.verifying() {
			delay = min(delay, 5*time.Second)
			if in.failureCount()+out.failureCount() != 0 || in.previous != nil && in.previous.remaining() != 0 {
				svc.worker.send("listener")
			}
		}
		ctl.finishService(job, err == nil)
		job = nil
		select {
		case phase := <-phases:
			ctl.acceptHandoff(phase)
		case <-offline.done:
			offline = recoveryLease{}
		case job = <-svc.requests:
		case <-time.After(delay):
		case <-ctl.nudge:
			// 普通变更可以合并，运维任务应立即开始本次同步。
			select {
			case job = <-svc.requests:
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
}

// 先清除期望端口再释放监听。旧监听的退出通知和已经在退避的修复任务
// 都必须在同一把锁下检查最新意图，撤权后不得重新打开端口。
func (c *control) setReverseListener(port int) {
	in := c.in
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.revPort == port {
		return
	}
	in.revPort = port
	if in.rev != nil {
		in.rev.Close()
		in.rev = nil
	}
	if port > 0 {
		in.listenReverse()
		if in.rev == nil {
			notifyService(in.repair)
		} else {
			notifyService(c.nudge)
		}
	}
}

func (c *control) stopForwarding() {
	c.setReverseListener(0)
	c.in.apply(nil)
	c.service.out.stop()
}

// 恢复只应用转发数据。控制连接、运维代次、升级确认只允许真实同步成功后推进。
func (c *control) applyForwarding(resp *syncResp, req *syncReq, revPort int) {
	out := c.service.out
	switch resp.Type {
	case "in":
		out.stop()
		c.in.apply(slices.Clone(resp.Rules))
		c.setReverseListener(revPort)
	case "out":
		c.setReverseListener(0)
		c.in.applyListeners(nil)
		outConfig := *resp
		if err := out.apply(&outConfig); err != nil {
			log.Printf("出口配置未完全就绪，节点将独立重试监听: %v", err)
		}
		var fresh syncReq
		out.reportPorts(&fresh)
		if req.DirectPort != fresh.DirectPort || req.WSPort != fresh.WSPort || req.TLSPort != fresh.TLSPort || req.UDPPort != fresh.UDPPort {
			notifyService(c.nudge)
		}
	default:
		c.stopForwarding()
	}
}

func doSync(client *http.Client, url, token string, req *syncReq) (*syncResp, error) {
	return doSyncContext(context.Background(), client, url, token, req)
}
func doSyncContext(ctx context.Context, client *http.Client, url, token string, req *syncReq) (*syncResp, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("节点上报数据无效: %w", err)
	}
	hr, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Authorization", "Bearer "+token)
	hr.Header.Set("Content-Type", "application/json")
	res, err := client.Do(hr)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, syncStatus(res.StatusCode)
	}
	const limit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("面板配置超过 16 MiB")
	}
	var sr syncResp
	if err := json.Unmarshal(data, &sr); err != nil {
		return nil, err
	}
	switch sr.Type {
	case "in", "out", "chain", "monitor":
	default:
		return nil, fmt.Errorf("面板返回未知节点角色")
	}
	if req.TLSSPKI == "" || !trustedIdentitySource(url) {
		sr.TLSPeers, sr.ReversePins = nil, nil
	}
	sr.bindTLS()
	return &sr, nil
}
