#!/usr/bin/env bash
# Q0 门禁脚本公共环境：统一仓库根、产物目录与基线目录。
# 只被 gates/ 下脚本 source；不直接执行。
set -euo pipefail

GATES_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RUNTIME_ROOT="$(cd "$GATES_DIR/../.." && pwd)"
ARTIFACT_DIR="${RCS_GATE_ARTIFACT_DIR:-$RUNTIME_ROOT/artifacts/gates}"
BASELINE_DIR="$GATES_DIR/baselines"
mkdir -p "$ARTIFACT_DIR"

# go_test_json_summary 输出 go test -json 的包级统计（包数/用例数/跳过数/失败数）。
go_test_json_summary() {
  local raw="$1"
  jq -s '{
    packages: ([.[] | select(.Action=="pass" or .Action=="fail") | .Package] | unique | length),
    tests: ([.[] | select((.Action=="pass" or .Action=="fail" or .Action=="skip") and .Test != null) | .Test] | unique | length),
    skips: ([.[] | select(.Action=="skip" and .Test != null)] | length),
    fails: ([.[] | select(.Action=="fail" and .Test != null)] | length)
  }' "$raw"
}
