#!/usr/bin/env bash
# -race 基线：对无外部依赖的手写业务包执行数据竞争检测。
#
# 集成/HA/e2e 套件默认不在此脚本内跑（它们依赖嵌入式 PostgreSQL，已在
# test-integration.sh 与 g2/g3 门禁覆盖）；需要扩展时用 RACE_PACKAGES 指定。
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"

PACKAGES="${RACE_PACKAGES:-./internal/...}"
LOG="$ARTIFACT_DIR/race-baseline.log"
RECORD=0
[ "${1:-}" = "--record" ] && RECORD=1
cd "$RUNTIME_ROOT"
set +e
# shellcheck disable=SC2086
go test -race -count=1 $PACKAGES > "$LOG" 2>&1
status=$?
set -e
if grep -q "WARNING: DATA RACE" "$LOG"; then
  echo "race 基线失败：检测到数据竞争，日志 $LOG" >&2
  grep -E "WARNING: DATA RACE|^--- FAIL|^FAIL" "$LOG" >&2 || true
  exit 1
fi
if [ "$status" -ne 0 ]; then
  if [ "$RECORD" -eq 1 ]; then
    echo "race 基线已记录：未发现数据竞争，但存在失败用例（退出码 $status，日志 $LOG）" >&2
    exit 0
  fi
  echo "race 基线失败：用例失败（退出码 $status），日志 $LOG" >&2
  grep -E "^--- FAIL|^FAIL" "$LOG" >&2 || tail -40 "$LOG" >&2
  exit "$status"
fi
echo "race 基线通过：$PACKAGES（日志 $LOG）"
