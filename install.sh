#!/bin/bash
# 源码目录与 Linux 压缩包通用入口。存在本地发布目录时只读本地文件。
set +x
set -e
umask 077
fail() { echo "$*" >&2; exit 1; }
base=${BASH_SOURCE[0]}
if [[ $base == */* ]]; then base=${base%/*}; else base=.; fi
base="$(CDPATH= cd -- "${base:-/}" && pwd -P)"
if [[ ! -e $base/release && -f $base/scripts/panel-install.sh ]]; then
  # 克隆源码但未构建时，使用仓库内的安装器获取已发布的版本。
  exec bash "$base/scripts/panel-install.sh" "$@"
fi
[[ -f $base/release/SHA256SUMS ]] || fail "未找到本地 release/SHA256SUMS，请核对压缩包完整性"
for cmd in uname sha256sum mktemp tar gzip rm; do
  command -v "$cmd" >/dev/null || fail "离线部署缺少 $cmd，请先离线安装"
done
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) fail "仅支持 AMD64 或 ARM64 主机" ;;
esac
file=fwdpanel_linux_$arch.tar.gz
echo "[准备] 正在校验本地安装包 $file..."
expected=
while read -r sum name; do
  if [[ $name == "$file" ]]; then
    [[ -z $expected && $sum =~ ^[0-9a-f]{64}$ ]] || fail "本地安装包校验清单格式错误"
    expected=$sum
  fi
done < "$base/release/SHA256SUMS"
[[ -n $expected ]] || fail "本地校验清单中缺少 $file"
tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT
(cd "$base/release" && echo "$expected  $file" | sha256sum -c - >/dev/null) || fail "本地安装包损坏或缺失"
echo '[准备] 安装包 SHA256 校验通过，正在解压面板和安装脚本...'
for name in install.sh panel SHA256SUMS; do
  tar -xOzf "$base/release/$file" "fwdpanel/$name" > "$tmp/$name" || fail "本地安装包解压失败"
done
(cd "$tmp" && sha256sum -c SHA256SUMS >/dev/null) || fail "本地程序或脚本校验失败"
echo '[准备] 本地程序和脚本校验通过。'
NO_DOWNLOAD=1 bash "$tmp/install.sh" "$@"
