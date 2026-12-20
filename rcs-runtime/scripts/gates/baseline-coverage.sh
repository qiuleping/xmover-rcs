#!/usr/bin/env bash
# 覆盖率基线：以 internal/... 的手写业务包为范围（生成代码与 tests/ 不计），
# 记录总覆盖率与包级覆盖率，供后续版本比较“是否回退”。
#
# 用法：
#   baseline-coverage.sh           比较现有基线，低于基线减容差即失败
#   baseline-coverage.sh --record  重新记录基线（评审通过后才允许更新）
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"

RECORD=0
[ "${1:-}" = "--record" ] && RECORD=1
TOLERANCE="${COVERAGE_TOLERANCE:-0.5}"
PROFILE="$ARTIFACT_DIR/coverage.out"
FUNC="$ARTIFACT_DIR/coverage-func.txt"
CURRENT="$ARTIFACT_DIR/coverage-current.txt"
BASELINE="$BASELINE_DIR/coverage.txt"

cd "$RUNTIME_ROOT"
# 红用例也允许生成覆盖率剖面（go test 仍会写 profile）；check 模式会在后面
# 按测试退出码失败，record 模式只记录并显式提示当前存在失败用例。
set +e
go test -count=1 -covermode=atomic -coverprofile="$PROFILE" ./internal/... \
  > "$ARTIFACT_DIR/coverage-test.log" 2>&1
test_status=$?
set -e
go tool cover -func="$PROFILE" > "$FUNC"

# 包级汇总：cover -func 的每行以 go 文件路径开头，取目录作为包路径。
awk '
  /^rcs\.local\// {
    split($1, a, ":"); file=a[1];
    n=split(file, parts, "/");
    pkg=parts[1]; for (i=2; i<n; i++) pkg=pkg "/" parts[i];
    pct=$3; gsub("%", "", pct);
    sum[pkg]+=pct; cnt[pkg]++;
  }
  /^total:/ { total=$3; gsub("%", "", total) }
  END {
    printf "TOTAL\t%.1f\n", total;
    for (p in sum) printf "%s\t%.1f\n", p, sum[p]/cnt[p];
  }
' "$FUNC" | sort > "$CURRENT"

total="$(awk -F'\t' '$1=="TOTAL"{print $2}' "$CURRENT")"
echo "当前总覆盖率：${total}%（范围 ./internal/...）"

if [ "$RECORD" -eq 1 ]; then
  cp "$CURRENT" "$BASELINE"
  echo "已记录覆盖率基线：$BASELINE"
  if [ "$test_status" -ne 0 ]; then
    echo "注意：记录时存在失败用例（退出码 $test_status），基线仅表示语句覆盖率，不代表测试通过" >&2
  fi
  exit 0
fi
if [ "$test_status" -ne 0 ]; then
  echo "覆盖率门禁失败：测试未通过（退出码 $test_status），日志 $ARTIFACT_DIR/coverage-test.log" >&2
  exit "$test_status"
fi
if [ ! -f "$BASELINE" ]; then
  echo "缺少覆盖率基线 $BASELINE，请先评审并执行 --record" >&2
  exit 1
fi
base="$(awk -F'\t' '$1=="TOTAL"{print $2}' "$BASELINE")"
floor="$(awk -v b="$base" -v t="$TOLERANCE" 'BEGIN{printf "%.1f", b-t}')"
echo "覆盖率基线：${base}%（允许回退 ${TOLERANCE} 个百分点，下限 ${floor}%）"
if awk -v c="$total" -v f="$floor" 'BEGIN{exit !(c+0 < f+0)}'; then
  echo "覆盖率门禁失败：当前 ${total}% 低于下限 ${floor}%" >&2
  diff -u "$BASELINE" "$CURRENT" >&2 || true
  exit 1
fi
echo "覆盖率基线通过"
