#!/bin/bash
# 构建独立的菜单更新器。复用发行安装器中的完整函数，不执行安装流程。
set -e
cd "$(dirname "$0")"
section() {
  awk -v tag="FWD_$2" '
    $0 == "# BEGIN " tag { start++; active=1; next }
    $0 == "# END " tag { stop++; active=0; next }
    active { print; lines++ }
    END { if (start!=1 || stop!=1 || active || !lines) exit 1 }' "$1-install.sh"
}
shared="$(section panel MENU)"
nodes="$(section node MENU)"
[[ $shared == "$nodes" ]] || { echo '两个安装器的菜单入口不一致。' >&2; exit 1; }

cat <<'HEADER'
#!/bin/bash
# fwdpanel SSH 菜单更新器。只更新已有服务的 manage.sh 和本机 fwd 入口。
set +x
set +a
set -e
umask 077
unset BASH_ENV ENV CDPATH
fail() { echo "$*" >&2; exit 1; }
HEADER
printf '%s\n' "$shared"
section panel PANEL_MANAGER
section node NODE_PATHS
section node NODE_DIGEST
section node NODE_MANAGER
cat <<'UPDATE'
# 在目标目录内生成并校验脚本，最后原子替换。不读取对接密钥，不执行原管理脚本。
refresh_service() (
  local file="$1" role="$2" tmp="" lock="" writer
  local DIR="${1%/*}" NAME UNIT UNIT_PATH
  NAME=${DIR##*/}
  UNIT_PATH="/etc/systemd/system/$NAME.service"
  trap 'if [[ -n $tmp ]]; then rm -f -- "$tmp"; fi; if [[ -n $lock ]]; then rmdir "$lock"; fi' EXIT
  trap 'exit 1' HUP INT TERM
  if [[ $role == 面板 ]]; then
    UNIT="$UNIT_PATH"
    panel_lock
    if [[ -d $DIR/.removed && ! -e $UNIT && ! -L $UNIT ]]; then
      fwd_trusted_path "$DIR/.removed" && panel_owned "$DIR/.removed/fwdpanel.service" "$DIR/.removed/panel" || exit 1
    else
      panel_owned "$UNIT" "$DIR/panel" || exit 1
    fi
    writer=write_panel_manager
  else
    UNIT="$NAME.service"
    if command -v flock >/dev/null; then
      exec 9<"$DIR" && flock -n 9 || exit 1
    else
      mkdir "/opt/.$NAME.menu" 2>/dev/null || exit 1
      lock="/opt/.$NAME.menu"
    fi
    node_check || exit 1
    if compgen -G "$DIR/nodeclient.rollout-*" >/dev/null; then exit 1; fi
    writer=write_node_manager
  fi
  tmp="$(mktemp "$DIR/.manage.XXXXXXXX")" || exit 1
  "$writer" > "$tmp" && bash -n "$tmp" && chmod 700 "$tmp" || exit 1
  [[ $(manager_kind "$file") == "$role" ]] || exit 1
  if cmp -s "$tmp" "$file"; then
    printf '  已是最新  %s\n' "$role"
    exit 0
  fi
  mv -f -- "$tmp" "$file" || exit 1
  tmp=""
  printf '  已更新    %s\n' "$role"
)
refresh_menus() {
  local file role ok=0 skipped=0
  [[ $# == 0 ]] || fail '菜单更新不需要安装参数。'
  [[ $(id -u) == 0 ]] || fail '请用 root 运行菜单更新。'
  fwd_trusted_path /opt || fail '请检查 /opt 的属主及写入权限。'
  fwd_head '更新本机 SSH 菜单'
  echo '  保留程序、配置和现有授权，不重启服务。'
  for file in /opt/*/manage.sh; do
    role="$(manager_kind "$file")" || continue
    if refresh_service "$file" "$role"; then
      ok=$((ok+1))
    else
      fwd_warn "$role 未更新。请关闭菜单并检查服务权限或升级状态。"
      skipped=$((skipped+1))
    fi
  done
  if [[ $ok == 0 && $skipped == 0 ]]; then fail '未找到可验证的 fwdpanel 本机菜单。'; fi
  if [[ $ok -gt 0 ]]; then
    fwd_install_launcher || fail '服务菜单已处理，但 fwd 入口有冲突或无法写入，请检查 /usr/local/bin。'
  fi
  printf '  完成 %d 个，跳过 %d 个。请重新输入 fwd 打开菜单。\n' "$ok" "$skipped"
  [[ $skipped == 0 ]]
}
refresh_menus "$@"
UPDATE
