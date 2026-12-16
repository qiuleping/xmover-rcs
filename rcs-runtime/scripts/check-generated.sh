#!/usr/bin/env bash
# 生成检查：把契约重新生成到临时目录，与已提交的生成代码逐字节比对。
#
# D01 契约生成的可复现性校验。任一文件缺失、多余或内容不一致即以非零状态退出，
# 保证 internal/gen/rcsv1 始终可从原始 Proto 定义重建出同一份代码。
set -euo pipefail

RUNTIME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP_OUT="$(mktemp -d)"
trap 'rm -rf "$TMP_OUT"' EXIT

# 用同一套生成脚本和锁定工具写入临时根目录（显式 bash 调用，不依赖文件执行位）。
GEN_OUT_ROOT="$TMP_OUT" bash "$RUNTIME_ROOT/scripts/generate-proto.sh" >/dev/null

# 对比生成代码与描述符集；diff 不一致时列出差异并退出。
diff -r "$TMP_OUT/internal/gen/rcsv1" "$RUNTIME_ROOT/internal/gen/rcsv1"
diff "$TMP_OUT/scripts/rcs-v1.pb" "$RUNTIME_ROOT/scripts/rcs-v1.pb"

echo "生成检查通过: 与 internal/gen/rcsv1 及 scripts/rcs-v1.pb 完全一致"
