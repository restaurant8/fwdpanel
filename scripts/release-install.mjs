// Run from the project root after build.sh. Each GitHub release publishes a
// copyable Bash block pinned to that tag, installer and both panel packages.
import { readFileSync } from 'node:fs'
import { downloadBootstrap } from '../frontend/src/downloadBootstrap.mjs'

const [, , repo, version] = process.argv
if (!/^[\w.-]+\/[\w.-]+$/.test(repo) || !/^v[\w.+-]+$/.test(version)) throw new Error('需要仓库名和 v 开头的版本标签')
const sums = readFileSync('release/SHA256SUMS', 'utf8').trim().split('\n')
function digest(file) {
  const rows = sums.filter(s => s.slice(64) === '  ' + file)
  if (rows.length !== 1 || !/^[a-f0-9]{64} /.test(rows[0])) throw new Error('缺少有效的文件校验值 ' + file)
  return rows[0].slice(0, 64)
}

console.log(`(
set +x
set -e
umask 077
[[ -z \${NO_DOWNLOAD:-} ]] || { echo "离线请使用本地安装包"; exit 1; }
[[ $OSTYPE == linux* && $EUID == 0 ]] && systemctl show --property=Version >/dev/null 2>&1 || { echo "请在使用 systemd 的 Linux 上以 root 运行"; exit 1; }
export -n INSTALL_PROXY
[[ -z \${INSTALL_PROXY:-} || $INSTALL_PROXY =~ ^(https?|socks5h?)://[^[:space:][:cntrl:]]+$ ]] || { echo "安装代理链接无效"; exit 1; }
${downloadBootstrap()}
case "$(uname -m)" in
  x86_64|amd64) export PANEL_PACKAGE_SHA256=${digest('fwdpanel_linux_amd64.tar.gz')} ;;
  aarch64|arm64) export PANEL_PACKAGE_SHA256=${digest('fwdpanel_linux_arm64.tar.gz')} ;;
  *) echo "支持 AMD64 和 ARM64"; exit 1 ;;
esac
d=$(mktemp -d)
trap 'rm -rf -- "$d"' EXIT
echo '[准备] 正在下载 ${version} 面板安装脚本...'
(
  if [[ -n \${INSTALL_PROXY:-} ]]; then export http_proxy="$INSTALL_PROXY" https_proxy="$INSTALL_PROXY" NO_PROXY= no_proxy=; fi
  curl -q -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 8 --max-time 90 --retry 2 --max-filesize 1048576 -o "$d/install.sh" 'https://github.com/${repo}/releases/download/${version}/install.sh' 2>/dev/null
) || { echo "[准备失败] 安装脚本下载失败（curl 退出码 $?），请检查网络或改用离线包" >&2; exit 1; }
(cd "$d" && echo '${digest('install.sh')}  install.sh' | sha256sum -c - >/dev/null) || { echo "[准备失败] 安装脚本 SHA256 校验失败，已停止安装" >&2; exit 1; }
echo '[准备] 安装脚本 SHA256 校验通过。'
export INSTALL_PROXY
REPO='${repo}' VERSION='${version}' bash "$d/install.sh" "$@"
)`)
