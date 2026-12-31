#!/bin/bash
# 只使用临时目录中的面板和带不同版本号的本项目节点。不会覆盖正在运行的安装。
set -euo pipefail
cd "$(dirname "$0")/.."
umask 077
scratch="$(mktemp -d "${TMPDIR:-/tmp}/fwdpanel-rollout-test.XXXXXXXX")"
trap 'rm -rf -- "$scratch"' EXIT
scratch="$(cd "$scratch" && pwd -P)"
export CGO_ENABLED=0
(
  cd backend
  go build -trimpath -o "$scratch/panel" .
  go build -trimpath -ldflags "-X main.nodeVersion=0.22.1-dev" -o "$scratch/panel-mid" .
)
(
  cd nodeclient
  go build -trimpath -o "$scratch/nodeclient" .
  go build -trimpath -ldflags "-X main.version=0.22.1-dev" -o "$scratch/nodeclient-mid" .
  go build -trimpath -ldflags "-X main.version=0.15.9-dev" -o "$scratch/nodeclient-old" .
  go build -trimpath -ldflags "-X main.version=0.15.8-dev" -o "$scratch/nodeclient-bad" .
)
python3 -B scripts/test-rollouts.py --bin-dir "$scratch" "$@"
