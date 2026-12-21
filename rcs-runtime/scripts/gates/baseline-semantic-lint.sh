#!/usr/bin/env bash
# 语义 lint 基线：静态检查 Q0 关注的安全规则是否仍按缺陷形态存在。
#
# 与“新增即失败”的格式检查不同，本脚本允许当前已存在的缺陷（基线内），
# 但只要出现新的规则命中就失败；修复后可用 --record 收缩基线，防止回潮。
#
# 规则来自 RCS2.0-质量审计 R02–R08 与 PA 断言清单：
#   R02 停车即成功、R03 终态释放 UNKNOWN、R04 伪边/反向边/0 坐标、
#   R05 未知结果无去重仍重发、R06 发令上下文丢代次、R08 终态提交无栅栏、
#   R13 未登记车型 fallback 默认可去重。
#
# 用法：baseline-semantic-lint.sh [--record]
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"

RECORD=0
[ "${1:-}" = "--record" ] && RECORD=1
LEDGER="$ARTIFACT_DIR/semantic-lint.tsv"
BASELINE="$BASELINE_DIR/semantic-lint.tsv"
: > "$LEDGER"

cd "$RUNTIME_ROOT"

# 格式与基础语义检查是硬门禁，不进基线。
fmt_out="$(gofmt -l cmd internal tests 2>/dev/null || true)"
if [ -n "$fmt_out" ]; then
  echo "语义 lint 失败：以下手写 Go 文件未 gofmt：" >&2
  echo "$fmt_out" >&2
  exit 1
fi
go vet ./... > "$ARTIFACT_DIR/semantic-vet.log" 2>&1 || {
  echo "语义 lint 失败：go vet 未通过，日志 $ARTIFACT_DIR/semantic-vet.log" >&2
  tail -30 "$ARTIFACT_DIR/semantic-vet.log" >&2
  exit 1
}

# add_finding 记录一条规则命中（规则、文件、行号、说明）。
add_finding() {
  printf '%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" >> "$LEDGER"
}

# pattern_rule 按 ERE 在目标文件内查找命中行。
pattern_rule() {
  local rule="$1" file="$2" pattern="$3" detail="$4" hit
  [ -f "$file" ] || return 0
  while IFS=: read -r line _; do
    [ -n "$line" ] || continue
    add_finding "$rule" "$file" "$line" "$detail"
  done < <(grep -nE -- "$pattern" "$file" || true)
  return 0
}

# extract_body 输出函数体（含函数定义行），格式“行号<TAB>内容”。
extract_body() {
  local file="$1" fn="$2"
  awk -v fn="$fn" '
    index($0, "func ") == 1 && index($0, fn "(") > 0 { inside=1 }
    inside { print NR "\t" $0 }
    inside && /^}/ { exit }
  ' "$file"
}

# body_rule 检查函数体：mode=has 命中即缺陷；mode=abs 缺失才缺陷。
body_rule() {
  local rule="$1" file="$2" fn="$3" mode="$4" pattern="$5" detail="$6"
  [ -f "$file" ] || return 0
  local body first hit
  body="$(extract_body "$file" "$fn")"
  [ -n "$body" ] || return 0
  first="$(printf '%s\n' "$body" | head -1 | cut -f1)"
  if [ "$mode" = "has" ]; then
    hit="$(printf '%s\n' "$body" | grep -E -- "$pattern" | head -1 | cut -f1 || true)"
    # 注意：修复后该规则不再命中时不得让函数返回非零（set -e 会中断整个门禁）。
    if [ -n "$hit" ]; then
      add_finding "$rule" "$file" "$hit" "$detail"
    fi
  else
    if ! printf '%s\n' "$body" | grep -qE -- "$pattern"; then
      add_finding "$rule" "$file" "$first" "$detail"
    fi
  fi
  return 0
}

# ---- 规则清单（与审计/PA 条目一一对应）----
pattern_rule R04-PSEUDO-EDGE internal/core/order.go \
  'EdgeId:[[:space:]]*"E-"' '订单构造 E-起终点伪边'
pattern_rule R04-UNDIRECTED-EDGE internal/core/order.go \
  '\(start_node=\$3 AND end_node=\$2\)' '边查询按无向匹配，可能取反向边'
pattern_rule R04-TARGET-POSE-NO-XY internal/core/order.go \
  '&rcsv1\.Pose\{MapId: startPose\.GetMapId\(\)\}' '目标位姿只带 mapId，X/Y 默认 0'
pattern_rule R06-SEND-CTX-NO-EPOCH internal/core/worker.go \
  '&rcsv1\.RequestContext\{SiteId: w\.cfg\.SiteID, RequestId: commandID\}' '发令上下文未携带 DispatchEpoch'
pattern_rule R13-FALLBACK-CANDEDUP internal/vda5050/gateway_wire.go \
  'CanDeduplicate: true' '未登记车型 fallback 默认声明可去重'

body_rule R02-NO-TERMINAL-EVIDENCE internal/vda5050/normalize.go inferOrderState abs \
  'NodeStates|EdgeStates|LastNodeSequenceId|LastNodeSequenceID' '订单成功推断未消费终点/边/最后节点序号证据'
body_rule R03-TERMINAL-RELEASES-UNKNOWN internal/core/worker_store.go CompleteTaskExecution has \
  "state IN \\('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN'\\)" '终态收敛把 OCCUPIED/UNKNOWN 一并释放'
body_rule R05-RESEND-WITHOUT-DEDUP internal/core/worker.go reconcilePendingIntent abs \
  'CanDeduplicate|Dedup|dedup' '未知结果重发未按去重能力分流'
body_rule R08-TERMINAL-NO-FENCE internal/core/worker_store.go CompleteTaskExecution abs \
  'recheckEpochTx|requireLeaseTx|requestEpochFrom|commitFenceTx' '终态提交缺事务内租约/代次栅栏'

# 当前命中（按规则+文件去重）与基线比较。
sort -u "$LEDGER" | cut -f1,2 | sort -u > "$ARTIFACT_DIR/semantic-current.txt"
if [ "$RECORD" -eq 1 ]; then
  cp "$ARTIFACT_DIR/semantic-current.txt" "$BASELINE"
  echo "已记录语义 lint 基线：$BASELINE（$(wc -l < "$BASELINE") 条）"
  exit 0
fi
if [ ! -f "$BASELINE" ]; then
  echo "缺少语义 lint 基线 $BASELINE，请评审并执行 --record" >&2
  exit 1
fi
NEW="$(comm -23 "$ARTIFACT_DIR/semantic-current.txt" <(sort -u "$BASELINE"))"
RESOLVED="$(comm -13 "$ARTIFACT_DIR/semantic-current.txt" <(sort -u "$BASELINE"))"
echo "语义 lint 当前命中 $(wc -l < "$ARTIFACT_DIR/semantic-current.txt") 条，基线 $(wc -l < "$BASELINE") 条"
if [ -n "$RESOLVED" ]; then
  echo "提示：以下基线命中已消失，可通过 --record 收缩基线："
  echo "$RESOLVED"
fi
if [ -n "$NEW" ]; then
  echo "语义 lint 失败：出现新的安全规则命中（明细 $LEDGER）：" >&2
  echo "$NEW" >&2
  exit 1
fi
echo "语义 lint 基线通过：无新增命中"
