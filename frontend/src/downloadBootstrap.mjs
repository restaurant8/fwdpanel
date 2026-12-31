// The first download happens before install.sh can check the host. Share this
// small prerequisite check between node commands and the GitHub release notes.
export function downloadBootstrap(offline = false) {
  if (offline) return 'for c in mktemp sha256sum tar gzip; do command -v "$c" >/dev/null || { echo "离线部署缺少 $c，请先离线安装"; exit 1; }; done'
  return `if [[ $OSTYPE == linux* ]]; then
  need=()
  command -v curl >/dev/null || need+=(curl)
  if ! command -v sha256sum >/dev/null || ! command -v mktemp >/dev/null; then need+=(coreutils); fi
  [[ -s \${CURL_CA_BUNDLE:-} || -s \${SSL_CERT_FILE:-} || -s /etc/ssl/certs/ca-certificates.crt || -s /etc/pki/tls/certs/ca-bundle.crt || -s /etc/ssl/cert.pem ]] || need+=(ca-certificates)
  if (( \${#need[@]} )); then
    echo "首次下载需要安装 \${need[*]}"
    [[ \${AUTO_INSTALL_DEPS:-1} == 1 ]] || exit 1
    [[ $EUID == 0 ]] && systemctl show --property=Version >/dev/null 2>&1 || { echo "请在使用 systemd 的 Linux 上以 root 运行"; exit 1; }
    (
      if [[ -n \${INSTALL_PROXY:-} ]]; then
        export http_proxy="$INSTALL_PROXY" https_proxy="$INSTALL_PROXY" HTTP_PROXY="$INSTALL_PROXY" HTTPS_PROXY="$INSTALL_PROXY" NO_PROXY= no_proxy= ALL_PROXY= all_proxy=
      fi
      if command -v apt-get >/dev/null; then
        export DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l
        apt-get update && apt-get install -y --no-install-recommends --no-remove "\${need[@]}"
      elif command -v dnf >/dev/null; then dnf install -y --setopt=install_weak_deps=False "\${need[@]}"
      elif command -v yum >/dev/null; then yum install -y "\${need[@]}"
      else exit 1; fi
    ) >/dev/null 2>&1 || { echo "无法自动安装 \${need[*]}，请检查系统软件源或手动安装"; exit 1; }
  fi
fi`
}
