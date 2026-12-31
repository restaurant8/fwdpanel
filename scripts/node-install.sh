#!/bin/bash
# 在线运行 bash <(curl -fLSs https://面板地址/download/install.sh) rel_nodeclient "-o -t 对接密钥 -u https://面板地址"
# 离线运行 bash nodeclient_pkg/install.sh -panel https://面板地址 -token 对接密钥
# 终端里直接运行 bash install.sh 可进入向导。S=node2 指定服务名并跳过问答。
# rel_nodeclient update 保留 start.sh 和 env.sh 并升级。
# DOWNLOAD_HOST 可指定本项目的镜像，PFX 可替换 /download/。NO_DOWNLOAD=1 仅使用本地程序。
# DOWNLOAD_MIRRORS 为逗号分隔的镜像根地址，OVERSEAS_HOST 为海外主线路。
# DOWNLOAD_ROUTE=auto 探测可用线路，overseas 优先海外，panel 只访问面板。
# INSTALL_PROXY 用于安装时下载依赖和程序。显式提供 NYA_PROXY 会写入 env.sh，传空串取消通信代理。
# AUTO_INSTALL_DEPS=0 仅检查必需依赖。离线安装始终禁用联网补装。
# CHECK_PANEL=1 在全新在线安装前验证面板连通性。离线部署及已有服务跳过。
# NODE_SHA256 可固定裸程序 SHA256。也可按架构设置 NODE_SHA256_LINUX_AMD64、_AMD64V3、_ARM64。
# 离线升级：NO_DOWNLOAD=1 S=nodeclient bash nodeclient_pkg/install.sh rel_nodeclient update
# 显式传递 -enable-restart 允许面板重启节点进程，-enable-upgrade 允许滚动升级。两项独立且默认关闭。
# 向导里的在线终端默认关闭。非交互安装保持旧版默认值，TERMINAL=0 可禁用。
# OPT=1 和 TOOLS=1 分别启用网络优化、工具安装。
set +x
set -e
umask 077
# 防止继承同名变量的导出属性，把向导输入意外传给子进程。
unset TOKEN REPLY
fail() { echo "$*" >&2; exit 1; }

# BEGIN FWD_INSTALL_DEPS
# 两个安装器都可独立分发。修改后请同步本段并运行 scripts/test-dependencies.py。
fwd_check_host() {
  export -n NYA_PROXY INSTALL_PROXY
  local uid="$EUID" os="${OSTYPE:-}"
  if command -v id >/dev/null; then uid="$(id -u)"; fi
  [ "$uid" = 0 ] || fail "请用 root 运行"
  if command -v uname >/dev/null; then os="$(uname -s)"; fi
  [[ $os == Linux || $os == linux* ]] || fail "仅支持 Linux 主机"
  # 不安装或替换 init。查询管理器本身，兼容存在个别失败单元的主机。
  command -v systemctl >/dev/null && systemctl show --property=Version >/dev/null 2>&1 ||
    fail "需要正在运行的 systemd 和可用的 systemctl，请检查主机环境"
}

fwd_has_ca() {
  local file
  for file in "${CURL_CA_BUNDLE:-}" "${SSL_CERT_FILE:-}" /etc/ssl/certs/ca-certificates.crt \
              /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/cert.pem; do
    if [ -s "$file" ]; then return 0; fi
  done
  return 1
}

# missing 数组由 fwd_install_deps 在本次检查范围内声明。
fwd_find_missing() {
  local cmd core=(uname sha256sum tr mktemp cp chmod mv rm mkdir head od sleep cat)
  if [ "$1" = node ]; then core+=(dirname rmdir sort); fi
  missing=()
  for cmd in "${core[@]}"; do
    if ! command -v "$cmd" >/dev/null; then missing+=(coreutils); break; fi
  done
  command -v grep >/dev/null || missing+=(grep)
  command -v awk >/dev/null || missing+=(gawk)
  if [ "$1" = panel ]; then command -v cmp >/dev/null || missing+=(diffutils); fi
  if [ "$2" = 1 ]; then
    command -v curl >/dev/null || missing+=(curl)
    fwd_has_ca || missing+=(ca-certificates)
    if [ "$1" = panel ]; then
      command -v tar >/dev/null || missing+=(tar)
      command -v gzip >/dev/null || missing+=(gzip)
    fi
  fi
}

fwd_pkg() {
  local -x DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l
  if [ -n "${INSTALL_PROXY:-}" ]; then
    # 仅下载子进程继承代理。部分包管理器的报错会包含代理凭据。
    local -x http_proxy="$INSTALL_PROXY" https_proxy="$INSTALL_PROXY" NO_PROXY= no_proxy=
    local -x HTTP_PROXY="$INSTALL_PROXY" HTTPS_PROXY="$INSTALL_PROXY" ALL_PROXY= all_proxy=
    "$@" >/dev/null 2>&1
  else
    "$@"
  fi
}

fwd_install_deps() {
  local role="$1" online="$2" missing=() error
  if [ -n "${NO_DOWNLOAD:-}" ]; then online=0; fi
  if [ "$online" = 1 ]; then
    [[ -z ${INSTALL_PROXY:-} || $INSTALL_PROXY =~ ^(https?|socks5h?)://[^[:space:][:cntrl:]]+$ ]] ||
      fail "INSTALL_PROXY 只支持 http、https、socks5、socks5h"
  fi
  fwd_find_missing "$role" "$online"
  [ "${#missing[@]}" -gt 0 ] || return 0
  echo "缺少必需软件包：${missing[*]}" >&2
  [ "$online" = 1 ] || fail "离线模式不会联网，请先在本机备齐上述依赖再重试"
  [ "${AUTO_INSTALL_DEPS:-1}" = 1 ] || fail "已关闭自动补装，请手动安装上述依赖，或设置 AUTO_INSTALL_DEPS=1 重试"
  error="补装失败，请检查软件源、安装代理及包管理器锁，或手动安装上述依赖后重试"
  if command -v apt-get >/dev/null; then
    echo "使用 apt-get 补装缺少的依赖..."
    fwd_pkg apt-get update &&
      fwd_pkg apt-get install -y --no-install-recommends --no-remove "${missing[@]}" || fail "$error"
  elif command -v dnf >/dev/null; then
    echo "使用 dnf 补装缺少的依赖..."
    fwd_pkg dnf install -y --setopt=install_weak_deps=False "${missing[@]}" || fail "$error"
  elif command -v yum >/dev/null; then
    echo "使用 yum 补装缺少的依赖..."
    fwd_pkg yum install -y "${missing[@]}" || fail "$error"
  else
    fail "没有找到 apt-get、dnf 或 yum，请手动安装上述依赖后重试"
  fi
  fwd_find_missing "$role" "$online"
  [ "${#missing[@]}" -eq 0 ] || fail "补装后仍缺少依赖，请检查 PATH 和证书库：${missing[*]}"
}
# END FWD_INSTALL_DEPS

fwd_check_host

MODE=install
if [ "${1:-}" = rel_nodeclient ]; then
  shift
  if [ "$#" = 1 ] && [ "$1" = update ]; then
    MODE=upgrade
    shift
  elif [[ ${1:-} == -*[[:space:]]* ]]; then
    # 面板生成的单段参数只按空白拆分。包含空格的名称请用分开的参数传入。
    [[ $1 != *$'\n'* && $1 != *$'\r'* ]] || fail "对接参数不能跨行"
    read -r -a argv <<< "$1"
    shift
    set -- "${argv[@]}" "$@"
  fi
fi

# 同时识别旧版 -panel/-token 和 -u/-t，也兼容 --flag=value。
parse_args() {
  PANEL=""
  TOKEN=""
  ROLE=入口
  TERMINAL_ARG=""
  while [ "$#" -gt 0 ]; do
    case "${1#-}" in
      o | -o | is-outbound | -is-outbound | o=true | -o=true | is-outbound=true | -is-outbound=true) ROLE=出口 ;;
      enable-terminal | -enable-terminal) TERMINAL_ARG=true ;;
      enable-terminal=* | -enable-terminal=*) TERMINAL_ARG="${1#*=}" ;;
      u | -u | panel | -panel | base-url | -base-url) PANEL="${2:-}"; shift ;;
      u=* | -u=* | panel=* | -panel=* | base-url=* | -base-url=*) PANEL="${1#*=}" ;;
      t | -t | token | -token) TOKEN="${2:-}"; shift ;;
      t=* | -t=* | token=* | -token=*) TOKEN="${1#*=}" ;;
    esac
    [ "$#" -eq 0 ] || shift
  done
}
parse_args "$@"

ask() { # 提示语 默认值 -> 用户输入（回车取默认值）
  local a
  IFS= read -r -p "$1" a </dev/tty || fail "未读取到输入，已取消"
  printf '%s' "${a:-$2}"
}
ask_secret() {
  IFS= read -rsp "$1" REPLY </dev/tty || fail "未读取到输入，已取消"
  echo
}
has_service_line() {
  # 补装依赖前就要识别同名服务，此时 grep 可能尚未安装。
  local line
  while IFS= read -r line || [ -n "$line" ]; do
    if [[ $line == $2 ]]; then return 0; fi
  done < "$1"
  return 1
}

# 没有用 S= 指定服务名、又是在终端里运行时进入引导模式；否则不提问
NAME="${S:-}"
GUIDED=0
if [ "$MODE" = upgrade ]; then
  if [ -z "$NAME" ] && [[ $PWD == /opt/* ]]; then NAME="${PWD##*/}"; fi
elif [ -z "$NAME" ] && [ -t 0 ]; then
  GUIDED=1
  echo "===== 节点端安装向导 ====="
  NAME="$(ask '同一台机器的入口和出口须使用不同的服务名。服务名 [nodeclient] ' nodeclient)"
fi
NAME="${NAME:-nodeclient}"
DO_OPT=0
DO_TOOLS=0
case "${OPT:-}" in 1 | y | Y | yes) DO_OPT=1 ;; esac
case "${TOOLS:-}" in 1 | y | Y | yes) DO_TOOLS=1 ;; esac
[[ $NAME =~ ^[A-Za-z0-9_][A-Za-z0-9_-]{0,241}$ ]] || fail "服务名无效，只能含字母、数字、_ 和 -，且不能以 - 开头"
DIR="/opt/$NAME"
UNIT_PATH="/etc/systemd/system/$NAME.service"
[[ ! -L $DIR && ! -L $UNIT_PATH && ! -L /opt/$NAME.uninstall.sh ]] || fail "服务路径不能使用符号链接"
if [ -e "$DIR" ] || [ -e "$UNIT_PATH" ]; then
  [[ -f $UNIT_PATH && -f $DIR/start.sh ]] ||
    fail "同名服务或目录不属于本项目，请换一个服务名"
  for file in start.sh env.sh nodeclient panel.url; do
    [[ ! -L $DIR/$file && ( ! -e $DIR/$file || -f $DIR/$file ) ]] || fail "服务文件必须是普通文件"
  done
  has_service_line "$UNIT_PATH" "ExecStart=$DIR/start.sh" &&
    has_service_line "$DIR/start.sh" 'exec ./nodeclient *' ||
    fail "同名服务或目录不属于本项目，请换一个服务名"
elif systemctl cat "$NAME.service" >/dev/null 2>&1; then
  fail "已存在其他同名服务，请换一个服务名"
fi

# 先确定离线模式，再进行依赖检查。找不到包内程序时禁止回退到联网安装。
SELF_DIR="${BASH_SOURCE[0]}"
if [[ $SELF_DIR == */* ]]; then SELF_DIR="${SELF_DIR%/*}"; else SELF_DIR=.; fi
SELF_DIR="$(CDPATH= cd -- "${SELF_DIR:-/}" 2>/dev/null && pwd -P || true)"
LOCAL=""
ONLINE=0
if [[ -n $SELF_DIR && $SELF_DIR != "$DIR" && -f $SELF_DIR/nodeclient ]]; then
  LOCAL="$SELF_DIR/nodeclient"
elif [[ -n $SELF_DIR && ( -e $SELF_DIR/ARCH || -L $SELF_DIR/ARCH ) ]]; then
  fail "离线包缺少 nodeclient，请重新解压"
elif [ -n "${NO_DOWNLOAD:-}" ]; then
  if [ -f ./nodeclient ]; then LOCAL=./nodeclient
  elif [ -f "$DIR/nodeclient" ]; then LOCAL="$DIR/nodeclient"
  else fail "NO_DOWNLOAD 已设置，未找到本地 nodeclient"; fi
else
  ONLINE=1
fi

if [ "$MODE" = install ] && [ -f "$DIR/start.sh" ] && [ "$GUIDED" = "1" ]; then
  echo "检测到已经安装了 $NAME。"
  echo "  u) 保留启动参数，升级程序"
  echo "  r) 重新安装（用这次命令里的参数覆盖配置）"
  echo "  q) 取消"
  case "$(ask '请选择 [u/r/q]，默认 u: ' u)" in
    u) MODE=upgrade ;;
    r) MODE=install ;;
    *) echo "已取消"; exit 0 ;;
  esac
fi
if [ "$MODE" = upgrade ]; then
  [ -f "$DIR/start.sh" ] || fail "未找到待升级的节点服务，请用 S 指定服务名"
elif [ "$GUIDED" = 1 ] && [ "$#" = 0 ]; then
  # 面板复制的命令已经带了角色、地址、密钥和代理选项，无需再次询问。
  selection="$(ask '设备组类型（1 入口，2 出口）[1] ' 1)"
  case "$selection" in
    1) ;;
    2) ROLE=出口; set -- -o ;;
    *) fail "请选择 1 或 2，已取消" ;;
  esac
  PANEL="$(ask '面板通信地址（含 https://） ' '')"
  ask_secret '设备组对接密钥（隐藏输入） '
  TOKEN="$REPLY"
  set -- "$@" -t "$TOKEN" -u "$PANEL"
  if [ "$ONLINE" = 1 ] && [ -z "${INSTALL_PROXY+x}" ]; then
    ask_secret '安装代理（HTTP、HTTPS 或 SOCKS5，隐藏输入，回车跳过） '
    INSTALL_PROXY="$REPLY"
  fi
  if [ -z "${NYA_PROXY+x}" ]; then
    ask_secret '节点通信代理（保存到 env.sh，隐藏输入，回车保持原设置） '
    if [ -n "$REPLY" ]; then NYA_PROXY="$REPLY"; fi
  fi
  unset REPLY
fi
if [ "$MODE" = install ]; then
  [[ $PANEL =~ ^https?://[^[:space:][:cntrl:]]+$ && $PANEL != *@* ]] || fail "请用 -u 或 -panel 指定完整面板地址"
  [[ -n $TOKEN && $TOKEN != -* ]] || fail "缺少 -t 或 -token 对接密钥"
  case "${TERMINAL:-}" in
    '') ;;
    1 | y | Y | yes | YES | true | TRUE) TERMINAL=1 ;;
    0 | n | N | no | NO | false | FALSE)
      TERMINAL=0
      case "$TERMINAL_ARG" in
        '' | 0 | f | F | false | False | FALSE) ;;
        *) fail "TERMINAL 已禁用在线终端，不能同时指定 -enable-terminal" ;;
      esac ;;
    *) fail "请用 TERMINAL=0 禁用在线终端或 TERMINAL=1 启用" ;;
  esac
fi
if [ -n "${NYA_PROXY:-}" ]; then
  [[ $NYA_PROXY =~ ^(https?|socks5h?|ss|trojan|tuic)://[^[:space:][:cntrl:]]+$ ]] ||
    fail "NYA_PROXY 无效，请提供支持的通信代理链接"
fi

if [ "$GUIDED" = 1 ]; then
  if [ "$MODE" = install ]; then
    echo "即将安装${ROLE}节点 $NAME 到 $DIR"
    if [[ -z ${TERMINAL:-} && -z $TERMINAL_ARG ]]; then
      selection="$(ask '允许面板管理员通过在线终端以 root 执行命令？[y/N] ' n)"
      case "$selection" in
        y|Y|yes|YES) TERMINAL=1 ;;
        n|N|no|NO) TERMINAL=0 ;;
        *) fail "请输入 y 或 n，已取消" ;;
      esac
    fi
  else
    echo "即将升级 $NAME，保留启动参数。"
  fi
  if [ "$ONLINE" = 0 ]; then
    echo "使用本地程序，安装器不会联网补装依赖。"
  else
    if [ -n "${INSTALL_PROXY:-}" ]; then echo "安装代理已设置，仅用于本次下载。"; fi
    if [ "${AUTO_INSTALL_DEPS:-1}" = 1 ]; then echo "如缺少必需软件包，将使用系统包管理器补装。"; fi
  fi
  if [ -n "${NYA_PROXY:-}" ]; then echo "本次通信代理将保存到 $DIR/env.sh。"
  elif [ "${NYA_PROXY+x}" = x ]; then echo "将清除安装器保存的通信代理。"
  elif [ -f "$DIR/env.sh" ]; then echo "保留节点原有的通信代理设置。"; fi
  selection="$(ask '确认继续？[Y/n] ' y)"
  case "$selection" in
    y|Y|yes|YES) ;;
    *) echo "已取消"; exit 0 ;;
  esac
fi

fwd_install_deps node "$ONLINE"
if [ "$MODE" = upgrade ]; then
  if [ -s "$DIR/panel.url" ]; then
    read -r PANEL < "$DIR/panel.url"
  else
    # 只读取旧安装器写入的简单地址，不执行原启动脚本。
    read -r -a argv <<< "$(grep '^exec ./nodeclient ' "$DIR/start.sh")"
    parse_args "${argv[@]}"
  fi
fi

if [ "$MODE" = install ]; then
  # 多个节点可以共用组密钥，显式设置的节点 ID 必须独立。
  if [ -n "${UUID:-}" ]; then
    [[ $UUID =~ ^[a-zA-Z0-9_.-]+$ ]] || fail "UUID 格式无效"
    for start in /opt/*/start.sh; do
      [ -f "$start" ] && [ "$start" != "$DIR/start.sh" ] && grep -q '^exec ./nodeclient ' "$start" || continue
      other="${start%/*}"
      if grep -Fqx -e "export UUID=$UUID" -e "UUID=$UUID" "$start" "$other/env.sh" 2>/dev/null ||
         grep -Fqx -- "$UUID" "$other/node_id" 2>/dev/null; then
        fail "与已有服务 ${other##*/} 的节点 ID 重复，请更换 UUID"
      fi
    done
  fi
fi

install_tools() {
  local pkgs="wget curl htop iftop nload psmisc nano screen unzip net-tools"
  echo "正在安装常用工具..."
  if command -v apt-get >/dev/null; then
    apt-get update -y || true
    DEBIAN_FRONTEND=noninteractive apt-get install -y $pkgs mtr-tiny dnsutils || true
  elif command -v dnf >/dev/null; then
    dnf install -y --skip-broken $pkgs mtr bind-utils || true
  elif command -v yum >/dev/null; then
    yum install -y --skip-broken $pkgs mtr bind-utils || true
  else
    echo "没有找到 apt/dnf/yum，跳过安装常用工具"
  fi
}

SYSCTL_FILE=/etc/sysctl.d/99-fwdnode.conf
optimize_system() {
  echo "正在优化系统网络参数..."
  {
    echo "# 由节点端安装脚本生成。删除此文件并重启系统即可恢复默认值。"
    # BBR 需要内核 4.9+；内核不支持时不写这两行，其余参数照常生效
    modprobe tcp_bbr 2>/dev/null || true
    if grep -qw bbr /proc/sys/net/ipv4/tcp_available_congestion_control 2>/dev/null; then
      echo "net.core.default_qdisc = fq"
      echo "net.ipv4.tcp_congestion_control = bbr"
    else
      echo "当前内核不支持 BBR，跳过拥塞控制设置" >&2
    fi
    cat <<'CONF'
# TCP 行为
net.ipv4.tcp_no_metrics_save = 1
net.ipv4.tcp_slow_start_after_idle = 0
net.ipv4.tcp_ecn = 0
net.ipv4.tcp_frto = 0
net.ipv4.tcp_mtu_probing = 0
net.ipv4.tcp_rfc1337 = 1
net.ipv4.tcp_sack = 1
net.ipv4.tcp_window_scaling = 1
net.ipv4.tcp_moderate_rcvbuf = 1
net.ipv4.tcp_timestamps = 1
net.ipv4.tcp_tw_reuse = 1
# 缓冲区（最大 16MB，由内核按连接自动调节）
net.ipv4.tcp_rmem = 4096 65536 16777216
net.ipv4.tcp_wmem = 4096 65536 16777216
net.core.rmem_max = 16777216
net.core.wmem_max = 16777216
net.ipv4.udp_rmem_min = 8192
net.ipv4.udp_wmem_min = 8192
# 连接队列与端口范围
net.ipv4.ip_local_port_range = 1024 65535
net.ipv4.tcp_max_syn_backlog = 4096
net.core.somaxconn = 4096
net.core.netdev_max_backlog = 16384
# 文件句柄
fs.file-max = 6553560
CONF
  } > "$SYSCTL_FILE"
  # -e: 个别参数在当前内核或容器里不存在时跳过，不中断
  sysctl -e -p "$SYSCTL_FILE" || true
  echo "tcp_congestion_control: $(cat /proc/sys/net/ipv4/tcp_congestion_control 2>/dev/null)"
  echo "参数已写入 $SYSCTL_FILE，重启后仍然生效。"
}

case "$(uname -m)" in
  x86_64 | amd64)
    ARCH=linux_amd64
    # 支持 AVX2 等指令的新 CPU 用 v3 版本
    if ! grep -Fq 'Intel Core Processor (Broadwell)' /proc/cpuinfo &&
       grep -qw avx2 /proc/cpuinfo && grep -qw bmi2 /proc/cpuinfo && grep -qw fma /proc/cpuinfo; then
      ARCH=linux_amd64v3
    fi
    ;;
  aarch64 | arm64) ARCH=linux_arm64 ;;
  *) echo "不支持的架构: $(uname -m)"; exit 1 ;;
esac

# 只匹配一个确切文件名，不用远程清单里的路径打开其它本地文件。
manifest_digest() {
  awk -v target="$2" '
    $2 == target || $2 == "*" target { count++; if (NF != 2) bad=1; sum=$1 }
    END { if (count != 1 || bad) exit 1; print sum }' "$1"
}
verify_digest() {
  local digest
  [[ $2 =~ ^[[:xdigit:]]{64}$ ]] || return 1
  digest="$(sha256sum < "$1")" || return 1
  [[ ${digest%% *} == "$(printf %s "$2" | tr A-F a-f)" ]]
}
download_curl() {
  # 不读 .curlrc，不把代理凭据放进参数或日志。未指定安装代理时沿用 curl 原生环境。
  if [ -n "${INSTALL_PROXY:-}" ]; then
    local -x http_proxy="$INSTALL_PROXY" https_proxy="$INSTALL_PROXY" NO_PROXY= no_proxy=
  fi
  curl -q -fgLs --proto '=http,https' --proto-redir "$REDIRECT" --max-redirs 4 "$@"
}
fetch_file() {
  download_curl --connect-timeout 6 --max-time 120 --retry 2 --retry-delay 1 --retry-connrefused \
    --retry-max-time 135 --max-filesize "$3" -o "$2" "$1" 2>/dev/null
}
add_source() {
  local item root="${1%/}"
  [[ $root =~ ^https?://[^[:space:][:cntrl:]@?#\\]+$ ]] || fail "请检查下载地址，不要带代理凭据或查询参数"
  [[ $PANEL != https://* || $root == https://* ]] || fail "HTTPS 面板需要 HTTPS 镜像"
  for item in "${SOURCES[@]}"; do [ "$item" != "$root" ] || return 0; done
  SOURCES+=("$root")
  [ "${#SOURCES[@]}" -le 8 ] || fail "下载地址最多配置 8 个"
}
download_node() {
  local filename="nodeclient_$ARCH" route="${DOWNLOAD_ROUTE:-auto}" primary="${DOWNLOAD_HOST:-$PANEL}"
  local prefix="${PFX:-/download/}" expected="$PIN" i root elapsed order=() mirrors=()
  local SOURCES=() REDIRECT='=https'
  # panel.url 和 start.sh 记录的是安装时的地址。迁移后旧域名可能已经让出，
  # 不执行环境脚本，也不把未校验的本地迁移记录当作程序下载源。
  if [ "$MODE" = upgrade ]; then
    if [[ -e $DIR/node_id.panel || -L $DIR/node_id.panel || -e $DIR/node_id.fallback || -L $DIR/node_id.fallback || -n ${NODE_PANEL_URL:-} ]] ||
       grep -qE 'NODE_PANEL_URL|[ -]-?id-file[ =]' "$DIR/start.sh" "$DIR/env.sh" 2>/dev/null; then
      [[ ${DOWNLOAD_HOST:-} == https://* ]] ||
        fail "节点通信地址已调整，请重新复制面板升级命令，或显式设置当前 HTTPS 地址 DOWNLOAD_HOST，也可离线升级"
    fi
    if [ -n "${DOWNLOAD_HOST:-}" ]; then
      [[ $PANEL != https://* || $DOWNLOAD_HOST == https://* ]] || fail "HTTPS 面板需要 HTTPS 下载地址"
      PANEL="$DOWNLOAD_HOST"
    fi
  fi
  [[ $prefix =~ ^/[A-Za-z0-9._/-]*$ && $prefix != *..* ]] || fail "PFX 需为站内路径"
  prefix="${prefix%/}"
  case "$route" in
    panel) primary="$PANEL"; add_source "$primary" ;;
    auto|overseas)
      if [ "$route" = overseas ]; then
        [ -n "${OVERSEAS_HOST:-}" ] || fail "请先设置 OVERSEAS_HOST"
        add_source "$OVERSEAS_HOST"
      fi
      [[ ${DOWNLOAD_MIRRORS:-} != *$'\n'* ]] || fail "镜像地址不能跨行"
      IFS=, read -r -a mirrors <<< "${DOWNLOAD_MIRRORS:-}"
      for root in "${mirrors[@]}"; do add_source "$root"; done
      add_source "$primary"
      if [ -n "${OVERSEAS_HOST:-}" ]; then add_source "$OVERSEAS_HOST"; fi
      ;;
    *) fail "DOWNLOAD_ROUTE 支持 auto、overseas 或 panel" ;;
  esac

  # 备选线路只提供文件。所有候选都必须通过同一份来自面板或指定主站的校验值。
  if [ -z "$expected" ]; then
    if [[ $primary == http://* ]]; then
      REDIRECT='=http,https'
      echo "警告：明文主站的校验清单无法验证来源，建议指定 NODE_SHA256 或使用 HTTPS" >&2
    fi
    fetch_file "${primary%/}$prefix/SHA256SUMS" "$STAGE/SHA256SUMS" 65536 ||
      fail "无法获取主站 SHA256SUMS，请检查安装代理或提供 NODE_SHA256"
    expected="$(manifest_digest "$STAGE/SHA256SUMS" "$filename")" || fail "主站校验清单缺失或重复"
  fi
  [[ $expected =~ ^[[:xdigit:]]{64}$ ]] || fail "节点程序 SHA256 格式无效"

  if [ "$route" = auto ] && [ "${#SOURCES[@]}" -gt 1 ]; then
    # 并行探测响应时间。未支持 HEAD 的线路排在最后，仍可作为备用。
    echo "正在探测 ${#SOURCES[@]} 条下载线路..."
    for i in "${!SOURCES[@]}"; do
      (
        REDIRECT='=https'
        [[ ${SOURCES[i]} != http://* ]] || REDIRECT='=http,https'
        elapsed="$(download_curl --head --connect-timeout 3 --max-time 5 -o /dev/null \
          -w '%{time_total}' "${SOURCES[i]}$prefix/$filename" 2>/dev/null)" || elapsed=99
        printf '%s %s\n' "$elapsed" "$i" > "$STAGE/probe.$i"
      ) &
    done
    wait
    while read -r elapsed i; do order+=("$i"); done < <(LC_ALL=C sort -n "$STAGE"/probe.*)
  else
    order=("${!SOURCES[@]}")
  fi
  for i in "${order[@]}"; do
    REDIRECT='=https'
    [[ ${SOURCES[i]} != http://* ]] || REDIRECT='=http,https'
    echo "正在下载节点端 ($ARCH，线路 $((i+1))) ..."
    if ! fetch_file "${SOURCES[i]}$prefix/$filename" "$STAGE/nodeclient" 134217728; then
      echo "线路 $((i+1)) 下载失败" >&2
    elif verify_digest "$STAGE/nodeclient" "$expected"; then
      return 0
    else
      echo "线路 $((i+1)) 的文件未通过 SHA256 校验" >&2
    fi
  done
  fail "所有下载线路均失败，请检查安装代理、镜像版本或改用离线部署"
}

# 离线包可能有意选择通用 amd64，即使本机支持 v3 也按包的架构核对固定值。
if [ -n "$LOCAL" ] && [ -f "${LOCAL%/*}/ARCH" ]; then
  read -r pkg_arch < "${LOCAL%/*}/ARCH" || fail "无法读取离线包架构"
  [[ $pkg_arch == "$ARCH" || ( $ARCH == linux_amd64v3 && $pkg_arch == linux_amd64 ) ]] ||
    fail "离线包架构与当前主机不兼容"
  ARCH="$pkg_arch"
fi
case "$ARCH" in
  linux_amd64) PIN="${NODE_SHA256_LINUX_AMD64:-}" ;;
  linux_amd64v3) PIN="${NODE_SHA256_LINUX_AMD64V3:-}" ;;
  linux_arm64) PIN="${NODE_SHA256_LINUX_ARM64:-}" ;;
esac
PIN="${NODE_SHA256:-$PIN}"
if [ -n "${NODE_SHA256_LINUX_AMD64:-}${NODE_SHA256_LINUX_AMD64V3:-}${NODE_SHA256_LINUX_ARM64:-}" ] && [ -z "$PIN" ]; then
  fail "缺少 $ARCH 的固定 SHA256"
fi

mkdir -p /opt
STAGE="$(mktemp -d /opt/.nodeclient.XXXXXXXX)"
trap 'rm -rf "$STAGE"' EXIT
if [ -n "$LOCAL" ]; then
  echo "使用本地程序（离线部署）"
  [[ -f $LOCAL && ! -L $LOCAL ]] || fail "离线程序必须是普通文件"
  cp "$LOCAL" "$STAGE/nodeclient"
  sumfile="${LOCAL%/*}/SHA256SUMS"
  if [ -f "$sumfile" ]; then
    verify_digest "$STAGE/nodeclient" "$(manifest_digest "$sumfile" nodeclient)" || fail "离线程序 SHA256 校验失败"
    if [ -f "${LOCAL%/*}/ARCH" ]; then
      verify_digest "${LOCAL%/*}/ARCH" "$(manifest_digest "$sumfile" ARCH)" || fail "离线架构标记校验失败"
      verify_digest "${LOCAL%/*}/install.sh" "$(manifest_digest "$sumfile" install.sh)" || fail "离线脚本校验失败"
    fi
  elif [ -z "$PIN" ]; then
    fail "缺少离线 SHA256SUMS，请提供已核实的 NODE_SHA256"
  fi
  if [ -n "$PIN" ]; then
    verify_digest "$STAGE/nodeclient" "$PIN" || fail "离线程序与固定 SHA256 不符"
  fi
  if [ "$DO_TOOLS" = 1 ]; then echo "离线部署跳过联网安装工具"; fi
else
  if [ "$DO_TOOLS" = 1 ]; then
    if [ -n "${INSTALL_PROXY:-}" ]; then
      echo "已设置安装代理，跳过非必需工具安装"
    else
      install_tools
    fi
  fi
  download_node
fi
# 在停服前先排除空文件、错误页、错误架构等常见问题。
[[ $(head -c 4 "$STAGE/nodeclient") == $'\177ELF' ]] || fail "安装文件不是 Linux 程序"
MACHINE="$(od -An -tu2 -j18 -N2 "$STAGE/nodeclient" | tr -d '[:space:]')"
case "$ARCH:$MACHINE" in
  linux_arm64:183 | linux_amd64:62 | linux_amd64v3:62) ;;
  *) fail "安装文件与本机架构不匹配" ;;
esac
chmod 700 "$STAGE/nodeclient"
# 不在安装器中读取旧的 env.sh。已有服务可能有自己的代理设置。
if [ "${CHECK_PANEL:-}" = 1 ] && [ -z "$LOCAL" ] && [ "$MODE" = install ] && [ ! -e "$DIR" ]; then
  # 同 systemd 服务一样，只注入本次明确保存的通信代理，不继承安装终端的临时代理。
  (unset http_proxy HTTP_PROXY https_proxy HTTPS_PROXY ALL_PROXY all_proxy
   export NYA_PROXY
   "$STAGE/nodeclient" -check-panel "$@") || fail "面板检查失败，尚未安装节点"
fi
if [ "$MODE" = install ]; then
  # 启动参数写进 start.sh，以后要改参数就改这个文件再重启服务
  {
    echo '#!/bin/bash'
    echo 'cd "$(dirname "$0")"'
    [ -z "${UUID:-}" ] || printf 'export UUID=%q\n' "$UUID"
    echo '[ ! -e ./env.sh ] || . ./env.sh || exit 1'
    printf 'exec ./nodeclient'
    printf ' %q' "$@"
    # 非交互模式沿用旧版默认值。向导和面板的明确选择优先。
    if [[ ${TERMINAL:-1} = 1 && -z $TERMINAL_ARG ]]; then printf ' -enable-terminal'; fi
    echo
  } > "$STAGE/start.sh"
  chmod 700 "$STAGE/start.sh"
  printf '%s\n' "$PANEL" > "$STAGE/panel.url"
fi

cat > "$STAGE/unit" <<UNIT
[Unit]
Description=forward panel node client ($NAME)
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=60
StartLimitBurst=6

[Service]
ExecStart=$DIR/start.sh
WorkingDirectory=$DIR
Restart=always
RestartSec=3
LimitNOFILE=999999

[Install]
WantedBy=multi-user.target
UNIT
chmod 644 "$STAGE/unit"

cat > "$STAGE/uninstall" <<UN
#!/bin/bash
systemctl disable --now $NAME 2>/dev/null
rm -f /etc/systemd/system/$NAME.service
systemctl daemon-reload
rm -rf $DIR /opt/$NAME.uninstall.sh
echo "已卸载 $NAME"
UN
chmod 700 "$STAGE/uninstall"

# 只更新安装器自己管理的行，用户的环境文件不在安装器中执行。
if [ "${NYA_PROXY+x}" = x ]; then
  if [ -f "$DIR/env.sh" ]; then
    awk '!/^(export NYA_PROXY=|unset NYA_PROXY).* # fwdpanel-managed-proxy$/' "$DIR/env.sh" > "$STAGE/env.sh"
  fi
  if [ -n "$NYA_PROXY" ]; then
    printf 'export NYA_PROXY=%q # fwdpanel-managed-proxy\n' "$NYA_PROXY" >> "$STAGE/env.sh"
  else
    echo 'unset NYA_PROXY # fwdpanel-managed-proxy' >> "$STAGE/env.sh"
  fi
  bash -n "$STAGE/env.sh" 2>/dev/null || fail "env.sh 语法错误，已保留现有配置"
elif [ ! -e "$DIR/env.sh" ]; then
  : > "$STAGE/env.sh"
fi

# 下载、校验和所有备份均在停服前完成。普通升级保留原启动脚本、服务和用户设置。
files=(nodeclient)
dest=("$DIR/nodeclient")
if [ -e "$STAGE/env.sh" ]; then
  chmod 600 "$STAGE/env.sh"
  files+=(env.sh)
  dest+=("$DIR/env.sh")
fi
if [ "$MODE" = install ]; then
  files+=(start.sh panel.url unit uninstall)
  dest+=("$DIR/start.sh" "$DIR/panel.url" "$UNIT_PATH" "/opt/$NAME.uninstall.sh")
fi
for i in "${!files[@]}"; do
  if [ -e "${dest[i]}" ]; then
    [ -f "${dest[i]}" ] || fail "安装目标不是普通文件"
    cp -p "${dest[i]}" "$STAGE/old.${files[i]}"
  fi
done
existing=0 active=0 enabled=0
if [ -f "$UNIT_PATH" ]; then
  existing=1
  if systemctl is-active --quiet "$NAME.service"; then active=1; fi
  if systemctl is-enabled --quiet "$NAME.service"; then enabled=1; fi
fi
restore_node() {
  local rc=$? failed=0 i
  trap - EXIT INT TERM HUP
  set +e
  systemctl stop "$NAME.service" 2>/dev/null
  if [ "$enabled" = 0 ]; then systemctl disable "$NAME.service" 2>/dev/null; fi
  for i in "${!files[@]}"; do
    if [ -f "$STAGE/old.${files[i]}" ]; then
      cp -p "$STAGE/old.${files[i]}" "${dest[i]}" || failed=1
    else
      rm -f "${dest[i]}" || failed=1
    fi
  done
  systemctl daemon-reload || failed=1
  if [ "$enabled" = 1 ]; then systemctl enable "$NAME.service" || failed=1; fi
  if [ "$active" = 1 ]; then
    systemctl restart "$NAME.service" && sleep 2 && systemctl is-active --quiet "$NAME.service" || failed=1
  fi
  if [ "$existing" = 0 ]; then rmdir "$DIR" 2>/dev/null || failed=1; fi
  if [ "$failed" = 0 ]; then
    rm -rf "$STAGE"
    echo "已撤销本次安装变更，原配置和程序已恢复" >&2
  else
    echo "恢复未完成，请检查 $DIR、备份 $STAGE 和 journalctl -u $NAME.service" >&2
  fi
  exit "$rc"
}
if [ "$existing" = 1 ]; then systemctl stop "$NAME.service"; fi
trap restore_node EXIT
trap 'exit 130' INT TERM HUP
mkdir -p "$DIR"
for i in "${!files[@]}"; do mv -f "$STAGE/${files[i]}" "${dest[i]}"; done
chmod 600 "$DIR/env.sh"
systemctl daemon-reload
systemctl enable --now "$NAME"
sleep 2
systemctl is-active --quiet "$NAME.service" || fail "节点未启动，请查看 journalctl -u $NAME.service"
trap 'rm -rf "$STAGE"' EXIT
trap - INT TERM HUP
[ "$DO_OPT" = "1" ] && optimize_system
echo
echo "安装完成。查看日志: journalctl -fu $NAME    卸载: bash /opt/$NAME.uninstall.sh"
[ -f "$SYSCTL_FILE" ] && echo "系统网络参数在 $SYSCTL_FILE（卸载节点端不会删除它）。" || true
