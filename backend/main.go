package main

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/acme/autocert"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

var (
	db             *gorm.DB
	allowRegister  bool
	initialProfile string
)

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func hashPassword(p string) string {
	h, err := bcrypt.GenerateFromPassword([]byte(p), bcrypt.DefaultCost)
	if err != nil {
		panic(err)
	}
	return string(h)
}

func main() {
	config := flag.String("config", "config.yml", "面板 YAML 配置文件")
	flag.StringVar(config, "c", "config.yml", "指定面板配置文件")
	rename := flag.Bool("rename-user", false, "更改用户名（向导）")
	cert := flag.String("tls-cert", "", "面板 HTTPS 证书路径")
	key := flag.String("tls-key", "", "面板 HTTPS 私钥路径")
	openMax := flag.Int("max-open-connection", 0, "MySQL/PostgreSQL 最大连接数")
	idleMax := flag.Int("max-idle-connection", -1, "MySQL/PostgreSQL 最大空闲连接数")
	noGzip := flag.Bool("disable-gzip", false, "禁用网页压缩")
	noQueue := flag.Bool("disable-queue", false, "禁用流量写入队列")
	dryRun := flag.Bool("dry-run", false, "预览 -clean 影响数量")
	versionFlag := flag.Bool("version", false, "输出版本号")
	flag.Usage = func() { fmt.Fprintln(flag.CommandLine.Output(), "fwdpanel", panelVersion); flag.PrintDefaults() }
	listen := flag.String("listen", ":8080", "面板监听地址")
	haID := flag.String("ha-id", "", "面板实例唯一名称，启用 PostgreSQL 主备模式")
	dbPath := flag.String("db", "panel.db", "数据库：SQLite 文件路径，或 mysql://、postgres:// 连接串")
	web := flag.String("web", "", "前端目录（留空则使用内嵌的前端页面）")
	dist := flag.String("dist", "", "节点端安装包目录（留空则使用内嵌的安装包）")
	domain := flag.String("domain", "", "面板域名，最多 8 个，英文逗号分隔。第一个管理、第二个节点、其余兼容旧地址。默认自动 HTTPS 监听 443/80 并同意 Let's Encrypt 服务条款，指定 tls-cert 和 tls-key 则沿用 listen")
	flag.StringVar(&initialProfile, "initial-profile", "", "仅空库初始化站点策略，可选 personal 或 multi")
	flag.BoolVar(&allowRegister, "allow-register", true, "是否允许用户自行注册")
	offline := flag.Int("offline-node-time", 20, "节点多少秒没有同步判定为离线（最低 20）")
	retention := flag.Int("offline-node-retention", 86400, "离线节点的记录保留多少秒后自动删除（最低 600，0 表示不删除）")
	proxyFrom := flag.String("proxy-protocol-from", "", "可信 HAProxy 来源 CIDR，逗号分隔。该来源必须发送 PROXY v2")
	loginRate := flag.String("login-rate", "5/5", "登录/注册的频率限制，格式 次数/秒数，按来源 IP 计；留空不限制")
	userRate := flag.String("user-rate", "", "登录后接口的频率限制，格式 次数/秒数，按用户计；默认不限制")
	flag.StringVar(&updateRepo, "update-repo", updateRepo, "在线升级使用的 GitHub 仓库（用户/仓库）；留空关闭在线升级")
	resetPw := flag.String("reset-password", "", "重置指定用户的密码并退出")
	clean := flag.Int("clean", 0, "清理数据并退出：1 失效规则，2 重置节点面板权重（不会删除用户）")
	copyTo := flag.String("copy-database", "", "把全部数据复制到另一个数据库（连接串）并退出，目标库同名表会被覆盖")
	// 不带参数时支持交互式向导，同时兼容原本的命令行参数格式。
	args := os.Args[1:]
	input := bufio.NewScanner(os.Stdin)
	ask := func(label string) string {
		fmt.Print(label + " ")
		if !input.Scan() || strings.TrimSpace(input.Text()) == "" {
			log.Fatal("未收到输入，已退出")
		}
		return strings.TrimSpace(input.Text())
	}
	for i, arg := range args {
		if arg == "--reset-password" || arg == "--copy-database" {
			arg = arg[1:]
			args[i] = arg
		}
		if (arg == "-reset-password" || arg == "-copy-database") && (i+1 == len(args) || strings.HasPrefix(args[i+1], "-")) {
			if arg == "-reset-password" {
				args[i] = arg + "=" + ask("需要重置密码的用户名")
			} else {
				target := ask("要复制到的目标数据库路径或连接串")
				fmt.Println("请先停止写入并备份数据库。复制会覆盖目标库中的同名业务表，清除目标登录会话和卸载任务。建议使用新空库。")
				reply := ask("请输入 y 或 COPY 开始拷贝")
				if !strings.EqualFold(reply, "y") && reply != "COPY" {
					return
				}
				args[i] = arg + "=" + target
			}
		}
	}
	flag.CommandLine.Parse(args)
	if *versionFlag {
		fmt.Println(panelVersion)
		return
	}
	if err := loadPanelConfig(flag.CommandLine, *config); err != nil {
		log.Fatal(err)
	}
	if initialProfile != "" && initialProfile != "personal" && initialProfile != "multi" {
		log.Fatal("初始模式无效")
	}
	if (*cert == "") != (*key == "") {
		log.Fatal("请成对填写 tls-cert 和 tls-key")
	}
	domains, err := parsePanelDomains(*domain)
	if err != nil {
		log.Fatal(err)
	}
	defaultNodeBaseURL, err = domains.nodeURL(*listen, *cert != "")
	if err != nil {
		log.Fatal(err)
	}
	if *retention < 0 || *openMax < 0 || *idleMax < -1 {
		log.Fatal("保留期或连接池参数无效")
	}

	if *offline < 20 {
		*offline = 20
	}
	nodeOnlineWindow = time.Duration(*offline) * time.Second
	loginLimiter, userLimiter = parseRate(*loginRate), parseRate(*userRate)

	if *haID != "" {
		if *rename || *resetPw != "" || *clean != 0 || *copyTo != "" || os.Getenv("MIGRATE") == "1" {
			log.Fatal("高可用模式禁止单机维护命令，请使用独立库进行离线迁移")
		}
		db, panelCluster, err = openHA(*dbPath, *haID)
		updateRepo = "" // HA deployments are updated one replica at a time.
	} else {
		db, err = openDB(*dbPath)
	}
	if err != nil {
		log.Fatalf("打开数据库失败: %v", err)
	}
	if !isSQLite(*dbPath) {
		pool, e := db.DB()
		if e != nil {
			log.Fatal(e)
		}
		pool.SetMaxOpenConns(*openMax)
		if *idleMax >= 0 {
			pool.SetMaxIdleConns(*idleMax)
		}
	}
	if panelCluster == nil {
		managed, e := haManaged(db)
		if e != nil || managed && (*copyTo == "" || *rename || *resetPw != "" || *clean != 0 || os.Getenv("MIGRATE") == "1") {
			log.Fatal("无法确认数据库为独立库。高可用集群必须设置 ha-id")
		}
		if err := checkDatabaseLayout(db); err != nil {
			log.Fatal(err)
		}
		if !managed {
			if err := db.AutoMigrate(allModels...); err != nil {
				log.Fatalf("迁移数据库失败: %v", err)
			}
		}
	}
	dataDir := "."
	if isSQLite(*dbPath) {
		dataDir = filepath.Dir(sqlitePath(*dbPath))
	}
	switch {
	case os.Getenv("MIGRATE") == "1":
		if err := ensureAdmin(dataDir, strings.TrimSpace(os.Getenv("ADMIN")), true); err != nil {
			log.Fatal(err)
		}
		fmt.Println("数据库升级完成")
		return
	case *rename:
		oldName, newName := ask("当前用户名"), ask("新用户名")
		if err := cliRenameUser(oldName, newName); err != nil {
			log.Fatal(err)
		}
		fmt.Println("用户名已更改，请重新登录")
		return
	case *resetPw != "":
		newPW, err := cliResetPassword(*resetPw)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("用户 %s 的新密码: %s\n", *resetPw, newPW)
		return
	case *clean != 0:
		n, err := cliClean(*clean, *dryRun)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("操作 %d，影响 %d 项，预览 %v\n", *clean, n, *dryRun)
		return
	case *copyTo != "":
		if err := cliCopyDatabase(*dbPath, *copyTo); err != nil {
			log.Fatal(err)
		}
		return
	}
	// 切换地址时先校验证书，再创建管理员或启动自动运维等后台任务。
	var manualTLS *tls.Config
	if len(domains) > 0 && *cert != "" {
		manualTLS, err = domains.manualTLS(*cert, *key)
		if err != nil {
			log.Fatal(err)
		}
	}
	if panelCluster != nil {
		backupSigner, err = prepareHA(db, dataDir)
	} else {
		if err = ensureAdmin(dataDir, "admin", false); err != nil {
			log.Fatal(err)
		}
		loadNodeAddress()
		backupSigner, err = loadBackupSigner(db)
	}
	if err != nil {
		log.Fatal(err)
	}
	backupPublic = hex.EncodeToString(backupSigner.Public().(ed25519.PublicKey))
	if !*noQueue {
		trafficWriter = newTrafficQueue(256)
	}
	startWorkers := func() {
		if panelCluster == nil {
			restorePerformanceMode()
		}
		go watchLoop()
		go monitorLoop(db)
		go retentionLoop(db)
		go func() {
			// Let both sides reconnect before resuming automatic restarts or upgrades.
			if panelCluster != nil && routeRecovery.Load() != nil {
				time.Sleep(routeRecoveryGrace)
			}
			go rolloutLoop(db)
			serviceLoop(db)
		}()
		go func() {
			for range time.Tick(time.Hour) {
				db.Where("expire_at < ?", time.Now()).Delete(&Session{})
				autoRenew()
				db.Where("expires_at < ?", time.Now().Add(-24*time.Hour)).Delete(&NodeUninstall{})
				pruneOfflineNodes(*retention)
				if panelCluster != nil {
					if _, err := panelCluster.elector.Exec("DELETE FROM fwdpanel_ha_members WHERE last_seen < clock_timestamp()-interval '24 hours'"); err != nil {
						log.Print("清理历史面板心跳失败")
					}
				}
			}
		}()
	}

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery(), limitRequest, panelCluster.gate)
	for _, probe := range []string{"/livez", "/readyz"} {
		r.Match([]string{"GET", "HEAD"}, probe, func(c *gin.Context) { c.Status(200) })
	}
	if !*noGzip {
		r.Use(gzip.Gzip(gzip.DefaultCompression, gzip.WithExcludedPaths([]string{"/api/", "/download/"})))
	}
	// 不信任 X-Forwarded-For，节点 IP 以实际连接地址为准。
	// 如果面板部署在反向代理之后，请在此填入代理的地址。
	r.SetTrustedProxies(nil)
	panelWeb = newPanelWeb(domains, *cert != "", panelCluster != nil)
	registerRoutes(r.Group("/api/v1"))
	r.GET("/download/:file", handleDownload)
	r.HEAD("/download/:file", handleDownload)
	distFS = nodeDistFS(*dist)
	serveWeb(r, pickFS(*web, embeddedWeb, "webdist"))

	srv := &http.Server{Addr: *listen, Handler: r, ReadHeaderTimeout: 10 * time.Second}
	if manualTLS != nil {
		srv.Handler = domains.guard(r)
		srv.TLSConfig = manualTLS
	}
	if len(domains) > 0 && *cert == "" {
		m := domains.manager(autocert.DirCache(filepath.Join(dataDir, "certs")))
		m.HostPolicy = panelWeb.checkCertificateHost
		challenges := guardPanelHosts(m.HTTPHandler(nil), panelWeb.domains)
		go func() {
			log.Println((&http.Server{Addr: ":80", Handler: challenges, ReadHeaderTimeout: 10 * time.Second}).ListenAndServe())
		}()
		srv.Addr = ":443"
		srv.Handler = guardPanelHosts(r, panelWeb.domains)
		srv.TLSConfig = restrictPanelTLS(m.TLSConfig(), panelWeb.domains)
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err == nil {
		ln, err = useProxyListener(srv, ln, *proxyFrom)
	}
	if err != nil {
		log.Fatal(err)
	}
	if panelCluster != nil {
		log.Printf("高可用面板 %s 已监听 %s，等待主控权", panelCluster.id, ln.Addr())
		go panelCluster.run(startWorkers)
	} else {
		log.Printf("面板已启动: %s", ln.Addr())
		startWorkers()
	}
	panelHTTP = srv
	switch {
	case srv.TLSConfig != nil:
		err = srv.ServeTLS(ln, "", "")
	case *cert != "":
		err = srv.ServeTLS(ln, *cert, *key)
	default:
		err = srv.Serve(ln)
	}
	if err == http.ErrServerClosed {
		<-restartComplete
		return
	}
	log.Fatal(err)
}

// 仅在空库中创建初始管理员。显式迁移支持自定义账号并在完成后退出。
func ensureAdmin(dataDir, username string, migrateOnly bool) error {
	return ensureAdminOn(db, dataDir, username, migrateOnly)
}
func ensureAdminOn(conn *gorm.DB, dataDir, username string, migrateOnly bool) error {
	if username == "" {
		username = "admin"
	}
	var created bool
	pw := os.Getenv("PANEL_ADMIN_PASSWORD")
	generated := pw == ""
	err := conn.Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&User{}).Count(&count).Error; err != nil || count > 0 {
			return err
		}
		if !usernameRe.MatchString(username) {
			return fmt.Errorf("初始管理员用户名需为 3 到 32 位字母、数字或 _ . -")
		}
		if len(pw) > 72 {
			return fmt.Errorf("PANEL_ADMIN_PASSWORD 不得超过 72 字节")
		}
		if generated {
			pw = randHex(12)
		}
		u := User{Username: username, PasswordHash: hashPassword(pw), Admin: true, Enabled: true}
		if migrateOnly {
			var group UserGroup
			if err := tx.Where("id = ?", 1).Attrs(UserGroup{ID: 1, Name: "普通用户"}).FirstOrCreate(&group).Error; err != nil {
				return err
			}
			u.GroupID, u.MaxRules, u.TrafficLimit = group.ID, 999, 1073741822926258200
		}
		if err := tx.Create(&u).Error; err != nil {
			return err
		}
		if initialProfile != "" {
			raw := `{"allow_register":false,"public_only":false}`
			if initialProfile == "multi" {
				raw = `{"allow_register":true,"public_only":true}`
			}
			if err := tx.Where(&KV{Key: "site"}).Attrs(KV{Value: raw}).FirstOrCreate(&KV{}).Error; err != nil {
				return err
			}
		}
		created = true
		return nil
	})
	if err != nil || !created {
		return err
	}
	if !generated {
		log.Printf("已创建初始管理员 %s（密码来自 PANEL_ADMIN_PASSWORD）", username)
		return nil
	}
	if migrateOnly {
		fmt.Printf("已创建管理员账户，请保存一次性输出的初始密码并在登录后修改。\n%s\n%s\n", username, pw)
		return nil
	}
	f := filepath.Join(dataDir, "admin-password.txt")
	if err := os.WriteFile(f, []byte(pw+"\n"), 0o600); err != nil {
		return fmt.Errorf("已创建管理员 %s，无法写入初始密码文件，请用 -reset-password %s 重置密码。%w", username, username, err)
	}
	log.Printf("已创建初始管理员 %s，初始密码保存在 %s （请登录后立即修改并删除该文件）", username, f)
	return nil
}

func registerRoutes(api *gin.RouterGroup) {
	api.GET("/site", handleSite)
	api.GET("/auth/captcha", limitByIP, handleCaptcha)
	api.POST("/auth/login", limitByIP, handleLogin)
	api.POST("/auth/register", limitByIP, handleRegister)
	api.Any("/guest/pay/notify/:no", handlePayNotify)
	api.POST("/guest/telegram/webhook", handleTelegramWebhook)
	api.POST("/node/sync", handleNodeSync)
	api.POST("/node/check-origin", handleCheckOrigin)
	api.POST("/node/check-backup", handleBackupCheck)
	api.POST("/node/uninstall_result", handleNodeUninstallResult)
	api.GET("/node/ws", handleNodeWS)
	// 浏览器的 WebSocket 不能带 Authorization 头，终端接口在连接后的第一条消息里鉴权
	api.GET("/admin/terminal/:id", handleAdminTerminal)
	registerOpenRoutes(api)

	u := api.Group("", authRequired, limitByUser)
	u.POST("/auth/logout", handleLogout)
	u.GET("/user/me", handleMe)
	u.POST("/user/password", handleChangePassword)
	u.GET("/user/stats", handleUserStats)
	u.GET("/groups", handleListGroupsPublic)
	u.GET("/user/egress", handleListMyEgress)
	u.POST("/user/egress", handleCreateMyEgress)
	u.PUT("/user/egress/:id", handleEditMyEgress)
	u.POST("/user/egress/:id/token", handlePersonalToken)
	u.POST("/user/egress/actions/:action", handlePersonalBatch)
	u.DELETE("/user/egress/:id", handleDeleteMyEgress)
	u.GET("/shop", handleShop)
	u.POST("/shop/buy", handleBuyPlan)
	u.POST("/shop/renew", handleRenew)
	u.POST("/shop/redeem", handleRedeem)
	u.POST("/shop/recharge", handleRecharge)
	u.GET("/orders", handleMyOrders)
	u.GET("/user/invite", handleMyInvite)
	u.POST("/user/telegram/bind", handleTelegramBind)
	u.POST("/user/telegram/unbind", handleTelegramUnbind)
	u.POST("/user/push", handleSetPush)
	u.GET("/status", handleStatus)
	u.POST("/user/looking_glass", handleLookingGlass)
	u.GET("/user/probe_api", handleGetProbeAPI)
	u.POST("/user/probe_api/reset", handleResetProbeAPI)
	u.DELETE("/user/probe_api", handleDisableProbeAPI)
	u.POST("/user/auto_renew", handleAutoRenew)
	u.GET("/rules", handleListRules)
	u.POST("/rules", handleCreateRule)
	u.POST("/rules/batch", handleBatchRules)
	u.POST("/rules/batch_action", handleBatchAction)
	u.POST("/rules/:id/diagnose", handleDiagnose)
	u.GET("/rulegroups", handleListRuleGroups)
	u.POST("/rulegroups", handleSaveRuleGroup)
	u.PUT("/rulegroups/:id", handleSaveRuleGroup)
	u.DELETE("/rulegroups/:id", handleDeleteRuleGroup)
	u.PUT("/rules/:id", handleUpdateRule)
	u.DELETE("/rules/:id", handleDeleteRule)

	a := u.Group("/admin", adminRequired)
	a.GET("/stats", handleAdminStats)
	a.GET("/performance", handlePerformanceMode)
	a.PUT("/performance", handleSetPerformanceMode)
	a.GET("/panel", handlePanelWeb)
	a.PUT("/panel/domains", handlePanelWeb)
	a.GET("/ha", handleAdminHA)
	a.GET("/users", handleAdminListUsers)
	a.POST("/users", handleAdminCreateUser)
	a.PUT("/users/:id", handleAdminUpdateUser)
	a.POST("/users/:id/adjust", handleAdminAdjustUser)
	a.DELETE("/users/:id", handleAdminDeleteUser)
	a.POST("/users/:id/reset", handleAdminResetTraffic)
	a.POST("/users/:id/password", handleAdminResetPassword)
	a.PUT("/groups/:id/config", handleAdminGroupConfig)
	a.POST("/groups/reset_traffic", handleAdminResetGroupTraffic)
	a.POST("/clean", handleAdminClean)
	a.GET("/orders", handleAdminOrders)
	a.POST("/orders/manual", handleAdminManualOrder)
	a.POST("/orders/delete", handleAdminDeleteOrders)
	a.POST("/users/:id/plan", handleAdminSetUserPlan)
	a.GET("/users/:id/invite", handleAdminUserInvite)
	a.PUT("/push", handleAdminSavePush)
	a.POST("/groups/set_cat", handleAdminSetGroupCat)
	a.GET("/kv/:key", handleAdminGetKV)
	a.GET("/node_address", handleAdminNodeAddress)
	a.PUT("/node_address", handleAdminNodeAddress)
	a.PUT("/kv/:key", handleAdminPutKV)
	a.GET("/usergroups", handleAdminListUserGroups)
	a.POST("/usergroups", handleAdminSaveUserGroup)
	a.PUT("/usergroups/:id", handleAdminSaveUserGroup)
	a.DELETE("/usergroups/:id", handleAdminDeleteUserGroup)
	a.GET("/groups", handleAdminListGroups)
	a.POST("/groups", handleAdminCreateGroup)
	a.PUT("/groups/:id", handleAdminUpdateGroup)
	a.DELETE("/groups/:id", handleAdminDeleteGroup)
	a.POST("/groups/:id/token", handleAdminResetGroupToken)
	a.GET("/nodes", handleAdminListNodes)
	a.GET("/routes", handleAdminRoutes)
	a.GET("/scheduling", handleAdminScheduling)
	a.GET("/rollouts", handleRollouts)
	a.POST("/rollouts", handleCreateRollout)
	a.PUT("/rollouts/healing", handleBatchHealing)
	a.POST("/rollouts/:id/control", handleRolloutControl)
	a.GET("/services", handleServices)
	a.PUT("/services/:id/policy", handleServicePolicy)
	a.POST("/services/:id/actions", handleServiceAction)
	a.GET("/operations", handleAdminOperations)
	a.PUT("/operations/policy", handleOperationPolicy)
	a.GET("/operations/reports", handleQualityReport)
	a.GET("/history/catalog", handleHistoryCatalog)
	a.GET("/history", handleAdminHistory)
	a.GET("/incidents", handleAdminIncidents)
	a.PUT("/nodes/:id/capacity", handleAdminNodeCapacity)
	a.DELETE("/nodes/:id", handleAdminDeleteNode)
	a.POST("/nodes/delete_offline", handleAdminDeleteOfflineNodes)
	a.POST("/nodes/:id/upgrade", handleAdminUpgradeNode)
	a.POST("/nodes/:id/uninstall", handleAdminUninstallNode)
	a.POST("/nodes/upgrade_all", handleAdminUpgradeAllNodes)
	a.GET("/update", handleAdminUpdateInfo)
	a.POST("/update", handleAdminUpdateApply)
	a.PUT("/nodes/:id/weight", handleAdminNodeWeight)
	a.PUT("/nodes/:id/note", handleAdminNodeNote)
}
