#!/usr/bin/env bash
# G2：HA 故障注入套件独立 0-skip 门禁。
#
# 规则（与 PA §0.5、RCS2.0-质量审计 §5.3 一致）：
#   1. 只运行 tests/ha，不与其他套件混合，避免被包级缓存或并行输出掩盖；
#   2. 任一用例 skip 即失败（skip = fail），并在台账中记录包名与用例名；
#   3. 构建失败、无用例或存在失败用例一律非零退出。
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"

RAW="$ARTIFACT_DIR/g2-ha-raw.jsonl"
SKIPS="$ARTIFACT_DIR/g2-ha-skips.tsv"
: > "$SKIPS"

cd "$RUNTIME_ROOT"
set +e
go test -count=1 -json ./tests/ha/... > "$RAW" 2>"$ARTIFACT_DIR/g2-ha-stderr.log"
status=$?
set -e

summary="$(go_test_json_summary "$RAW")"
jq -r 'select(.Action=="skip" and .Test != null) | [.Package, .Test] | @tsv' "$RAW" > "$SKIPS"

echo "G2 HA 独立门禁：$summary"
if [ "$status" -ne 0 ]; then
  echo "G2 失败：HA 套件存在失败或构建错误（退出码 $status），原始输出 $RAW" >&2
  exit "$status"
fi
if [ "$(jq -r '.skips' <<<"$summary")" -ne 0 ]; then
  echo "G2 失败：HA 套件存在跳过用例（skip = fail），台账 $SKIPS" >&2
  cat "$SKIPS" >&2
  exit 1
fi
if [ "$(jq -r '.tests' <<<"$summary")" -eq 0 ]; then
  echo "G2 失败：HA 套件没有任何可执行用例" >&2
  exit 1
fi
echo "G2 通过：HA 套件 0 跳过"
