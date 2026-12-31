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
# 新服务默认允许面板管理员重启、升级、打开在线终端和卸载。仅对可信面板开放。
# 可逐项传 -enable-restart=false、-enable-upgrade=false、-enable-terminal=false、-enable-uninstall=false。
# TERMINAL=0 仍禁用在线终端。升级已有服务保留原授权。
# OPT=1 和 TOOLS=1 分别启用网络优化、工具安装。
set +x
set -e
umask 077
# 防止继承同名变量的导出属性，把向导输入意外传给子进程。
unset TOKEN REPLY
fail() { echo "$*" >&2; exit 1; }

# BEGIN FWD_INSTALL_DEPS
# 两个安装器都可独立分发。修改本段时请同步更新两个安装器的依赖检查。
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

# BEGIN FWD_MENU
# 两个安装脚本都可单独运行。安装成功后共享一个服务选择器。
fwd_trusted_path() {
  local meta mode
  [[ ! -L $1 ]] || return 1
  meta="$(stat -c '%u %a' -- "$1" 2>/dev/null)" || return 1
  [[ $meta =~ ^0[[:space:]][0-7]{3,4}$ ]] || return 1
  mode=${meta#* }
  (( (8#$mode & 022) == 0 ))
}

# 三种菜单共用显示函数。管道和纯文本终端不输出颜色或光标控制码。
fwd_theme() {
  local cols=80 size
  FWD_RESET= FWD_LOGO= FWD_ACCENT= FWD_BOLD= FWD_OK= FWD_WARN= FWD_BAD= FWD_DIM=
  if [[ -t 1 && -n $TERM && $TERM != dumb && -z ${NO_COLOR+x} ]]; then
    FWD_RESET=$'\033[0m' FWD_LOGO=$'\033[1;30;46m' FWD_ACCENT=$'\033[1;36m' FWD_BOLD=$'\033[1m'
    FWD_OK=$'\033[1;32m' FWD_WARN=$'\033[1;33m' FWD_BAD=$'\033[1;31m' FWD_DIM=$'\033[2m'
  fi
  if [[ -t 0 ]]; then
    size="$(stty size 2>/dev/null)" || size=
    cols=${size##* }
    [[ $cols =~ ^[1-9][0-9]{1,3}$ ]] || cols=${COLUMNS:-40}
  fi
  FWD_WIDE=0
  if [[ $cols =~ ^[1-9][0-9]{1,3}$ ]] && (( cols >= 64 )); then FWD_WIDE=1; fi
}

fwd_head() {
  fwd_theme
  printf '\n  %s FWD %s  %s%s%s\n' "$FWD_LOGO" "$FWD_RESET" "$FWD_BOLD" "$1" "$FWD_RESET"
  if [[ -n $2 ]]; then printf '  %s%s%s\n' "$FWD_ACCENT" "$2" "$FWD_RESET"; fi
}

fwd_section() {
  printf '\n  %s── %s%s\n' "${2:-$FWD_ACCENT}" "$1" "$FWD_RESET"
}

fwd_item() {
  local tone=${4:-$FWD_ACCENT}
  printf '  %s%2s)%s %s' "$tone" "$1" "$FWD_RESET" "$2"
  if [[ $FWD_WIDE == 1 && -n $3 ]]; then printf '   %s%s%s' "$FWD_DIM" "$3" "$FWD_RESET"; fi
  printf '\n'
}

fwd_prompt() {
  printf '\n  %s 0)%s %s' "$FWD_ACCENT" "$FWD_RESET" "$1"
  if [[ $2 == refresh ]]; then printf '     %sR)%s 刷新状态' "$FWD_ACCENT" "$FWD_RESET"; fi
  printf '\n  %s请输入编号%s [0] > ' "$FWD_BOLD" "$FWD_RESET"
}

fwd_warn() { printf '  %s! %s%s\n' "$FWD_WARN" "$1" "$FWD_RESET"; }

# 只读取 systemd 的枚举值，不打印启动命令和环境变量。
fwd_state() {
  local label tone
  case "$(systemctl show --property=ActiveState --value "$1" 2>/dev/null)" in
    active) label=运行中; tone=$FWD_OK ;;
    inactive) label=已停止; tone=$FWD_WARN ;;
    failed) label=启动失败; tone=$FWD_BAD ;;
    activating) label=启动中; tone=$FWD_WARN ;;
    deactivating) label=停止中; tone=$FWD_WARN ;;
    reloading) label=重载中; tone=$FWD_WARN ;;
    *) label=状态未知; tone=$FWD_WARN ;;
  esac
  printf '%s%s%s' "$tone" "$label" "$FWD_RESET"
}

fwd_summary() {
  local boot=未开启或未知
  if systemctl is-enabled --quiet "$1" >/dev/null 2>&1; then boot=已开启; fi
  printf '  %s' "$(fwd_state "$1")"
  if [[ -n $2 ]]; then printf '    版本 %sv%s%s' "$FWD_BOLD" "${2#v}" "$FWD_RESET"; fi
  if [[ $FWD_WIDE != 1 ]]; then printf '\n'; fi
  printf '  自启 %s\n' "$boot"
}

fwd_ui_functions() {
  declare -f fwd_theme fwd_head fwd_section fwd_item fwd_prompt fwd_warn fwd_state fwd_summary
}

manager_kind() {
  local file=$1 dir=${1%/*} first mark
  [[ -f $file && -d $dir && ${dir##*/} =~ ^[A-Za-z0-9_][A-Za-z0-9_-]{0,241}$ ]] || return 1
  fwd_trusted_path "$dir" && fwd_trusted_path "$file" || return 1
  { IFS= read -r first && IFS= read -r mark; } < "$file" || return 1
  [[ $first == '#!/bin/bash' ]] || return 1
  if [[ $dir == /opt/fwdpanel && $mark == '# fwdpanel address manager' ]]; then
    echo '面板'
  elif [[ $mark == '# fwdpanel node manager' ]]; then
    echo "节点  ${dir##*/}"
  else
    return 1
  fi
}

fwd_install_launcher() (
  set +e
  local bin=/usr/local/bin target tmp old line
  target="$bin/fwd"
  [[ ! -L $bin ]] && mkdir -p "$bin" && fwd_trusted_path "$bin" || exit 1
  old="$(command -v fwd 2>/dev/null)"
  [[ -z $old || $old == "$target" ]] || exit 1
  if [[ -e $target || -L $target ]]; then
    [[ -f $target ]] && fwd_trusted_path "$target" || exit 1
    { IFS= read -r line && IFS= read -r line; } < "$target"
    [[ $line == '# fwdpanel service selector' ]] || exit 1
  fi
  tmp="$(mktemp "$bin/.fwd.XXXXXXXX")" || exit 1
  trap 'rm -f -- "$tmp"' EXIT
  {
    printf '%s\n' '#!/bin/bash' '# fwdpanel service selector' 'set +x' 'umask 077'
    declare -f fwd_trusted_path manager_kind
    fwd_ui_functions
    cat <<'FWD_SELECTOR'
if [[ $(id -u) != 0 ]]; then echo '请使用 root 登录后再输入 fwd。'; exit 1; fi
selected=0
while :; do
  fwd_trusted_path /opt || { echo '请检查 /opt 的属主及写入权限。'; exit 1; }
  files=() labels=()
  for file in /opt/*/manage.sh; do
    label="$(manager_kind "$file")" || continue
    if [[ $label == 面板 ]]; then
      files=("$file" "${files[@]}"); labels=("$label" "${labels[@]}")
    else
      files+=("$file"); labels+=("$label")
    fi
  done
  case ${#files[@]} in
    0) echo '没有找到可管理的本机服务。请先用本项目的安装器安装或更新服务。'; exit 1 ;;
    1) if [[ $selected == 0 ]]; then exec bash "${files[0]}"; fi ;;
  esac
  fwd_head '本机管理' "共 ${#files[@]} 个服务"
  fwd_section '选择服务'
  for i in "${!labels[@]}"; do
    label=${labels[i]}
    dir=${files[i]%/*}
    printf '  %s%2d)%s %s' "$FWD_ACCENT" "$((i+1))" "$FWD_RESET" "$label"
    if [[ -t 1 ]]; then
      if [[ $label == 面板 && -d $dir/.removed ]]; then
        printf '   %s已保留数据%s' "$FWD_WARN" "$FWD_RESET"
      else
        printf '   %s' "$(fwd_state "${dir##*/}.service")"
      fi
    fi
    printf '\n'
  done
  fwd_prompt '退出' refresh
  IFS= read -r n || exit 0
  case "$n" in 0|''|q|Q) exit 0 ;; r|R) continue ;; esac
  if [[ ! $n =~ ^[1-9][0-9]{0,5}$ ]] || (( n > ${#files[@]} )); then
    fwd_warn '请从上方列表选择编号。'; continue
  fi
  file=${files[n-1]}
  manager_kind "$file" >/dev/null || continue
  FWD_SELECTOR_ACTIVE=1 bash "$file" || fwd_warn '本次管理操作未完成。'
  # 卸载后只剩一个服务时也先返回列表，避免直接进入另一个服务。
  selected=1

done
FWD_SELECTOR
  } > "$tmp" || exit 1
  bash -n "$tmp" && chmod 700 "$tmp" && mv -f -- "$tmp" "$target" || exit 1
  [[ $(command -v fwd) == "$target" ]]
)
fwd_menu_hint() {
  if fwd_install_launcher 2>/dev/null; then
    echo '以后只需输入 fwd，按数字管理本机面板和节点。'
  else
    echo "快捷命令 fwd 未注册（命令冲突、目录只读或权限不安全）。本机菜单入口  bash $DIR/manage.sh"
  fi
}
# END FWD_MENU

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
  UPGRADE_EXPLICIT=0 RESTART_EXPLICIT=0 UNINSTALL_EXPLICIT=0
  while [ "$#" -gt 0 ]; do
    case "${1#-}" in
      o | -o | is-outbound | -is-outbound | o=true | -o=true | is-outbound=true | -is-outbound=true) ROLE=出口 ;;
      enable-upgrade | -enable-upgrade | enable-upgrade=* | -enable-upgrade=*) UPGRADE_EXPLICIT=1 ;;
      enable-restart | -enable-restart | enable-restart=* | -enable-restart=*) RESTART_EXPLICIT=1 ;;
      enable-uninstall | -enable-uninstall | enable-uninstall=* | -enable-uninstall=*) UNINSTALL_EXPLICIT=1 ;;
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
# BEGIN FWD_NODE_PATHS
has_service_line() {
  # 补装依赖前就要识别同名服务，此时 grep 可能尚未安装。
  local line
  while IFS= read -r line || [ -n "$line" ]; do
    if [[ $line == $2 ]]; then return 0; fi
  done < "$1"
  return 1
}
node_owned_manager() {
  local first marker
  [[ -f $1 && -x $1 ]] && fwd_trusted_path "$1" || return 1
  { IFS= read -r first && IFS= read -r marker; } < "$1" || return 1
  [[ $first == '#!/bin/bash' && $marker == '# fwdpanel node manager' ]]
}
node_owned_uninstall() {
  [[ -f $1 && -x $1 ]] && fwd_trusted_path "$1" || return 1
  has_service_line "$1" "exec /bin/bash $DIR/manage.sh uninstall" ||
    { has_service_line "$1" "systemctl disable --now $NAME 2>/dev/null" &&
      has_service_line "$1" "rm -rf $DIR /opt/$NAME.uninstall.sh"; }
}
# END FWD_NODE_PATHS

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
  for file in start.sh env.sh nodeclient panel.url manage.sh; do
    [[ ! -L $DIR/$file && ( ! -e $DIR/$file || -f $DIR/$file ) ]] || fail "服务文件必须是普通文件"
  done
  has_service_line "$UNIT_PATH" "ExecStart=$DIR/start.sh" &&
    has_service_line "$DIR/start.sh" 'exec ./nodeclient *' ||
    fail "同名服务或目录不属于本项目，请换一个服务名"
  if [ -e "$DIR/manage.sh" ]; then
    node_owned_manager "$DIR/manage.sh" || fail "已有其它管理脚本或权限不安全，拒绝覆盖 manage.sh"
  fi
elif systemctl cat "$NAME.service" >/dev/null 2>&1; then
  fail "已存在其他同名服务，请换一个服务名"
fi
if [ -e "/opt/$NAME.uninstall.sh" ]; then
  [[ -f $UNIT_PATH ]] && node_owned_uninstall "/opt/$NAME.uninstall.sh" ||
    fail "已有其它卸载文件或权限不安全，拒绝覆盖"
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
menu_defaults=()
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
  # 默认值只写入新服务的本机菜单区。已有服务和显式开关均优先。
  if [[ ! -f $DIR/start.sh ]]; then
    echo '新装节点仅向可信 HTTPS 或直连本机的面板开放以下默认授权。'
    if [[ $RESTART_EXPLICIT == 0 ]]; then
      menu_defaults+=( -enable-restart=true )
      echo '  远程重启  管理员可重启节点进程，中断转发。'
    fi
    if [[ $UPGRADE_EXPLICIT == 0 ]]; then
      menu_defaults+=( -enable-upgrade=true )
      echo '  滚动升级  管理员可替换节点程序。'
    fi
    if [[ -z ${TERMINAL:-} && -z $TERMINAL_ARG ]]; then
      menu_defaults+=( -enable-terminal=true )
      echo '  在线终端  管理员可使用节点权限执行命令，通常为 root。'
    fi
    if [[ $UNINSTALL_EXPLICIT == 0 ]]; then
      menu_defaults+=( -enable-uninstall=true )
      echo '  远程卸载  管理员可删除本机节点程序和配置。'
    fi
    if (( ${#menu_defaults[@]} )); then
      echo '只在信任面板及其管理员时继续。可取消并在部署设置中逐项关闭，或安装后用 fwd → 8 调整。'
    else
      echo '  无默认授权，按显式安装参数配置。'
    fi
  fi
fi
if [ -n "${NYA_PROXY:-}" ]; then
  [[ $NYA_PROXY =~ ^(https?|socks5h?|ss|trojan|tuic)://[^[:space:][:cntrl:]]+$ ]] ||
    fail "NYA_PROXY 无效，请提供支持的通信代理链接"
fi

if [ "$GUIDED" = 1 ]; then
  if [ "$MODE" = install ]; then
    echo "即将安装${ROLE}节点 $NAME 到 $DIR"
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
  if [ -f "$DIR/start.sh" ]; then
    echo '安装器将停止并重新启动此节点，现有转发连接会中断。'
    if [ "$MODE" = install ]; then echo '本次重新安装会覆盖原启动配置。'; fi
    selection="$(ask '确认继续？[y/N] ' n)"
  else
    selection="$(ask '确认继续？[Y/n] ' y)"
  fi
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
  mkdir -p /etc/sysctl.d || fail "无法创建系统网络配置目录"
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
# BEGIN FWD_NODE_DIGEST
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
# END FWD_NODE_DIGEST

download_curl() {
  # 不读 .curlrc，不把代理凭据放进参数或日志。未指定安装代理时沿用 curl 原生环境。
  if [ -n "${INSTALL_PROXY:-}" ]; then
    local -x http_proxy="$INSTALL_PROXY" https_proxy="$INSTALL_PROXY" NO_PROXY= no_proxy=
    local -x HTTP_PROXY="$INSTALL_PROXY" HTTPS_PROXY="$INSTALL_PROXY" ALL_PROXY= all_proxy=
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
    # 默认值与本机菜单共用一份配置，之后可直接替换或撤销。
    if (( ${#menu_defaults[@]} )); then
      echo 'fwd_menu_args=()'
      printf 'fwd_menu_args+=( %s )\n' "${menu_defaults[@]}"
    fi
    printf 'exec ./nodeclient'
    printf ' %q' "$@"
    if [[ ${TERMINAL:-0} = 1 && -z $TERMINAL_ARG ]]; then printf ' -enable-terminal'; fi
    if (( ${#menu_defaults[@]} )); then printf ' "${fwd_menu_args[@]}"'; fi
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
exec /bin/bash $DIR/manage.sh uninstall
UN
chmod 700 "$STAGE/uninstall"

# 本机菜单随程序一起生成，与安装器共用校验函数，不带安装参数或凭据。
# BEGIN FWD_NODE_MANAGER
node_check() {
  local path overrides fragment
  [[ -d $DIR && $DIR == "/opt/$NAME" && $UNIT_PATH == "/etc/systemd/system/$UNIT" &&
     ! -e $DIR/panel && ! -L $DIR/panel ]] || return 1
  fwd_trusted_path /opt && fwd_trusted_path "$DIR" && node_owned_manager "$DIR/manage.sh" || return 1
  for path in "$UNIT_PATH" "$DIR/start.sh" "$DIR/env.sh" "$DIR/nodeclient"; do
    [[ -f $path ]] && fwd_trusted_path "$path" || return 1
  done
  [[ -x $DIR/start.sh && -x $DIR/nodeclient ]] && has_service_line "$DIR/start.sh" 'exec ./nodeclient *' || return 1
  fragment="$(systemctl show --property=FragmentPath --value "$UNIT" 2>/dev/null)" || return 1
  overrides="$(systemctl show --property=DropInPaths --value "$UNIT" 2>/dev/null)" || return 1
  [[ $fragment == "$UNIT_PATH" && -z $overrides ]] || return 1
  awk -v d="$DIR" '
    /^[[:space:]]*(Also|Conflicts|PropagatesStopTo|ExecStartPre|ExecStartPost|ExecStop|ExecStopPost)[[:space:]]*=/ { bad=1 }
    /^[[:space:]]*ExecStart[[:space:]]*=/ { if ($0 != "ExecStart=" d "/start.sh") bad=1; starts++ }
    /^[[:space:]]*WorkingDirectory[[:space:]]*=/ { if ($0 != "WorkingDirectory=" d) bad=1; dirs++ }
    END { if (bad || starts!=1 || dirs!=1) exit 1 }' "$UNIT_PATH"
}
write_node_manager() {
  echo '#!/bin/bash'
  echo '# fwdpanel node manager'
  echo 'set +x'
  echo 'umask 077'
  printf 'NAME=%q\nDIR=%q\nUNIT_PATH=%q\n' "$NAME" "$DIR" "$UNIT_PATH"
  fwd_ui_functions
  declare -f fail manifest_digest verify_digest fwd_trusted_path has_service_line node_owned_manager node_owned_uninstall
  declare -f node_check
  cat <<'NODE_MANAGER'
UNIT="$NAME.service"
set -o pipefail
unset NYA_PROXY INSTALL_PROXY REPLY BASH_ENV ENV
node_can_change() {
  node_check || { echo '节点路径、权限或服务定义有变化，请先核对。'; return 1; }
  if compgen -G "$DIR/nodeclient.rollout-*" >/dev/null; then
    echo '检测到滚动升级文件，请先在面板确认升级已经结束。'
    return 1
  fi
}
node_active_state() {
  local state
  state="$(systemctl show --property=ActiveState --value "$UNIT" 2>/dev/null)" || return 1
  case "$state" in active|inactive|failed) echo "$state" ;; *) return 1 ;; esac
}
node_approve() {
  local answer
  fwd_warn "$1"
  printf '  输入 1 确认，直接回车取消 [取消] > '
  if IFS= read -r answer && [[ $answer == 1 ]]; then return 0; fi
  echo '已取消。'
  return 1
}
node_confirm() {
  fwd_warn "$1"
  node_approve "保存后，正在运行的 $NAME 会重新加载配置并重启，现有转发连接会中断。已停止的节点只保存，不会自动启动。"
}
node_restart() {
  systemctl restart "$UNIT" >/dev/null 2>&1 && sleep 2 && systemctl is-active --quiet "$UNIT" >/dev/null 2>&1
}
node_restore_change() {
  trap - EXIT HUP INT TERM
  if cp -p "$backup/old" "$backup/restore" && mv -f "$backup/restore" "$target" &&
     { [[ $state != active ]] || node_restart; }; then
    rm -rf "$backup"
    echo '应用失败，已恢复原文件和之前的服务状态。' >&2
  else
    echo "自动恢复未完成，旧文件保留在 $backup/old。请先检查本节点的服务状态。" >&2
  fi
}
# 提交前已由调用方获得确认。用同一文件系统中的临时文件原子替换，失败只恢复本次目标。
node_apply() (
  local target="$DIR/$2" mode=700 state backup
  case "$2" in
    env.sh) mode=600 ;;
    start.sh|nodeclient) ;;
    *) exit 1 ;;
  esac
  node_can_change || exit 1
  state="$(node_active_state)" || fail '节点正在切换状态或状态未知，请稍后再试。'
  [[ -f $1 && ! -L $1 ]] || fail '暂存文件无效。'
  backup="$(mktemp -d "$DIR/.change.XXXXXXXX")" || fail '无法创建临时备份。'
  trap 'rm -rf "$backup"' EXIT
  cp -p "$target" "$backup/old" && cp "$1" "$backup/new" && chmod "$mode" "$backup/new" ||
    fail '无法保存备份或暂存新文件，未进行变更。'
  if [[ $2 != nodeclient ]]; then
    bash -n "$backup/new" 2>/dev/null || fail '配置语法有误，已保留原文件。'
  fi
  trap node_restore_change EXIT
  trap 'exit 130' HUP INT TERM
  mv -f "$backup/new" "$target" || exit 1
  if [[ $state == active ]]; then
    node_restart || exit 1
    echo '已保存，节点已重启。请在面板确认节点在线、监听和转发正常。'
  else
    echo '已保存。节点尚未运行，选择主菜单 2 启动后生效。'
  fi
  trap 'rm -rf "$backup"' EXIT
  trap - HUP INT TERM
)
node_control() {
  local action="$1"
  case "$action" in
    stop) node_approve "停止 $NAME 会中断本节点全部转发，开机启动设置不变。" || return ;;
    restart) node_approve "重启 $NAME 将重新加载启动参数和环境配置，现有转发连接会中断。" || return ;;
    start) ;;
    *) return 1 ;;
  esac
  node_can_change || return 1
  case "$action" in
    stop) systemctl stop "$UNIT" >/dev/null 2>&1 && [[ $(node_active_state) == inactive ]] && { echo '节点已停止。'; return; } ;;
    start) systemctl start "$UNIT" >/dev/null 2>&1 && sleep 2 && systemctl is-active --quiet "$UNIT" >/dev/null 2>&1 && { echo '节点已启动。'; return; } ;;
    restart) node_restart && { echo '节点已重新加载配置并重启。'; return; } ;;
  esac
  echo '操作未成功，请用 1 查看状态，或用 5 查看故障摘要。'
}
node_version() {
  local v
  v="$("$1" -version 2>/dev/null)" || return 1
  [[ ${#v} -le 64 && $v =~ ^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*)?(\+[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*)?$ ]] || return 1
  echo "$v"
}
node_status() {
  local state enabled version
  case "$(node_active_state)" in
    active) state=运行中 ;; inactive) state=已停止 ;; failed) state=启动失败 ;; *) state=正在切换或无法读取 ;;
  esac
  if systemctl is-enabled --quiet "$UNIT" >/dev/null 2>&1; then enabled=已开启; else enabled=未开启或未知; fi
  version="$(node_version "$DIR/nodeclient")" || version=无法读取
  printf '本机节点  %s\n已安装版本  %s\n服务状态  %s\n开机启动  %s\n' "$NAME" "$version" "$state" "$enabled"
  node_show_proxy
  echo '服务运行时，请再到面板确认节点在线和转发情况。'
}
node_diagnose() {
  local summary
  summary="$(journalctl -u "$UNIT" --no-pager -n 120 -o cat 2>/dev/null | awk '
    /NYA_PROXY|代理地址无效|代理.*不可达/ { proxy++ }
    /同步失败|面板暂时不可达|面板控制连接失败/ { syncs++ }
    /监听.*失败|address already in use|端口.*不可用/ { ports++ }
    /证书|x509|握手失败/ { tls++ }
    /对接密钥|401 Unauthorized|403 Forbidden|角色不符/ { auth++ }
    END {
      printf "已检查最近 %d 条服务日志，只显示故障次数。\n", NR
      printf "代理异常 %d，面板连接异常 %d，监听异常 %d，证书或握手异常 %d，身份异常 %d\n", proxy, syncs, ports, tls, auth
      if (proxy || syncs) print "请检查本机网络、面板通信地址和菜单 6 的代理设置。"
      if (ports) print "请检查监听端口是否已被本机其他服务占用。"
      if (tls) print "请核对系统时间、域名与证书。"
      if (auth) print "请核对设备组类型和对接信息。"
    }')" || { echo '无法读取服务日志，请检查系统日志服务。'; return 1; }
  printf '%s\n' "$summary"
}
node_proxy_state() {
  awk '
    /^export NYA_PROXY=.* # fwdpanel-managed-proxy$/ { saved=1; on=1; next }
    /^unset NYA_PROXY # fwdpanel-managed-proxy$/ { legacy=1; on=0; next }
    END { print on ? "enabled" : (saved ? "paused" : (legacy ? "legacy" : "empty")) }' "$DIR/env.sh"
}
node_show_proxy() {
  case "$(node_proxy_state)" in
    enabled) echo '通信代理  已配置并启用' ;;
    paused) echo '通信代理  已暂停，仍保留配置' ;;
    empty) echo '通信代理  菜单尚未保存代理' ;;
    legacy) echo '检测到旧版清除标记，可能阻止手动设置。选 4 可移除该标记。' ;;
    *) echo '通信代理  无法读取' ;;
  esac
  if awk '!/ # fwdpanel-managed-proxy$/ && /^[[:space:]]*(export[[:space:]]+)?(NYA_PROXY|https?_proxy|HTTPS?_PROXY)=/ { custom=1 }
          END { exit !custom }' "$DIR/env.sh"; then
    echo '另有手动代理配置，菜单不会删除这些行。请一并核对实际通信方式。'
  fi
}
node_proxy() (
  local action value status tmp message
  export -n value
  fwd_head '节点 / 通信代理' "$UNIT"
  node_show_proxy
  fwd_section '面板连接'
  fwd_item 1 '添加或修改代理' '保存并启用'
  fwd_item 2 '启用已保存的代理'
  fwd_item 3 '暂停代理' '保留已保存的链接'
  fwd_item 4 '清除已保存的链接' '清除后需要重新输入' "$FWD_WARN"
  fwd_item 5 '重载配置并重启节点' '中断当前转发' "$FWD_WARN"
  printf '\n  仅代理面板通信，不代理业务转发。\n  启用后会关闭公网地址探测。\n  暂停或清除后仍可能使用系统代理。\n'
  fwd_prompt '返回节点菜单'

  IFS= read -r action || exit 0
  status="$(node_proxy_state)" || fail '无法读取当前配置。'
  case "$action" in
    1)
      echo '支持 HTTP、HTTPS、SOCKS5、SOCKS5H、SS、Trojan、TUIC。示例 socks5://127.0.0.1:1080'
      printf '粘贴完整代理链接（隐藏输入，回车取消） '
      IFS= read -rs value || exit 0
      echo
      [[ -n $value ]] || { echo '已取消。'; exit 0; }
      if [[ ${#value} -gt 8192 || ! $value =~ ^(https?|socks5h?|ss|trojan|tuic)://[^[:space:][:cntrl:]]+$ ]] ||
         ! (cd "$DIR" && NYA_PROXY="$value" ./nodeclient -check-proxy) >/dev/null 2>&1; then
        fail '代理链接未通过本机校验。请检查协议、地址、端口及凭据，或确认节点版本支持代理校验。原配置未改动。'
      fi
      message='将替换并启用通信代理。链接已通过格式校验，实际连通性请在面板确认。'
      ;;
    2) [[ $status == paused ]] || fail '请先用 1 保存代理，或用 5 重新加载已启用的配置。'
       message='即将启用已保存的通信代理。' ;;
    3) [[ $status == enabled ]] || fail '没有正在启用的菜单代理。'
       message='将暂停通信代理，链接仍保存在本机。' ;;
    4) [[ $status != empty ]] || fail '没有菜单保存的代理可清除。'
       message='将删除菜单保存的代理链接，以后需重新输入。' ;;
    5) node_control restart; exit ;;
    0|'') exit 0 ;;
    *) fail '请从代理菜单选择编号。' ;;
  esac
  node_confirm "$message" || exit 0
  tmp="$(mktemp "$DIR/.proxy.XXXXXXXX")" || fail '无法暂存代理配置。'
  trap 'rm -f "$tmp"' EXIT
  # 暂停时在已校验的 export 后追加 unset。再次启用只移除标记行，无需解析链接或执行环境脚本。
  awk -v action="$action" '
    /^export NYA_PROXY=.* # fwdpanel-managed-proxy$/ { if (action==2 || action==3) print; next }
    /^unset NYA_PROXY # fwdpanel-managed-proxy$/ { next }
    { print }' "$DIR/env.sh" > "$tmp" || fail '无法读取代理配置。'
  case "$action" in
    1) printf 'export NYA_PROXY=%q # fwdpanel-managed-proxy\n' "$value" >> "$tmp" || exit 1 ;;
    3) echo 'unset NYA_PROXY # fwdpanel-managed-proxy' >> "$tmp" || exit 1 ;;
  esac
  unset value
  node_apply "$tmp" env.sh
)
# 版本按主、次、修订号及预发布标识比较。同一版本的正式版优先于开发版。
node_newer() {
  LC_ALL=C awk -v a="${1#v}" -v b="${2#v}" '
    function cmp(x,y, xn,yn) {
      xn=(x ~ /^[0-9]+$/); yn=(y ~ /^[0-9]+$/)
      if (xn!=yn) return xn ? -1 : 1
      if (xn && length(x)!=length(y)) return length(x)-length(y)
      return ("v" x=="v" y) ? 0 : (("v" x>"v" y) ? 1 : -1)
    }
    function parse(v,parts,pre, i,n) {
      sub(/\+.*/,"",v)
      i=index(v,"-")
      split(i ? substr(v,1,i-1) : v,parts,/[.]/)
      if (!i) return 0
      n=split(substr(v,i+1),pre,/[.]/)
      for (i=1;i<=n;i++) if (pre[i] ~ /^0[0-9]+$/) exit 1
      return n
    }
    BEGIN {
      m=parse(a,A,P); n=parse(b,B,Q)
      for (i=1;i<=3;i++) if ((c=cmp(A[i],B[i]))) exit (c<0)
      if (!m || !n) exit !(!m && n)
      for (i=1;i<=m && i<=n;i++) if ((c=cmp(P[i],Q[i]))) exit (c<0)
      exit !(m>n)
    }'
}
node_upgrade() (
  local action folder file arch machine tmp current next digest before
  fwd_head '节点 / 安全升级' "$UNIT"
  fwd_section '选择升级方式'
  fwd_item 1 '查看网页滚动升级步骤' '推荐先在批量管理中预检'
  fwd_item 2 '使用已解压的离线包' '重启会中断现有转发' "$FWD_WARN"
  printf '\n  不支持热升级时，请先确认没有活动连接。\n'
  fwd_prompt '返回节点菜单'

  IFS= read -r action || exit 0
  case "$action" in
    1) echo '先升级面板，再到批量管理选择已授权升级且在线的节点。先选一台，检查预检结果后创建升级计划。'
       echo '等待版本、同步与监听验证通过，再升级其他节点。面板升级期间请勿在本机同时操作。'
       exit 0 ;;
    2) ;;
    0|'') exit 0 ;;
    *) fail '请选择 1 或 2。' ;;
  esac
  echo '请从当前可信面板或本项目发行页下载对应架构的节点包，核对来源和校验值后解压。'
  printf '输入解压后 nodeclient_pkg 的完整目录路径（回车取消） '
  IFS= read -r folder || exit 0
  [[ -n $folder ]] || exit 0
  folder="${folder%/}"
  [[ $folder == /* && -d $folder && $folder != *[[:cntrl:]]* ]] && fwd_trusted_path "$folder" ||
    fail '请选择由 root 管理的真实目录，不支持相对路径或符号链接。'
  for file in ARCH nodeclient SHA256SUMS install.sh; do
    [[ -f $folder/$file ]] && fwd_trusted_path "$folder/$file" ||
      fail "离线包缺少 $file 或文件权限不安全。"
  done
  tmp="$(mktemp -d "$DIR/.upgrade.XXXXXXXX")" || fail '无法暂存离线包。'
  trap 'rm -rf "$tmp"' EXIT
  cp "$folder/SHA256SUMS" "$tmp/SHA256SUMS" || fail '无法复制校验清单。'
  for file in ARCH nodeclient install.sh; do
    cp "$folder/$file" "$tmp/$file" &&
      verify_digest "$tmp/$file" "$(manifest_digest "$tmp/SHA256SUMS" "$file")" ||
      fail "离线包 $file 校验失败，服务未改动。"
  done
  IFS= read -r arch < "$tmp/ARCH" || fail '无法读取包架构。'
  [[ $(head -c 4 "$tmp/nodeclient") == $'\177ELF' ]] &&
    LC_ALL=C grep -aFq $'path\tfwdpanel/nodeclient' "$tmp/nodeclient" ||
    fail '文件不是本项目的 Linux 节点程序。'
  machine="$(od -An -tu2 -j18 -N2 "$tmp/nodeclient" | tr -d '[:space:]')"
  case "$(uname -m):$arch:$machine" in
    aarch64:linux_arm64:183|arm64:linux_arm64:183|x86_64:linux_amd64:62|amd64:linux_amd64:62) ;;
    x86_64:linux_amd64v3:62|amd64:linux_amd64v3:62)
      ! grep -Fq 'Intel Core Processor (Broadwell)' /proc/cpuinfo && grep -qw avx2 /proc/cpuinfo &&
        grep -qw bmi2 /proc/cpuinfo && grep -qw fma /proc/cpuinfo || fail '请改用通用 amd64 包。' ;;
    *) fail '离线包与本机架构不匹配。' ;;
  esac
  node_can_change || exit 1
  before="$(sha256sum < "$DIR/nodeclient")" || fail '无法检查本机节点程序。'
  current="$(node_version "$DIR/nodeclient")" || fail '无法确定当前版本，为防止降级已停止。'
  digest="$(manifest_digest "$tmp/SHA256SUMS" nodeclient)"
  echo "节点程序 SHA256  $digest"
  node_approve '包内校验通过。请确认已核实包来源，允许以 root 运行新程序读取版本。本步骤不会停止服务。' || exit 0
  chmod 700 "$tmp/nodeclient" && next="$(node_version "$tmp/nodeclient")" || fail '新程序无法读取版本，原服务未改动。'
  echo "当前版本 $current，离线包版本 $next。"
  node_newer "$next" "$current" || fail '只允许升级到更高版本，服务未改动。'
  node_confirm "仅更新 $NAME 的节点程序，保留配置、代理及节点身份。" || exit 0
  verify_digest "$DIR/nodeclient" "${before%% *}" && verify_digest "$tmp/nodeclient" "$digest" ||
    fail '程序在确认期间有变化，请重新检查版本。'
  node_apply "$tmp/nodeclient" nodeclient
)
node_uninstall() {
  local name state file script="/opt/$NAME.uninstall.sh"
  fwd_head '节点 / 卸载' "$UNIT"
  fwd_section '此操作不可撤销' "$FWD_BAD"
  echo "将停止并删除本机节点 $NAME，立即中断全部转发连接。"
  echo '将删除本节点的程序、启动配置、通信代理、默认身份和本地恢复记录。请提前备份。'
  node_approve '只卸载当前节点，其他服务、面板和系统网络设置保留。此操作不可撤销。' || return 0
  printf '再次确认，请完整输入服务名 %s（回车取消） ' "$NAME"
  if ! IFS= read -r name || [[ $name != "$NAME" ]]; then echo '已取消。'; return 0; fi
  node_can_change || return 1
  if [[ -e $script || -L $script ]]; then
    node_owned_uninstall "$script" || fail '卸载入口有变化，已停止操作。'
  fi
  if [[ -r /proc/self/mountinfo ]] && ! awk -v dir="$DIR" '$5==dir || index($5,dir "/")==1 {exit 1}' /proc/self/mountinfo; then
    fail '节点目录含挂载点，已取消卸载。'
  fi
  systemctl disable --now "$UNIT" >/dev/null 2>&1 || fail '无法停用节点，未删除文件。'
  state="$(node_active_state)"
  [[ $state == inactive || $state == failed ]] || fail '无法确认节点已停止，未删除文件。'
  node_can_change || return 1
  rm -f "$UNIT_PATH" && systemctl daemon-reload >/dev/null 2>&1 || fail '无法移除服务定义，请核对系统服务。'
  # 只移除安装器及节点约定的文件，不递归删除目录中的手动配置或其它文件。
  for file in nodeclient start.sh env.sh panel.url node_id node_id.panel node_id.fallback node_id.recovery node_id.traffic manage.sh; do
    [[ -f "$DIR/$file" && ! -L "$DIR/$file" ]] || continue
    rm -f "$DIR/$file" || fail "未能移除 $file，请核对安装目录。"
  done
  rm -f "$script" || fail '无法移除本机卸载入口。'
  rmdir "$DIR" 2>/dev/null || echo "目录 $DIR 中仍有其他文件，已保留供你检查。"
  echo "已卸载本机节点 $NAME。"
  exit 0
}
node_menu() {
  local choice version
  [[ $(id -u) == 0 ]] || fail '请用 root 登录后再打开菜单。'
  [[ $0 == "$DIR/manage.sh" && ${BASH_SOURCE[0]} == "$0" && $NAME =~ ^[A-Za-z0-9_][A-Za-z0-9_-]{0,241}$ ]] ||
    fail '请使用 fwd 打开本机节点菜单。'
  node_check || fail '无法确认本节点的安装目录、文件权限或系统服务，请检查是否存在自定义覆盖配置。'
  if command -v flock >/dev/null; then
    exec 9<"$DIR" && flock -n 9 || fail '该节点已有管理菜单打开，请先结束其他操作。'
  else
    mkdir "/opt/.$NAME.menu" 2>/dev/null || fail '该节点菜单已打开或上次异常退出，请先检查管理进程。'
    trap 'rmdir "/opt/.$NAME.menu" 2>/dev/null' EXIT
    trap 'exit 130' HUP INT TERM
  fi
  if [[ $# == 1 && $1 == uninstall ]]; then node_uninstall; return; fi
  [[ $# == 0 ]] || fail '请直接使用 fwd 打开菜单。'
  while :; do
    fwd_head '节点管理' "$UNIT"
    version="$(node_version "$DIR/nodeclient" </dev/null)" || version=
    fwd_summary "$UNIT" "$version"
    fwd_section '服务操作'
    fwd_item 1 '状态详情' '版本、自启、通信代理'
    fwd_item 2 '启动节点'
    fwd_item 3 '停止节点' '中断当前转发' "$FWD_WARN"
    fwd_item 4 '重启节点' '重载配置并中断当前转发' "$FWD_WARN"
    fwd_section '运维与授权'
    fwd_item 5 '故障摘要' '只显示异常次数和排查建议'
    fwd_item 6 '通信代理' '配置、启用、暂停或清除'
    fwd_item 7 '安全升级' '面板滚动升级或本机离线升级'
    fwd_item 8 '配置与高级操作' '滚动升级、在线终端等授权'
    fwd_section '危险操作' "$FWD_BAD"
    fwd_item 9 '卸载此节点' '删除本机程序和配置' "$FWD_BAD"
    if [[ $FWD_SELECTOR_ACTIVE == 1 ]]; then fwd_prompt '返回服务列表' refresh; else fwd_prompt '退出' refresh; fi

    IFS= read -r choice || return 0
    case "$choice" in 0|''|q|Q) return 0 ;; esac
    node_check || fail '安装或权限有变化，请重新打开菜单。'
    case "$choice" in
      r|R) continue ;;
      1) fwd_head '节点 / 状态详情'; node_status ;;
      2) node_control start ;;
      3) node_control stop ;;
      4) node_control restart ;;
      5) fwd_head '节点 / 故障摘要'; node_diagnose ;;
      6) node_proxy ;;
      7) node_upgrade ;;
      8) fwd_node_settings ;;
      9) node_uninstall ;;
      *) fwd_warn '请输入 0 至 9 之间的数字，或 R 刷新。' ;;
    esac
  done
}
NODE_MANAGER
  cat <<'NODE_SETTINGS'
# 地址仅由节点本机覆盖。保留安装地址、已签名迁移记录和其它环境配置。
node_recover_address() (
  local value tmp
  if [[ $1 == manual ]]; then
    echo '正常更换域名请在网页「站点设置」操作。本机指定地址会暂停自动迁移。'
    printf '请输入你控制的 HTTPS 面板地址，可带端口，直接回车取消 '
    IFS= read -r value && [[ -n $value ]] || exit 0
    if [[ ${#value} -gt 320 || $value != https://* ]] ||
        ! (cd "$DIR" && NODE_PANEL_URL="$value" ./nodeclient -check-address) >/dev/null 2>&1; then
      fail '地址格式不正确或节点版本太旧。请只填 HTTPS 域名及可选端口。'
    fi
    node_confirm "节点会向 $value 发送对接凭据。请确认该地址属于你、已部署原面板并能正常访问。" || exit 0
  else
    grep -Eq '^export NODE_PANEL_URL=.* # fwdpanel-managed-address$' "$DIR/env.sh" ||
      fail '菜单没有指定地址。手动设置的环境变量会原样保留。'
    node_confirm '删除菜单指定的地址，重新使用原配置和迁移记录。请先确认原域名仍安全可用。' || exit 0
  fi
  tmp="$(mktemp "$DIR/.address.XXXXXXXX")" || fail '无法暂存地址。'
  trap 'rm -f "$tmp"' EXIT
  awk '!/^export NODE_PANEL_URL=.* # fwdpanel-managed-address$/' "$DIR/env.sh" > "$tmp" || exit 1
  if [[ -n $value ]]; then
    printf 'export NODE_PANEL_URL=%q # fwdpanel-managed-address\n' "$value" >> "$tmp" || exit 1
  fi
  node_apply "$tmp" env.sh
)
# 仅写入菜单内列出的常量。保留安装时的参数和引号，不执行或拆解原启动行。
node_local_option() (
  local key="$1" val="$2" tmp
  case "$key=$val" in
    recovery-ttl=0|recovery-ttl=6h|recovery-ttl=24h|recovery-ttl=72h|recovery-ttl=168h) ;;
    enable-restart=true|enable-restart=false|enable-upgrade=true|enable-upgrade=false|enable-terminal=true|enable-terminal=false|enable-uninstall=true|enable-uninstall=false) ;;
    *) exit 1 ;;
  esac
  tmp="$(mktemp "$DIR/.options.XXXXXXXX")" || fail '无法暂存选项。'
  trap 'rm -f "$tmp"' EXIT
  awk -v k="-$key=" -v value="$val" '
    BEGIN { suffix=" \"${fwd_menu_args[@]}\"" }
    /^fwd_menu_args=\(\)$/ { if (managed++) exit 1; next }
    /^fwd_menu_args\+=\( -[a-z-]+=[a-z0-9]+ \)$/ {
      if (!managed || found) exit 1
      if (index($2,k)!=1) extra=extra $0 "\n"
      next
    }
    /^fwd_menu_args/ { exit 1 }
    /^exec \.\/nodeclient / {
      if (found++ || / --( |$)/) exit 1
      if (managed) {
        if (substr($0,length($0)-length(suffix)+1)!=suffix) exit 1
      } else if (index($0,"fwd_menu_args")) exit 1
      print "fwd_menu_args=()"
      printf "%sfwd_menu_args+=( %s%s )\n", extra, k, value
      print $0 (managed ? "" : suffix)
      next
    }
    { if (found || managed) exit 1; print }
    END { if (found!=1) exit 1 }' "$DIR/start.sh" > "$tmp" || fail '启动脚本含有自定义设置，已保留原文件。'
  node_apply "$tmp" start.sh
)
# 只展示本机菜单保存的固定布尔项，绝不加载、执行或回显启动命令。
node_permission() {
  local n="$1" label="$2" key="$3" value='按启动参数' tone="$FWD_ACCENT"
  if grep -Fxq "fwd_menu_args+=( -$key=true )" "$DIR/start.sh"; then
    value=允许
    tone=$FWD_WARN
  elif grep -Fxq "fwd_menu_args+=( -$key=false )" "$DIR/start.sh"; then
    value=禁止
  fi
  fwd_item "$n" "$label  [$value]" "" "$tone"
}
fwd_node_settings() (
  local item choice key name val
  fwd_head '节点 / 配置与高级操作' "$UNIT"
  fwd_section '失联恢复'
  fwd_item 1 '指定 HTTPS 面板地址' '仅在面板失联时使用'
  fwd_item 2 '撤销指定地址' '恢复原配置和迁移记录'
  fwd_item 3 '设置缓存有效期' '仅影响失联后重新启动'
  fwd_section '网页远程授权'
  node_permission 4 '远程重启' enable-restart
  node_permission 5 '滚动升级' enable-upgrade
  node_permission 6 '在线终端' enable-terminal
  node_permission 7 '远程卸载' enable-uninstall
  printf '\n  显示本机菜单设置，实际能力以面板为准。\n'
  fwd_prompt '返回节点菜单'

  IFS= read -r item || exit 0
  case "$item" in
    1) node_recover_address manual; exit ;;
    2) node_recover_address auto; exit ;;
    3)
      echo '只影响失联后重新启动的节点，过期的缓存无法恢复。已运行的转发不会按此时间停止。'
      fwd_section '缓存有效期'
      fwd_item 1 '关闭恢复'
      fwd_item 2 '6 小时'
      fwd_item 3 '24 小时（默认）'
      fwd_item 4 '3 天'
      fwd_item 5 '7 天'
      fwd_prompt '返回节点菜单'
      IFS= read -r choice || exit 0
      case "$choice" in
        1) val=0 ;; 2) val=6h ;; 3) val=24h ;; 4) val=72h ;; 5) val=168h ;;
        0|'') exit 0 ;; *) fail '请选择列出的编号。' ;;
      esac
      node_confirm "失联恢复时限将设为 $val（0 表示关闭）。" || exit 0
      node_local_option recovery-ttl "$val"; exit ;;
    4) key=enable-restart; name=远程重启 ;;
    5) key=enable-upgrade; name=滚动升级 ;;
    6) key=enable-terminal; name=在线终端 ;;
    7) key=enable-uninstall; name=远程卸载 ;;
    0|'') exit 0 ;;
    *) fail '请选择列出的编号。' ;;
  esac
  echo '操作只影响这台节点。系统禁用远程执行时，允许选项不会生效。'
  fwd_section "$name"
  if [[ $key == enable-terminal ]]; then
    echo '  授权后在「节点状态（新）」的管理员视角'
    echo '  打开节点操作中的「在线终端」。'
    echo '  需可信 HTTPS 或直连本机面板。'
  fi
  fwd_item 1 '允许' '' "$FWD_WARN"
  fwd_item 2 '禁止'
  fwd_prompt '返回节点菜单'
  IFS= read -r choice || exit 0
  case "$choice" in
    1)
      if [[ $key == enable-terminal ]]; then
        node_approve '允许后，面板管理员可用节点进程的权限（通常为 root）在本机执行命令。确认信任所有管理员？' || exit 0
      elif [[ $key == enable-uninstall ]]; then
        node_approve '允许后，面板管理员可中断全部转发并删除本节点的服务、程序、启动配置、通信代理和身份记录。确认信任所有管理员？' || exit 0
      elif [[ $key == enable-upgrade ]]; then
        echo '面板可替换本机节点程序。仅支持 HTTPS 或直连本机面板，请确认升级来源可信。'
      fi
      val=true; name="允许$name" ;;
    2) val=false; name="禁止$name" ;;
    0|'') exit 0 ;;
    *) fail '请选择列出的编号。' ;;
  esac
  node_confirm "$name。" || exit 0
  node_local_option "$key" "$val"
)
NODE_SETTINGS
  echo 'node_menu "$@"'
}
# END FWD_NODE_MANAGER
write_node_manager > "$STAGE/manage.sh"
bash -n "$STAGE/manage.sh"
chmod 700 "$STAGE/manage.sh"

# 只更新安装器自己管理的行，用户的环境文件不在安装器中执行。
if [ "${NYA_PROXY+x}" = x ]; then
  if [ -f "$DIR/env.sh" ]; then
    awk '!/^(export NYA_PROXY=|unset NYA_PROXY).* # fwdpanel-managed-proxy$/' "$DIR/env.sh" > "$STAGE/env.sh"
  fi
  if [ -n "$NYA_PROXY" ]; then
    printf 'export NYA_PROXY=%q # fwdpanel-managed-proxy\n' "$NYA_PROXY" >> "$STAGE/env.sh"
  else
    : >> "$STAGE/env.sh"
  fi
  bash -n "$STAGE/env.sh" 2>/dev/null || fail "env.sh 语法错误，已保留现有配置"
elif [ ! -e "$DIR/env.sh" ]; then
  : > "$STAGE/env.sh"
fi

# 下载、校验和所有备份均在停服前完成。普通升级保留原启动脚本、服务和用户设置。
fwd_trusted_path /opt || fail '请检查 /opt 的属主及写入权限。'
if [[ -e $DIR || -L $DIR || -e $UNIT_PATH || -L $UNIT_PATH ]]; then
  [[ -d $DIR && -f $UNIT_PATH && -f $DIR/start.sh ]] &&
    fwd_trusted_path "$DIR" && fwd_trusted_path "$UNIT_PATH" && fwd_trusted_path "$DIR/start.sh" &&
    has_service_line "$UNIT_PATH" "ExecStart=$DIR/start.sh" && has_service_line "$DIR/start.sh" 'exec ./nodeclient *' ||
    fail '服务或目录在安装期间发生变化，或权限不安全，拒绝覆盖。'
  if command -v flock >/dev/null; then
    exec 9<"$DIR" && flock -n 9 || fail '该节点正在管理或升级，请稍后再试。'
  elif [[ -e /opt/.$NAME.menu ]]; then
    fail '请先关闭该节点的管理菜单。'
  fi
fi
if [[ -e $DIR/manage.sh ]]; then
  node_owned_manager "$DIR/manage.sh" || fail '管理脚本发生变化，拒绝覆盖。'
fi
if [[ -e /opt/$NAME.uninstall.sh ]]; then
  node_owned_uninstall "/opt/$NAME.uninstall.sh" || fail '卸载脚本发生变化，拒绝覆盖。'
fi
files=(nodeclient manage.sh uninstall)
dest=("$DIR/nodeclient" "$DIR/manage.sh" "/opt/$NAME.uninstall.sh")
if [ -e "$STAGE/env.sh" ]; then
  chmod 600 "$STAGE/env.sh"
  files+=(env.sh)
  dest+=("$DIR/env.sh")
fi
if [ "$MODE" = install ]; then
  files+=(start.sh panel.url unit)
  dest+=("$DIR/start.sh" "$DIR/panel.url" "$UNIT_PATH")
fi
for i in "${!files[@]}"; do
  [[ ! -L ${dest[i]} ]] || fail "安装目标不能使用符号链接"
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
echo "节点 $NAME 安装完成。修改通信代理、重新加载配置或查看状态，请打开本机菜单。"
fwd_menu_hint
[ -f "$SYSCTL_FILE" ] && echo "系统网络参数在 $SYSCTL_FILE（卸载节点端不会删除它）。" || true
