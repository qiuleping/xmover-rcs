#!/usr/bin/env bash
# G3：跨套件 skip 台账（skip = fail 的执行入口）。
#
# 默认运行单元、契约、集成、HA、e2e 五层；每次执行生成：
#   artifacts/gates/g3-skip-ledger.tsv   包 / 用例 / 耗时（逐条跳过）
#   artifacts/gates/g3-skip-reasons.txt  跳过原因原始输出
# 关键套件（默认 tests/ 下）出现 skip 即失败；internal 下显式环境开关的基准
# 夹具只记账不失败。G3_ALLOW_SKIP=1 只记账不失败（环境诊断用，不得作为放行证据）。
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"

PACKAGES="${G3_PACKAGES:-./internal/... ./tests/contract/... ./tests/integration/... ./tests/ha/... ./tests/e2e/...}"
RAW="$ARTIFACT_DIR/g3-raw.jsonl"
LEDGER="$ARTIFACT_DIR/g3-skip-ledger.tsv"
REASONS="$ARTIFACT_DIR/g3-skip-reasons.txt"

cd "$RUNTIME_ROOT"
set +e
# shellcheck disable=SC2086
go test -count=1 -json $PACKAGES > "$RAW" 2>"$ARTIFACT_DIR/g3-stderr.log"
status=$?
set -e

summary="$(go_test_json_summary "$RAW")"
jq -r 'select(.Action=="skip" and .Test != null) | [.Package, .Test, (.Elapsed // 0)] | @tsv' \
  "$RAW" > "$LEDGER"
jq -r 'select(.Action=="output" and .Test != null and (.Output | test("SKIP|skip|跳过")))
       | [.Package, .Test, (.Output | gsub("\\n"; " "))] | @tsv' "$RAW" > "$REASONS"

echo "G3 skip 台账：$summary"
echo "台账：$LEDGER"
echo "原因：$REASONS"
# 关键套件跳过数：默认 tests/ 下的契约、集成、HA、e2e；internal 基准夹具不计入。
REQUIRED_PREFIX="${G3_REQUIRED_PREFIX:-rcs.local/runtime/tests/}"
required_skips="$(awk -F'\t' -v p="$REQUIRED_PREFIX" 'index($1,p)==1 {n++} END{print n+0}' "$LEDGER")"
optional_skips=$(( $(jq -r '.skips' <<<"$summary") - required_skips ))
if [ "$optional_skips" -gt 0 ]; then
  echo "提示：另有 $optional_skips 条可选基准/夹具跳过（已记账，不计入关键门禁）"
fi
if [ "$status" -ne 0 ]; then
  echo "G3 失败：套件存在失败或构建错误（退出码 $status），原始输出 $RAW" >&2
  exit "$status"
fi
if [ "$required_skips" -ne 0 ] && [ "${G3_ALLOW_SKIP:-0}" != "1" ]; then
  echo "G3 失败：关键套件存在跳过用例（skip = fail；诊断可用 G3_ALLOW_SKIP=1）" >&2
  awk -F'\t' -v p="$REQUIRED_PREFIX" 'index($1,p)==1' "$LEDGER" >&2
  exit 1
fi
if [ "$(jq -r '.tests' <<<"$summary")" -eq 0 ]; then
  echo "G3 失败：所有套件均无可执行用例" >&2
  exit 1
fi
echo "G3 通过：0 跳过"
