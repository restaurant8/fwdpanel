# fwdpanel 0.9.7-dev 配置与兼容说明

## 升级与兼容

先备份数据库。建议面板、出口和入口使用同一版本。请勿直接连接其他产品的数据库或混用不同产品的面板和节点。

| 项目 | 本版本的处理 |
| --- | --- |
| 清理命令 | `-clean 1` 清除关联设备组已不存在的规则。`-clean 2` 只清空面板指定的权重，节点的启动权重仍保留。可附加 `-dry-run` 查看影响数。清理过期账号仍是管理页的独立操作。 |
| 导入导出 | 支持每行一个 JSON 对象、旧数组、`#` 格式和随机端口。按当前用户的分组名匹配或创建，母规则在子规则前导入。批量导入允许部分成功，请核对逐条错误。 |
| 私钥保护 | 默认省略自有证书及私钥，标记 `requires_tls_key`。需补齐 `tls.cert`、`tls.key` 并去除标记才能导入。含私钥导出只能保存在可信位置。不会自动降级到明文。 |
| TLS | 证书支持 PEM 文本和逐行数组。入口校验 SNI。直连或最后一跳可开启 `origin_tls`，`origin_name` 可指定验证的服务器名，默认采用目标主机。回源验证系统信任链。入站自签证书与回源验证分开。 |
| 响应处理 | `shape` 为数字数组。1 检查旧版 TLS ServerHello，2 拒绝 TLS 记录，3 拒绝 HTTP/1 非 101 状态，4 拒绝 HTTP/1 的 101 状态，2000 跳过 IPv6 来源。当前做首个响应头的有限识别，不能保证覆盖分片握手、封装协议或所有非标准流量。 |
| 分组权限 | `reverse_group` 及母规则 UID 使用 0 加排除列表。`0,7` 的含义为除 7 外的所有普通用户，升级前请复核原有母规则授权。此解释来自文档对 IPv6 组语法的引用，仍需官方样本核对。 |
| 出口 | 新建和编辑的链式出口要求 2 至 3 跳，默认仅第一段复用。主组全故障时直接选择备用组。主动探测主备出口及使用故障转移策略的多目标，连接失败按连续次数和冷却时间处理。 |
| 传输 | HTTP 采用标准 CONNECT，WS 采用标准 WebSocket，两者为明文传输。普通正向出口在支持时使用 Pion DTLS 数据报。入口或出口设置 `udp_over_tcp` 可使用流式分帧。链式、反向、固定地址和未上报 UDP 能力的出口组沿用分帧。 |
| 同步和流量 | 控制连接稳定后每 20 秒同步，10 秒心跳。未连上控制通道时 10 秒同步。变更通过 WebSocket 通知节点重新拉取。流量通过有界队列依次提交数据库事务，失败时节点恢复增量。仪表盘显示待写入、处理中和累计失败数。 |
| 站点及管理 | 开放注册时可启用一次性图形验证码。透明主题支持横屏、竖屏和明暗模式。设备组、用户组、套餐排序自动保存，支付通道排序随支付设置一起保存。安装命令明确标明从当前面板下载。 |
| 探针 | 启用离线记录保留期后，设备组覆盖全局，全局覆盖启动参数。0 表示保留，正值最低 600 秒，每小时清理一次。Linux 默认按默认路由选网卡，无结果回退到非回环网卡，可用 `COUNT_INTERFACE` 指定。 |

## 配置与运行

面板与节点请分别使用自己的工作目录。两者默认都读取当前目录的 `config.yml`。面板命令行参数优先于 YAML。下例仅供本机启动使用。

```yaml
database-path: sqlite3://panel.db
listen: 127.0.0.1:8080
disable-queue: false
disable-gzip: false
offline-node-time: 20
offline-node-retention-time: 86400
default-rate-limit:
  rate: 5
  limit: 5
```

面板还支持 `tls-cert` 和 `tls-key`、`html-path`、`user-rate-limit`、`max-open-connection` 与 `max-idle-connection`。连接池设置适用于 MySQL 和 PostgreSQL，SQLite 保留单连接。

节点支持 `base-url`、`token`、`is-outbound`、`connect-host`、`default-weight`、`ws-port`、`tls-port`、`udp-port`、`rev-port` 以及相应的 `connect-` 对外端口。HTTP 复用 WS 的端口配置。显式传入 `-u` 和 `-t` 时跳过节点 YAML。入口工作目录的 `group.json` 在启动时读取，通过同步接口按字段覆盖本节点的入口设置，不改写设备组。需使用新版面板。例子如下。

```json
{"reverse_group":[0,7],"max_fail":3,"fail_timeout_sec":30,"udp_over_tcp":true}
```

构建使用 Go 1.27.4 或更高版本以及 Node.js 22。运行 `bash scripts/build.sh` 后，`bin/` 有本机程序，`release/` 有两种 CPU 架构的 Linux 包。运行 `python3 scripts/demo-local.py` 可启动或复用本机演示。结束前台进程用 Ctrl+C。已运行时请勿重复启动。

项目提供 `compose.yaml` 与 `deploy/panel.Dockerfile`。构建发布包后，使用 `docker compose up -d --build` 运行容器版面板，默认仅在本机暴露 8080。与现有演示并行时请设置 `PANEL_PORT=18080`。默认将 `./deploy/data` 挂载到容器内 `/opt/backend`，配置文件为该目录中的 `config.yml`。容器中的监听地址应使用 `:8080`。容器版关闭面板自更新，通过重新构建镜像升级。
