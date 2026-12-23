#!/usr/bin/env bash
# 检查 seed-console-grants.sh 的动作码合并语义（不连数据库）。
#
# B1a 取证问题：位置参数曾按“替换”处理，现场按契约单条追加
# system.read.sensitive 时会把 system.read 等默认动作码削掉，导致六视图 403。
# 本检查锁定：默认调用、单条追加、重复追加、--replace 与非法输入的解析结果。
set -euo pipefail

RUNTIME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SCRIPT="$RUNTIME_ROOT/scripts/seed-console-grants.sh"
SITE="site-console-grants-check"

# resolve 打印解析后的动作码（逗号分隔），不做任何数据库访问。
resolve() {
  RCS_SITE_ID="$SITE" bash "$SCRIPT" --print-actions "$@"
}

# as_lines 把逗号分隔串转为逐行文本，便于集合比较。
as_lines() {
  tr ',' '\n' <<<"$1" | sed '/^$/d' | LC_ALL=C sort
}

fail=0
check_eq() {
  local name="$1" want="$2" got="$3"
  if [[ "$want" != "$got" ]]; then
    echo "失败: $name" >&2
    echo "  期望: $(tr '\n' ' ' <<<"$want")" >&2
    echo "  实际: $(tr '\n' ' ' <<<"$got")" >&2
    fail=1
  else
    echo "通过: $name"
  fi
}

DEFAULTS="$(resolve ops-console)"
DEFAULT_COUNT="$(as_lines "$DEFAULTS" | wc -l | tr -d ' ')"
check_eq "默认集合包含 17 类动作码" "17" "$DEFAULT_COUNT"
# D23/D24 七细码必须在默认集合内（在途控制入口按这些码判定授权）。
for code in task.cancel task.pause task.resume task.reassign takeover.create takeover.confirm takeover.recover; do
  if as_lines "$DEFAULTS" | grep -qx "$code"; then
    continue
  fi
  echo "失败: 默认集合缺少任务动作码 $code" >&2
  fail=1
done
echo "通过: 任务在途控制七细码在默认集合内"
if as_lines "$DEFAULTS" | grep -qx 'system.read.sensitive'; then
  echo "失败: 敏感动作码不得进入默认集合" >&2
  fail=1
else
  echo "通过: 敏感动作码不在默认集合"
fi
# L-01 降级授权授予/撤销是高风险显式授权，不得进入默认集合。
for code in ha.degrade.grant ha.degrade.revoke; do
  if as_lines "$DEFAULTS" | grep -qx "$code"; then
    echo "失败: 降级授权动作码 $code 不得进入默认集合" >&2
    fail=1
  fi
done
echo "通过: 降级授权动作码不在默认集合"

# 显式追加降级授权动作码后仍保留全部默认动作码。
DEGRADE="$(resolve ops-console ha.degrade.grant ha.degrade.revoke)"
check_eq "追加降级授权动作码 = 默认集合 + 两项" \
  "$(as_lines "$DEFAULTS
ha.degrade.grant
ha.degrade.revoke")" "$(as_lines "$DEGRADE")"

# 核心回归：单条追加不得削掉任何默认动作码。
APPENDED="$(resolve ops-console system.read.sensitive)"
check_eq "单条追加 = 默认集合 + append 项" \
  "$(as_lines "$DEFAULTS
system.read.sensitive")" "$(as_lines "$APPENDED")"
check_eq "单条追加后仍含 system.read" "system.read" \
  "$(as_lines "$APPENDED" | grep -x 'system.read' || true)"

# 重复追加默认动作码不产生重复项。
DUP="$(resolve ops-console task.read)"
check_eq "追加已有动作码不重复" "$(as_lines "$DEFAULTS")" "$(as_lines "$DUP")"

# --replace 才允许覆盖默认集合（最小权限账号）。
REPLACED="$(RCS_SITE_ID="$SITE" bash "$SCRIPT" --print-actions --replace ops-console task.read)"
check_eq "--replace 只保留给定动作码" "task.read" "$(as_lines "$REPLACED")"

# 非法动作码与未知选项必须拒绝。
if RCS_SITE_ID="$SITE" bash "$SCRIPT" --print-actions ops-console task.read.noop >/dev/null 2>&1; then
  echo "失败: 非法动作码应拒绝" >&2
  fail=1
else
  echo "通过: 非法动作码被拒绝"
fi
if RCS_SITE_ID="$SITE" bash "$SCRIPT" --print-actions --no-such-flag ops-console >/dev/null 2>&1; then
  echo "失败: 未知选项应拒绝" >&2
  fail=1
else
  echo "通过: 未知选项被拒绝"
fi

if [[ "$fail" -ne 0 ]]; then
  echo "授权脚本语义检查未通过" >&2
  exit 1
fi
echo "授权脚本语义检查通过：默认集合 + 显式追加（--replace 才覆盖）"
