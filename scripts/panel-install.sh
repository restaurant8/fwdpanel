#!/bin/bash
# 面板一键安装，以 root 运行。两种用法：
#   在线:  bash <(curl -fLSs https://github.com/restaurant8/fwdpanel/releases/latest/download/install.sh)
#          自动从 GitHub Releases 下载最新的发布包，不需要自己编译。
#   离线:  把发布包解压后，在目录里运行 bash install.sh
# 两种用法的参数相同：
#   bash install.sh                         # 1/2 快速安装，3 自定义数据库、注册、密码和下载代理
#   bash install.sh -port 9000              # 不提问，HTTP，监听指定端口
#   bash install.sh -domain ny.example.com  # 不提问，自动申请 HTTPS 证书，监听 443/80（域名需已解析到本机）
#   bash install.sh -domain admin.example.com,node.example.com  # 管理和节点使用不同的域名
# 安装后可用 bash /opt/fwdpanel/manage.sh -domain new.example.com,node.example.com 原地换域名。
# -domain 给出完整列表。-admin 仅切换首选地址并保留旧域名，-port 切换为 HTTP。
# 已经装过时不带参数再运行一次即为升级：只替换程序，保留数据和原来的全部启动参数。
# 0.9.2 起也可以不登录服务器，直接在面板的「仪表盘」里点「一键升级」。
# 环境变量（仅在线安装）：REPO=用户/仓库 换下载来源；VERSION=v0.9.0 安装指定版本（默认最新）。
# INSTALL_PROXY 指定安装代理，PANEL_MIRRORS 为逗号分隔的发布目录地址。
# PANEL_PACKAGE_SHA256 可固定在线压缩包摘要，PANEL_SHA256 可固定面板程序摘要。
# NO_DOWNLOAD=1 仅安装同目录下已校验的本地程序。AUTO_INSTALL_DEPS=0 禁止自动补装依赖。
set +x
set +a
set -e
umask 077
# 避免继承同名环境变量的导出属性。只有首次初始化的面板子进程可见自定密码。
unset DB_DSN NEW_ADMIN_PASSWORD PANEL_ADMIN_PASSWORD REPLY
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

DIR=/opt/fwdpanel
UNIT=/etc/systemd/system/fwdpanel.service

normalize_domains() {
  local LC_ALL=C name label names=() labels=() seen="" raw="$1"
  local upper=ABCDEFGHIJKLMNOPQRSTUVWXYZ lower=abcdefghijklmnopqrstuvwxyz i
  [[ -n $raw && $raw != *$'\n'* && $raw != *$'\r'* && $raw != *, ]] || return 1
  IFS=, read -r -a names <<< "$raw"
  (( ${#names[@]} >= 1 && ${#names[@]} <= 8 )) || return 1
  for name in "${names[@]}"; do
    name="${name#"${name%%[![:blank:]]*}"}"
    name="${name%"${name##*[![:blank:]]}"}"
    # 此处发生在确认补装依赖之前，也需兼容缺少 tr 的系统。
    if [[ $name == *[A-Z]* ]]; then
      for ((i=0; i<26; i++)); do name="${name//${upper:i:1}/${lower:i:1}}"; done
    fi
    [[ ${#name} -le 253 && $name == *.* && $name != *. && $name != .* && $name != *..* &&
       $name != *.localhost && ${name##*.} =~ [a-z] && ! ${name##*.} =~ ^0x[0-9a-f]*$ &&
       ,$seen, != *",$name,"* ]] || return 1
    IFS=. read -r -a labels <<< "$name"
    for label in "${labels[@]}"; do
      [[ $label =~ ^[a-z0-9-]{1,63}$ && $label != -* && $label != *- ]] || return 1
    done
    seen="${seen:+$seen,}$name"
  done
  printf '%s' "$seen"
}

select_address() {
  [ "$#" = 2 ] || fail "请提供 -domain 管理域名,节点域名 或 -port 端口"
  PORT="" DOMAIN=""
  case "$1" in
    -domain)
      DOMAIN="$(normalize_domains "$2")" || {
        echo "请填写 1 至 8 个不同的域名，以英文逗号分隔。只支持 ASCII 或 Punycode，不含协议、IP、路径或端口。" >&2
        return 1
      }
      ARGS="-domain $DOMAIN"
      ;;
    -port)
      [[ $2 =~ ^[0-9]{1,5}$ && 10#$2 -ge 1 && 10#$2 -le 65535 ]] || {
        echo "端口必须在 1 至 65535 之间" >&2
        return 1
      }
      PORT=$((10#$2))
      ARGS="-listen :$PORT"
      ;;
    *) fail "请选择 -domain 或 -port" ;;
  esac
}

show_address() {
  local ip rest
  if [ -n "$DOMAIN" ]; then
    echo "面板地址  https://${DOMAIN%%,*}"
    if [[ $DOMAIN == *,* ]]; then
      rest="${DOMAIN#*,}"
      echo "节点默认通信地址  https://${rest%%,*}（站点设置可覆盖）"
      if [[ $rest == *,* ]]; then echo "保留的过渡域名  ${rest#*,}"; fi
    fi
    echo "管理地址变更时请保留节点通信域名。节点改用新地址后，再从完整列表中移除旧域名。"
    echo "各域名须解析到本机并放行 80 和 443。启动成功不代表已取得证书。"
  elif [ -n "$PORT" ]; then
    ip="$(hostname -I 2>/dev/null || true)"
    ip="${ip%% *}"
    echo "面板地址  http://${ip:-本机IP}:$PORT"
    echo "HTTP 只建议用于本地测试或由反向代理提供 HTTPS。"
  else
    echo "面板地址沿用原有服务配置。"
  fi
}

check_service_paths() {
  [[ ! -L $UNIT && ! -L $DIR && ! -L $DIR/panel && ! -L $DIR/data && ! -L $DIR/manage.sh &&
     ! -L $DIR/data/database.yml && ! -L $DIR/data/admin-password.txt && ! -L $DIR/data/panel.db ]] ||
    fail "面板安装路径不能是符号链接"
  [[ ( ! -e $UNIT || -f $UNIT ) && ( ! -e $DIR/panel || -f $DIR/panel ) &&
     ( ! -e $DIR/data || -d $DIR/data ) ]] || fail "请检查面板安装目录和服务文件"
  [[ -f $UNIT || ! -e $DIR/data/database.yml ]] || fail "已有外部数据库配置但服务文件缺失，请先确认原有安装，避免切换数据库"
  if [ -e "$DIR/manage.sh" ]; then
    local line
    if [ -f "$DIR/manage.sh" ]; then
      while IFS= read -r line; do
        if [ "$line" = '# fwdpanel address manager' ]; then return 0; fi
      done < "$DIR/manage.sh"
    fi
    fail "已有其它 manage.sh，拒绝覆盖"
  fi
}

# 只识别安装器生成的单行启动命令。拒绝包装命令、变量展开、自定义监听和多重地址参数。
# 不把已有参数传给 shell，也不重新拼接可能含有数据库凭据的其它参数。
rewrite_address() {
  awk -v dir="$DIR" -v replacement="$1" '
    /^[[:space:]]*[#;]/ { if (replacement != "") print; next }
    /\\[[:space:]]*$/ { bad=1 }
    /^[[:space:]]*\[/ { service=($0 == "[Service]") }
    /^[[:space:]]*WorkingDirectory[[:space:]]*=/ {
      if (!service) bad=1
      wd=$0
      dirs++
    }
    /^[[:space:]]*ExecStart[[:space:]]*=/ {
      starts++
      if (!service || $1 != "ExecStart=" dir "/panel" || /["\047\\$%;]/) bad=1
      for (i=2; i<=NF; i++) {
        if ($i == "-config" && $(i+1) == dir "/data/database.yml") {
          external++
          i++
          continue
        }
        if ($i ~ /^--?(db|ha-id)(=|$)/) otherDB++
        if ($i == "--" || $i ~ /^--?(config|c|tls-cert|tls-key|clean|copy-database|rename-user|reset-password|version)(=|$)/) bad=1
        if ($i ~ /^--?(domain|listen)(=|$)/) {
          if (!(($i == "-domain" && $(i+1) ~ /^[A-Za-z0-9.,-]+$/) ||
                ($i == "-listen" && $(i+1) ~ /^:[0-9]+$/))) bad=1
          old=$i " " $(i+1)
          addresses++
        }
      }
      if (!match($0, /[[:blank:]]-(domain|listen)[[:blank:]]+[^[:blank:]]+/)) bad=1
      else $0=substr($0,1,RSTART) replacement substr($0,RSTART+RLENGTH)
    }
    replacement != "" { print }
    END {
      if (external > 1 || (external && otherDB) || wd != "WorkingDirectory=" dir (external ? "/data" : "")) bad=1
      if (bad || starts != 1 || dirs != 1 || addresses != 1) exit 1
      if (replacement == "") print old
    }' "$2"
}
check_managed_unit() {
  local fragment overrides
  [[ -f $UNIT && -f $DIR/panel && -x $DIR/panel ]] || fail "未找到本项目已安装的面板或服务"
  [[ ! -e $DIR/config.yml && ! -L $DIR/config.yml ]] || fail "存在手动 YAML 配置，请核对配置后自行修改"
  if grep -Fq -- "-config $DIR/data/database.yml " "$UNIT"; then
    [ -f "$DIR/data/database.yml" ] && grep -Fqx '# fwdpanel database' "$DIR/data/database.yml" ||
      fail "外部数据库配置缺失或由用户自行管理，请手动核对"
  fi
  fragment="$(systemctl show --property=FragmentPath --value fwdpanel.service)" || fail "无法读取服务路径"
  overrides="$(systemctl show --property=DropInPaths --value fwdpanel.service)" || fail "无法读取服务覆盖配置"
  [[ $fragment == "$UNIT" && -z $overrides ]] || fail "服务路径或覆盖配置不符合安装器预期，请手动核对"
}
restore_address() {
  local rc=$?
  trap - EXIT INT TERM HUP
  if cp -p "$TMP/old.unit" "$TMP/restore" && mv -f "$TMP/restore" "$UNIT" &&
     systemctl daemon-reload && systemctl restart fwdpanel && sleep 2 && systemctl is-active --quiet fwdpanel; then
    rm -rf "$TMP"
    echo "新地址未生效，已恢复原服务配置并重启面板" >&2
  else
    echo "自动恢复未完成，请检查 $TMP/old.unit 和 journalctl -u fwdpanel" >&2
  fi
  exit "$rc"
}
manage_address() {
  local old original name names=()
  [[ ${BASH_SOURCE[0]} == "$DIR/manage.sh" && $0 == "$DIR/manage.sh" ]] || fail "请用 bash $DIR/manage.sh 运行"
  [ "$(id -u)" = 0 ] || fail "请用 root 运行"
  [ "$#" = 2 ] || fail "用法：bash $DIR/manage.sh -admin 新管理域名 | -domain 完整域名列表 | -port HTTP端口"
  if [ "$1" = -admin ]; then
    [[ $2 != *,* ]] || fail "-admin 只接受一个管理域名"
    select_address -domain "$2"
  else
    select_address "$@"
  fi
  check_service_paths
  check_managed_unit
  systemctl is-active --quiet fwdpanel || fail "面板服务当前未运行，请先检查服务状态"
  TMP="$(mktemp -d "${UNIT%/*}/.fwdpanel.XXXXXXXX")"
  trap 'rm -rf "$TMP"' EXIT
  cp -p "$UNIT" "$TMP/old.unit"
  old="$(rewrite_address "" "$TMP/old.unit")" || fail "启动命令含有手动配置或不明确的地址参数，拒绝自动修改"
  if [ "$1" = -admin ]; then
    [[ $old == "-domain "* ]] || fail "原服务未使用自动 HTTPS，请用 -domain 指定完整域名列表"
    original="$(normalize_domains "${old#-domain }")" || fail "原域名列表无效，请用 -domain 指定完整列表"
    IFS=, read -r -a names <<< "$original"
    # 第二项是新节点的默认地址。换管理域名时始终保留它，单域名旧面板则沿用原地址。
    if [ "$DOMAIN" = "${names[0]}" ]; then
      DOMAIN="$original"
    else
      [ "$DOMAIN" != "${names[1]:-}" ] || fail "该地址已是节点通信域名。如需调整节点地址，请用 -domain 指定完整域名列表"
      if [ "${#names[@]}" -ge 2 ]; then DOMAIN="$DOMAIN,${names[1]}"; fi
      DOMAIN="$DOMAIN,${names[0]}"
      for name in "${names[@]:2}"; do
        if [ "$name" != "${DOMAIN%%,*}" ]; then DOMAIN="$DOMAIN,$name"; fi
      done
    fi
    select_address -domain "$DOMAIN"
  fi
  cp -p "$TMP/old.unit" "$TMP/new.unit"
  rewrite_address "$ARGS" "$TMP/old.unit" > "$TMP/new.unit" || fail "无法修改服务配置"
  if cmp -s "$TMP/new.unit" "$TMP/old.unit"; then
    echo "地址未改变，面板无需重启"
    show_address
    return 0
  fi
  cmp -s "$TMP/old.unit" "$UNIT" || fail "服务配置已被其它进程修改，请检查后重试"
  if [ -n "$PORT" ]; then
    echo "切换到 HTTP 端口。原有 HTTPS 节点需要反向代理继续提供原地址。"
  fi
  trap restore_address EXIT
  trap 'exit 130' INT TERM HUP
  mv -f "$TMP/new.unit" "$UNIT"
  systemctl daemon-reload
  systemctl restart fwdpanel
  sleep 2
  systemctl is-active --quiet fwdpanel || fail "新地址启动失败"
  trap 'rm -rf "$TMP"' EXIT
  trap - INT TERM HUP
  show_address
}

PORT="" DOMAIN="" ARGS="" KEEP_EXEC="" ADVANCED=0
DATABASE=SQLite DB_DSN="" HA_ID="" NEW_ADMIN_PASSWORD="" REGISTER=true
DB_FILE="$DIR/data/database.yml"
ARGC=$#
if [ "$#" = 1 ] && [[ $1 == -h || $1 == --help ]]; then
  printf '%s\n' '面板安装与升级' \
    '  bash install.sh                 首次交互安装。选 3 设置外部数据库、注册、密码和下载代理。' \
    '  bash install.sh -port 8080      HTTP，适合测试或配合反向代理。' \
    '  bash install.sh -domain admin.example.com,nodes.example.com   自动 HTTPS。' \
    '已有服务时无参数运行会保留原配置并升级。无终端、无参数首次安装使用 HTTP 8080。' \
    '脚本旁有 panel 时使用本地包。NO_DOWNLOAD=1 限定离线，AUTO_INSTALL_DEPS=0 关闭补装。'
  exit 0
fi
if [ "$#" -gt 0 ]; then select_address "$@"; fi

fwd_check_host
case "${BASH_SOURCE[0]}" in
  */*) SRC="${BASH_SOURCE[0]%/*}/" ;;
  *) SRC=. ;;
esac
SRC="$(CDPATH= cd -- "$SRC" 2>/dev/null && pwd -P || true)"
ONLINE=0
if [ -z "$SRC" ] || [ ! -f "$SRC/panel" ]; then
  [ -z "${NO_DOWNLOAD:-}" ] || fail "NO_DOWNLOAD 已设置，未找到本地 panel"
  # 脚本旁边没有 panel 程序：在线安装，稍后从 GitHub Releases 下载
  ONLINE=1
fi

check_service_paths
ask() { # 提示语 默认值 -> 用户输入（回车取默认值）
  read -r -p "$1" REPLY </dev/tty || fail "未读取到输入，已取消"
  REPLY="${REPLY:-$2}"
}
ask_secret() {
  IFS= read -r -s -p "$1" REPLY </dev/tty || fail "未读取到输入，已取消"
  printf '\n' >&2
}
yes_no() {
  ask "$1" "$2"
  case "$REPLY" in
    [yY]|[yY][eE][sS]) return 0 ;;
    [nN]|[nN][oO]) return 1 ;;
    *) fail "请输入 y 或 n，已取消" ;;
  esac
}
confirm() {
  yes_no "$1" "${2:-y}" || { echo "已取消"; exit 0; }
}
ask_address() {
  while :; do
    ask "$2" "$3"
    if [[ $REPLY == q || $REPLY == Q ]]; then echo "已取消"; exit 0; fi
    if select_address "$1" "$REPLY"; then return 0; fi
    [ "$ADVANCED" = 1 ] || exit 1
    echo "请重新输入，或输入 q 取消。"
  done
}

# 只有在本机没有旧库、程序或自定义配置时才允许改用外部库或自定初始密码。
fresh_install() {
  local path
  for path in "$UNIT" "$DIR/panel" "$DIR/config.yml" "$DIR/data"/panel.db{,-wal,-shm,-journal} \
              "$DIR/data/admin-password.txt" "$DB_FILE"; do
    [[ ! -e $path && ! -L $path ]] || return 1
  done
}

choose_database() {
  local LC_ALL=C REPLY
  echo "  1) SQLite 单机，直接使用本机文件，无需数据库服务"
  echo "  2) PostgreSQL 单机    3) MySQL 单机    4) PostgreSQL 多面板高可用"
  ask '数据库模式 [1/2/3/4]，默认 1: ' 1
  case "$REPLY" in
    1) return 0 ;;
    2) DATABASE=PostgreSQL ;;
    3) DATABASE=MySQL ;;
    4) DATABASE='PostgreSQL HA' ;;
    *) fail "请选择 1 至 4，已取消" ;;
  esac
  fresh_install || fail "检测到现有数据或配置。请先备份并按迁移说明操作，安装器不会自动换库"
  echo "请事先准备专用数据库和账号。连接串仅写入 $DB_FILE（权限 0600）。"
  echo "若库里已有数据，请先停止旧单机写入并备份。程序会更新数据库结构，回滚不会还原数据库。"
  if [ "$DATABASE" = 'PostgreSQL HA' ]; then
    echo "各面板须连接同一 PostgreSQL 可写库。首次启用后仅支持 HA 模式，数据库主备和入口需另行部署。"
  fi
  if [ "$DATABASE" = MySQL ]; then
    echo '格式参考 mysql://user:password@tcp(db.example.com:3306)/panel?charset=utf8mb4&parseTime=true&tls=true'
  else
    echo '格式参考 postgres://user:password@db.example.com:5432/panel?sslmode=verify-full'
    echo '或 postgres://host=db1,db2 dbname=panel user=app passfile=/etc/fwdpanel/pgpass sslmode=verify-full'
  fi
  ask_secret '请粘贴完整连接串（不回显）: '
  [[ ${#REPLY} -le 4096 && $REPLY != *[[:cntrl:]]* && $REPLY != *$'\xc2\x85'* &&
     $REPLY != *$'\xe2\x80\xa8'* && $REPLY != *$'\xe2\x80\xa9'* ]] || fail "连接串格式无效"
  if [ "$DATABASE" = MySQL ]; then
    [[ $REPLY =~ ^mysql://.+@(tcp|unix)\([^\)]+\)/[^/?[:space:]]+(\?.*)?$ ]] ||
      fail "请检查 MySQL 连接串，包含协议、服务器地址和库名"
  else
    [[ $REPLY =~ ^postgres://[^/[:space:]]+/[^/?[:space:]]+(\?[^[:space:]]*)?$ ||
       ( $REPLY == postgres://host=?* && $REPLY == *" dbname="?* ) ]] ||
      fail "请检查 PostgreSQL 连接串，包含协议、服务器地址和库名"
  fi
  DB_DSN="$REPLY"
  if [ "$DATABASE" = 'PostgreSQL HA' ]; then
    ask '本机实例 ID（各台须不同，例如 panel-a）: ' ''
    [[ $REPLY =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$ ]] || fail "实例 ID 需 1 至 63 位，首位字母或数字，可含 . _ -"
    HA_ID="$REPLY"
  fi
}

advanced_options() {
  local LC_ALL=C REPLY
  choose_database
  if ! yes_no '允许用户自行注册？[y/N] ' n; then REGISTER=false; fi
  ARGS="$ARGS -allow-register=$REGISTER"
  if [ "$DATABASE" = SQLite ] && fresh_install; then
    ask_secret '设置 admin 密码（不回显，6 至 72 字节，建议 12 位以上。回车自动生成）: '
    if [ -n "$REPLY" ]; then
      [[ ${#REPLY} -ge 6 && ${#REPLY} -le 72 && $REPLY != *[[:cntrl:]]* && $REPLY == *[![:space:]]* ]] ||
        fail "密码需 6 至 72 字节，不能全为空格或含控制字符"
      NEW_ADMIN_PASSWORD="$REPLY"
      ask_secret '再次输入 admin 密码: '
      [ "$NEW_ADMIN_PASSWORD" = "$REPLY" ] || fail "两次输入的密码不一致，已取消"
    fi
  fi
  if [ "$ONLINE" = 1 ]; then
    echo "安装代理只用于本次下载和补装依赖，支持 http、https、socks5、socks5h。"
    ask_secret '安装代理链接（不回显，回车沿用环境设置）: '
    if [ -n "$REPLY" ]; then INSTALL_PROXY="$REPLY"; fi
  fi
}

if [ "$ARGC" = "0" ] && [ -f "$UNIT" ]; then
  # 已经装过、这次又没给参数：当作升级，沿用上次的域名/端口设置
  while IFS= read -r old || [ -n "$old" ]; do
    [[ $old == ExecStart=* ]] || continue
    KEEP_EXEC=1
    if [[ $old =~ [[:blank:]]-domain[[:blank:]]+([^[:blank:]]+) ]]; then
      DOMAIN="$(normalize_domains "${BASH_REMATCH[1]}")" || DOMAIN=""
    elif [[ $old =~ [[:blank:]]-listen[[:blank:]]+:([0-9]+) ]]; then
      PORT="${BASH_REMATCH[1]}"
    fi
    break
  done < "$UNIT"
  unset old
  [ -n "$KEEP_EXEC" ] || fail "无法识别已有服务启动命令，请先核对服务配置"
  echo "检测到已安装的面板，将升级程序并保留数据和原来的启动设置。"
  if [ -t 0 ]; then
    confirm '继续？[Y/n] '
  fi
elif [ "$ARGC" = "0" ] && [ -t 0 ]; then
  # 引导模式：没带参数、又是在终端里运行
  echo "===== 面板安装向导 ====="
  echo "快捷安装使用 SQLite，允许用户注册，自动生成首次登录密码。"
  echo "  1) 域名 + 自动 HTTPS（推荐。域名需要已经解析到这台服务器，并放行 80 和 443 端口）"
  echo "  2) IP + 端口，HTTP（不加密，只建议测试时用）"
  echo "  3) 高级安装（访问方式、数据库或高可用、用户注册、初始密码和在线下载代理）"
  ask '请选择 [1/2/3]，默认 2: ' 2
  if [ "$REPLY" = 3 ]; then
    ADVANCED=1
    ask '访问方式 1 域名 + 自动 HTTPS，2 IP + HTTP 端口，默认 2: ' 2
  fi
  if [ "$REPLY" = 1 ]; then
    echo "首个域名用于管理，建议为节点单独保留第二个域名。所有地址均连接同一个面板。"
    echo "可输入 1 至 8 个域名，以英文逗号分隔，不含协议、路径或端口。"
    ask_address -domain '请输入域名（例如 admin.example.com,node.example.com）: ' ''
    echo "将使用 Let's Encrypt 自动申请证书，这表示你同意它的服务条款。"
  elif [ "$REPLY" = 2 ]; then
    ask_address -port '请输入面板端口，默认 8080: ' 8080
  else
    fail "请选择 1 或 2，已取消"
  fi
  if [ "$ADVANCED" = 1 ]; then advanced_options; fi
  echo
  echo "===== 安装配置确认 ====="
  show_address
  echo "即将安装到 $DIR，设为 systemd 开机自启。"
  echo "数据库  $DATABASE${HA_ID:+，实例 $HA_ID}"
  if [ -n "$HA_ID" ]; then
    echo "主备选举由数据库协调。请确保各入口只把流量发给 /readyz 返回 200 的主面板。"
  fi
  if [ "$REGISTER" = true ]; then echo "用户注册  允许，可在站点设置中关闭"
  else echo "用户注册  由启动参数 -allow-register=false 禁用"; fi
  if [ -n "$NEW_ADMIN_PASSWORD" ]; then echo "管理员  admin，使用自定密码，不生成密码文件"
  elif fresh_install; then echo "管理员  空库自动生成 admin 和密码文件，已有用户时保留原账号"
  else echo "管理员  保留现有账号"; fi
  if [ "$ONLINE" = 1 ]; then
    echo "在线安装  下载并校验发布包${INSTALL_PROXY:+，本次使用安装代理}"
    if [ "${AUTO_INSTALL_DEPS:-1}" = 1 ]; then echo "缺少基础依赖时通过系统软件源自动补装。"; fi
  else
    echo "离线安装  校验本地程序，不下载或补装软件包。"
  fi
  if [ -n "$DB_DSN" ]; then
    confirm '已核对目标数据库并备份，确认连接并安装？[y/N] ' n
  else
    confirm '确认安装？[Y/n] '
  fi
fi
if [ -z "$ARGS" ] && [ -z "$KEEP_EXEC" ]; then select_address -port 8080; fi
fwd_install_deps panel "$ONLINE"
case "$(uname -m)" in
  x86_64 | amd64) ARCH=amd64 ;;
  aarch64 | arm64) ARCH=arm64 ;;
  *) fail "不支持的架构: $(uname -m)" ;;
esac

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
fetch_file() {
  if [ -n "${INSTALL_PROXY:-}" ]; then
    local -x http_proxy="$INSTALL_PROXY" https_proxy="$INSTALL_PROXY" NO_PROXY= no_proxy=
  fi
  curl -q -fgLs --proto '=https' --proto-redir '=https' --max-redirs 5 \
    --connect-timeout 8 --max-time 240 --retry 2 --retry-delay 1 --retry-connrefused --retry-max-time 260 \
    --max-filesize "$3" -o "$2" "$1" 2>/dev/null
}

mkdir -p /opt
TMP="$(mktemp -d /opt/.fwdpanel.XXXXXXXX)"
trap 'rm -rf "$TMP"' EXIT
if [ "$ONLINE" = "1" ]; then
  REPO="${REPO:-restaurant8/fwdpanel}"
  PKG="fwdpanel_linux_$ARCH.tar.gz"
  if [ -n "${VERSION:-}" ]; then
    BASE="https://github.com/$REPO/releases/download/$VERSION"
  else
    BASE="https://github.com/$REPO/releases/latest/download"
  fi
  echo "正在下载 $PKG（${VERSION:-最新版本}）..."
  expected="${PANEL_PACKAGE_SHA256:-}"
  if [ -z "$expected" ]; then
    fetch_file "$BASE/sha256sums.txt" "$TMP/sums" 65536 || fetch_file "$BASE/SHA256SUMS" "$TMP/sums" 65536 ||
      fail "下载校验清单失败，请检查安装代理或提供 PANEL_PACKAGE_SHA256"
    expected="$(manifest_digest "$TMP/sums" "$PKG")" || fail "校验清单中缺少该发布包，或存在重复项"
  fi
  [[ $expected =~ ^[[:xdigit:]]{64}$ ]] || fail "发布包 SHA256 格式无效"
  [[ ${PANEL_MIRRORS:-} != *$'\n'* ]] || fail "镜像地址不能跨行"
  IFS=, read -r -a sources <<< "${PANEL_MIRRORS:-}"
  sources+=("$BASE")
  [ "${#sources[@]}" -le 8 ] || fail "下载地址最多配置 8 个"
  for base in "${sources[@]}"; do
    [[ $base =~ ^https://[^[:space:][:cntrl:]@?#\\]+$ ]] || fail "无效的面板发布目录地址"
    if fetch_file "${base%/}/$PKG" "$TMP/$PKG" 536870912 && verify_digest "$TMP/$PKG" "$expected"; then
      # 仅提取所需的普通程序字节，不使用压缩包提供的路径或脚本。
      tar xOzf "$TMP/$PKG" fwdpanel/panel > "$TMP/panel" || fail "发布包无法解压"
      break
    fi
    echo "该线路下载失败或文件 SHA256 不符" >&2
  done
  [ -s "$TMP/panel" ] || fail "未获取到已校验的面板程序"
else
  [[ ! -L $SRC/panel ]] || fail "离线程序不能是符号链接"
  cp "$SRC/panel" "$TMP/panel"
  if [ -f "$SRC/SHA256SUMS" ]; then
    verify_digest "$TMP/panel" "$(manifest_digest "$SRC/SHA256SUMS" panel)" || fail "离线面板 SHA256 校验失败"
    verify_digest "$SRC/install.sh" "$(manifest_digest "$SRC/SHA256SUMS" install.sh)" || fail "离线脚本校验失败"
  elif [ -z "${PANEL_SHA256:-}" ]; then
    fail "缺少离线 SHA256SUMS，请提供已核实的 PANEL_SHA256"
  fi
fi
if [ -n "${PANEL_SHA256:-}" ]; then
  verify_digest "$TMP/panel" "$PANEL_SHA256" || fail "面板程序与固定 SHA256 不符"
fi

[[ $(head -c 4 "$TMP/panel") == $'\177ELF' ]] || fail "安装文件不是 Linux 程序"
MACHINE="$(od -An -tu2 -j18 -N2 "$TMP/panel" | tr -d '[:space:]')"
case "$ARCH:$MACHINE" in
  arm64:183 | amd64:62) ;;
  *) fail "面板程序与本机架构不匹配" ;;
esac
chmod 700 "$TMP/panel"
# 生成独立的本机管理入口，不包含安装和下载逻辑。兼容 bash <(curl ...) 启动。
{
  echo '#!/bin/bash'
  echo '# fwdpanel address manager'
  echo 'set +x'
  echo 'set -e'
  echo 'umask 077'
  printf 'DIR=%q\nUNIT=%q\n' "$DIR" "$UNIT"
  declare -f fail normalize_domains select_address show_address check_service_paths \
    rewrite_address check_managed_unit restore_address manage_address
  echo 'manage_address "$@"'
} > "$TMP/manage.sh"
bash -n "$TMP/manage.sh"
chmod 700 "$TMP/manage.sh"

check_service_paths
if [ -n "$DB_DSN" ] || [ -n "$NEW_ADMIN_PASSWORD" ]; then
  fresh_install || fail "安装期间检测到已有程序、数据或配置，已取消"
fi
if [ -f "$UNIT" ] && [ -z "$KEEP_EXEC" ]; then
  check_managed_unit
  cp -p "$UNIT" "$TMP/unit"
  rewrite_address "$ARGS" "$UNIT" > "$TMP/unit" || fail "原启动命令含有手动配置，拒绝自动修改"
elif [ ! -f "$UNIT" ]; then
  WORK_DIR="$DIR"
  DB_ARGS="-db $DIR/data/panel.db"
  if [ -n "$DB_DSN" ]; then
    # 单引号中的单引号按 YAML 规则重复一次。连接串绝不进入 ExecStart。
    {
      echo '# fwdpanel database'
      quote="'"
      printf "database-path: '%s'\n" "${DB_DSN//$quote/$quote$quote}"
      if [ -n "$HA_ID" ]; then printf "ha-id: '%s'\n" "$HA_ID"; fi
    } > "$TMP/database.yml"
    unset DB_DSN
    chmod 600 "$TMP/database.yml"
    WORK_DIR="$DIR/data"
    DB_ARGS="-config $DB_FILE"
  fi
  cat > "$TMP/unit" <<UNIT
[Unit]
Description=forward panel
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=$DIR/panel $DB_ARGS $ARGS
WorkingDirectory=$WORK_DIR
UMask=0077
Restart=always
RestartSec=3
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
UNIT
  chmod 644 "$TMP/unit"
fi
mkdir -p "$DIR/data"
chmod 700 "$DIR/data"
CUSTOM_PASSWORD=0
if [ -n "$NEW_ADMIN_PASSWORD" ]; then
  # 用已校验的面板初始化新库，仅将密码传给此次运行。不把凭据写进启动文件或命令行。
  fresh_install || fail "检测到已有安装，请沿用原有管理员账号"
  (cd "$DIR" && MIGRATE=1 ADMIN=admin PANEL_ADMIN_PASSWORD="$NEW_ADMIN_PASSWORD" \
    "$TMP/panel" -db "$DIR/data/panel.db") || fail "初始化管理员失败，请检查数据目录"
  unset NEW_ADMIN_PASSWORD
  [ -s "$DIR/data/panel.db" ] || fail "管理员初始化未生成数据库，请检查数据目录"
  CUSTOM_PASSWORD=1
fi
if [ -f "$DIR/panel" ]; then cp -p "$DIR/panel" "$TMP/old.panel"; fi
if [ -f "$DIR/manage.sh" ]; then cp -p "$DIR/manage.sh" "$TMP/old.manage"; fi
active=0 enabled=0 installed_db_config=0
if [ -f "$UNIT" ]; then
  cp -p "$UNIT" "$TMP/old.unit"
  if systemctl is-active --quiet fwdpanel; then active=1; fi
  if systemctl is-enabled --quiet fwdpanel; then enabled=1; fi
fi
restore_panel() {
  local rc=$? failed=0
  trap - EXIT INT TERM HUP
  set +e
  systemctl stop fwdpanel 2>/dev/null
  if [ "$enabled" = 0 ]; then systemctl disable fwdpanel 2>/dev/null; fi
  if [ "$installed_db_config" = 1 ]; then rm -f "$DB_FILE" || failed=1; fi
  if [ -f "$TMP/old.panel" ]; then cp -p "$TMP/old.panel" "$DIR/panel" || failed=1
  else rm -f "$DIR/panel" || failed=1; fi
  if [ -f "$TMP/old.manage" ]; then cp -p "$TMP/old.manage" "$DIR/manage.sh" || failed=1
  else rm -f "$DIR/manage.sh" || failed=1; fi
  if [ -f "$TMP/old.unit" ]; then cp -p "$TMP/old.unit" "$UNIT" || failed=1
  else rm -f "$UNIT" || failed=1; fi
  systemctl daemon-reload || failed=1
  if [ "$enabled" = 1 ]; then systemctl enable fwdpanel || failed=1; fi
  if [ "$active" = 1 ]; then
    systemctl restart fwdpanel && sleep 2 && systemctl is-active --quiet fwdpanel || failed=1
  fi
  if [ "$failed" = 0 ]; then
    rm -rf "$TMP"
    echo "已恢复原程序和服务配置，未回退数据库" >&2
  else
    echo "恢复未完成，请检查备份 $TMP 和 journalctl -u fwdpanel" >&2
  fi
  exit "$rc"
}
if [ -f "$UNIT" ]; then systemctl stop fwdpanel; fi
trap restore_panel EXIT
trap 'exit 130' INT TERM HUP
if [ -f "$TMP/database.yml" ]; then
  mv -n "$TMP/database.yml" "$DB_FILE"
  [ ! -f "$TMP/database.yml" ] || fail "配置文件已存在，拒绝覆盖"
  installed_db_config=1
fi
mv -f "$TMP/panel" "$DIR/panel"
mv -f "$TMP/manage.sh" "$DIR/manage.sh"
if [ -z "${KEEP_EXEC:-}" ]; then mv -f "$TMP/unit" "$UNIT"; fi
systemctl daemon-reload
systemctl enable --now fwdpanel
sleep 2
systemctl is-active --quiet fwdpanel || { echo "启动失败，请查看日志: journalctl -u fwdpanel -n 50"; exit 1; }
if [ -f "$DB_FILE" ] && [ -r /proc/net/tcp ] && [[ -n $PORT || -n $DOMAIN ]]; then
  # 连接外部数据库时进程虽已运行，初始化可能仍会失败。面板在连库、建表完成后才监听。
  printf -v listen_hex '%04X' "${PORT:-443}"
  sockets=(/proc/net/tcp)
  if [ -r /proc/net/tcp6 ]; then sockets+=(/proc/net/tcp6); fi
  panel_listening() {
    local listeners pid fd link
    listeners="$(awk -v port=":$listen_hex" '$4 == "0A" && substr($2, length($2)-4) == port {
      printf " socket:[%s] ", $10
    }' "${sockets[@]}")" || return 1
    [ -n "$listeners" ] || return 1
    # 排除端口已被其他进程占用的情况。精简系统无法查询归属时，仍需确认服务和监听均存在。
    pid="$(systemctl show --property=MainPID --value fwdpanel.service 2>/dev/null)" || return 0
    [[ $pid =~ ^[0-9]+$ ]] && command -v readlink >/dev/null || return 0
    for fd in /proc/"$pid"/fd/*; do
      [[ -S $fd ]] || continue
      link="$(readlink "$fd")" || continue
      if [[ $listeners == *" $link "* ]]; then return 0; fi
    done
    return 1
  }
  for ((attempt=0; ; attempt++)); do
    systemctl is-active --quiet fwdpanel || fail "面板已退出，请检查数据库连接、权限和服务日志"
    if panel_listening; then break; fi
    (( attempt < 30 )) || fail "面板监听超时，请检查数据库连接、权限和服务日志"
    sleep 1
  done
fi
trap 'rm -rf "$TMP"' EXIT
trap - INT TERM HUP

echo
if [ -n "${KEEP_EXEC:-}" ]; then echo "================ 升级完成 ================"
else echo "================ 安装完成 ================"; fi
show_address
if [ "$CUSTOM_PASSWORD" = 1 ]; then
  echo "请使用管理员 admin 和刚设置的密码登录，密码未写入文件。"
elif [ -f "$DIR/data/admin-password.txt" ]; then
  echo "管理员 admin 的初始密码保存在 $DIR/data/admin-password.txt，首次登录后请修改密码并删除密码文件。"
fi
echo "查看日志:  journalctl -fu fwdpanel"
if [ -f "$DB_FILE" ]; then
  echo "外部数据库配置  $DB_FILE（含敏感信息）。请分别备份外部数据库和 $DIR/data。"
  if grep -q '^ha-id:' "$DB_FILE"; then
    echo "已启用多面板高可用。初始密码只在第一台建库的主机生成。请在站点设置核对主备状态。"
    echo "本机启动后仍需等待选主。请仅通过 /readyz 返回 200 的主面板访问。"
    echo "重新选主期间可能短暂返回 503，备用面板持续返回 503 属于正常现象。升级时请逐台操作。"
  fi
else
  echo "数据目录  $DIR/data。请备份数据、自定义配置及使用中的外部数据库。"
fi
echo "切换管理域名并保留旧地址  bash $DIR/manage.sh -admin new.example.com"
echo "设置完整域名列表  bash $DIR/manage.sh -domain admin.example.com,node.example.com"
echo "切换 HTTP 端口  bash $DIR/manage.sh -port 8080"
