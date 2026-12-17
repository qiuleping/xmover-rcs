#!/usr/bin/env bash
# D16-2 地图编辑器前端构建：Node 22 LTS + Vite，产物写入 web/map-editor/dist。
#
# dist 与 node_modules 不入库；产物由 web/map-editor/embed.go 经 go:embed 编入
# rcs-api 二进制。CI 在 Go 门禁之前调用本脚本，缺产物时 go build 会直接失败。
set -euo pipefail

RUNTIME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WEB_DIR="$RUNTIME_ROOT/web/map-editor"

command -v node >/dev/null 2>&1 || {
  echo "未找到 node，请安装 Node 22 LTS" >&2
  exit 1
}
command -v npm >/dev/null 2>&1 || {
  echo "未找到 npm，请安装 Node 22 LTS" >&2
  exit 1
}

NODE_MAJOR="$(node -p 'process.versions.node.split(".")[0]')"
if [ "$NODE_MAJOR" -lt 22 ]; then
  echo "需要 Node 22 LTS 或更高版本，当前 $(node --version)" >&2
  exit 1
fi

cd "$WEB_DIR"
# 依赖未安装时按 lockfile 安装，保证构建可复现。
if [ ! -d node_modules ]; then
  npm ci --no-audit --no-fund
fi

npm run build

if [ ! -f "$WEB_DIR/dist/index.html" ]; then
  echo "前端构建完成但缺少 dist/index.html，请检查 vite 配置" >&2
  exit 1
fi
echo "前端构建完成: web/map-editor/dist（$(node --version)）"
