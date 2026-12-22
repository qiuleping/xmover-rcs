#!/usr/bin/env bash
# 复跑 TestSixServiceMultiHopClosedLoopE2E，统计抖动频次并留证。
#
# 前置：本机 PostgreSQL 17.12 已起（默认 127.0.0.1:15432，角色 rcs），
#       web/map-editor/dist 已由 scripts/build-web.sh 生成（rcs-api 的 go:embed 依赖）。
# 用法：./reproduce.sh [轮数] [并行路数] [仓库 runtime 路径]
#   例：./reproduce.sh 20 2 /tmp/rcs-flake/work/rcs-runtime
#
# 自然复跑（不加任何钩子）：本机实测约 10% 失败，症状为第 2 段键变成 *-load-1-s2、
# P-01→P-01、stepPartial=false，随后 60s 等报文超时。
# 若要在本地 100% 复现，另加环境变量 RCS_WORKER_STALE_SNAPSHOT_MS=250
# （需先应用 diagnostics/02-core-diag-warn-and-stale-snapshot-hook.patch）。
set -u
N="${1:-20}"
PAR="${2:-2}"
RUNTIME="${3:-$PWD}"
OUT="$(cd "$(dirname "$0")" && pwd)/runs"
export RCS_TEST_PG_URL="${RCS_TEST_PG_URL:-postgres://rcs@127.0.0.1:15432/postgres?sslmode=disable}"
export RCS_E2E_DIAG=1
mkdir -p "$OUT"

run_one() {
  local worker="$1" rounds="$2"
  for ((i = 1; i <= rounds; i++)); do
    local log="$OUT/w${worker}-run${i}.log"
    export RCS_E2E_LOG_DIR="/tmp/rcs-e2e-logs-w${worker}-run${i}"
    mkdir -p "$RCS_E2E_LOG_DIR"
    local start
    start=$(date +%s)
    (cd "$RUNTIME" && go test -count=1 -v \
      -run '^TestSixServiceMultiHopClosedLoopE2E$' -timeout 6m ./tests/e2e/) >"$log" 2>&1
    local rc=$?
    local dur=$(( $(date +%s) - start ))
    if [ $rc -eq 0 ]; then
      echo "w${worker} run${i} PASS ${dur}s" >>"$OUT/summary.txt"
    else
      echo "w${worker} run${i} FAIL ${dur}s $(basename "$log")" >>"$OUT/summary.txt"
      cp -a "$RCS_E2E_LOG_DIR" "$OUT/w${worker}-run${i}-svclogs"
    fi
  done
  echo "w${worker} done" >>"$OUT/summary.txt"
}

per=$(( (N + PAR - 1) / PAR ))
for ((w = 1; w <= PAR; w++)); do
  run_one "$w" "$per" &
done
wait
echo "汇总: $OUT/summary.txt"
grep -c FAIL "$OUT/summary.txt" 2>/dev/null || true
