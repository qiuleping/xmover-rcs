#!/usr/bin/env bash
# 生成检查：把契约重新生成到临时目录，与已提交的生成代码逐字节比对。
#
# D01 契约生成的可复现性校验。任一文件缺失、多余或内容不一致即以非零状态退出，
# 保证 internal/gen/rcsv1 始终可从原始 Proto 定义重建出同一份代码。
# D16-2 追加前端产物检查：dist 不入库，缺产物即失败；独立重建两次并比较
# 聚合哈希，验证 Vue 构建可复现（不比对仓库内 dist 内容）。
set -euo pipefail

RUNTIME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP_OUT="$(mktemp -d)"
trap 'rm -rf "$TMP_OUT"' EXIT

# 用同一套生成脚本和锁定工具写入临时根目录（显式 bash 调用，不依赖文件执行位）。
GEN_OUT_ROOT="$TMP_OUT" bash "$RUNTIME_ROOT/scripts/generate-proto.sh" >/dev/null

# 对比生成代码与描述符集；diff 不一致时列出差异并退出。
diff -r "$TMP_OUT/internal/gen/rcsv1" "$RUNTIME_ROOT/internal/gen/rcsv1"
diff "$TMP_OUT/scripts/rcs-v1.pb" "$RUNTIME_ROOT/scripts/rcs-v1.pb"

# D16-2 地图编辑器前端产物检查：dist 不入库，缺产物即失败；随后独立重建两次
# 并比较聚合哈希，验证同一份源码可复现出相同产物（不比对仓库内 dist 内容）。
WEB_DIR="$RUNTIME_ROOT/web/map-editor"
DIST_DIR="$WEB_DIR/dist"
if [ ! -f "$DIST_DIR/index.html" ]; then
  echo "缺少前端产物 $DIST_DIR/index.html；请先运行 bash scripts/build-web.sh" >&2
  exit 1
fi
if [ ! -d "$WEB_DIR/node_modules" ]; then
  echo "前端依赖未安装（$WEB_DIR/node_modules 缺失）；请先运行 bash scripts/build-web.sh" >&2
  exit 1
fi

# hash_tree 以相对路径与文件内容聚合哈希，避免绝对路径影响可比性。
hash_tree() {
  (cd "$1" && find . -type f -print0 | LC_ALL=C sort -z | xargs -0 sha256sum | sha256sum | awk '{print $1}')
}

for round in 1 2; do
  (cd "$WEB_DIR" && npm run build:only -- --outDir "$TMP_OUT/map-ui-$round" --emptyOutDir >/dev/null)
done

HASH_CURRENT="$(hash_tree "$DIST_DIR")"
HASH_FIRST="$(hash_tree "$TMP_OUT/map-ui-1")"
HASH_SECOND="$(hash_tree "$TMP_OUT/map-ui-2")"
if [ "$HASH_FIRST" != "$HASH_SECOND" ]; then
  echo "前端构建不可复现：两次构建哈希不一致（$HASH_FIRST != $HASH_SECOND）" >&2
  exit 1
fi
if [ "$HASH_CURRENT" != "$HASH_FIRST" ]; then
  echo "前端产物与源码不一致（dist=$HASH_CURRENT，重建=$HASH_FIRST）；请重新运行 bash scripts/build-web.sh" >&2
  exit 1
fi

echo "生成检查通过: 与 internal/gen/rcsv1 及 scripts/rcs-v1.pb 完全一致"
echo "前端产物检查通过: 两次构建哈希一致（$HASH_FIRST）"
