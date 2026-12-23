#!/usr/bin/env bash
# 22 契约 Q10：幂等初始化控制台动作授权（console_grants）。
#
# 用法：
#   RCS_SITE_ID=site-prod ./scripts/seed-console-grants.sh ops-console
#   RCS_SITE_ID=site-prod ./scripts/seed-console-grants.sh ops-console \
#       system.read.sensitive
#   RCS_SITE_ID=site-prod ./scripts/seed-console-grants.sh dispatch-console \
#       --replace dispatch.reevaluate dispatch.reevaluation.read
#   RCS_SITE_ID=site-prod ./scripts/seed-console-grants.sh ops-console \
#       --print-actions system.read.sensitive
#
# 动作码语义：位置参数是**追加**，最终集合 = 默认集合 ∪ 显式追加，不覆盖默认集合
# （避免现场只追加 system.read.sensitive 时把 system.read 等默认权限削掉）。
# 仅当显式传 --replace 时才用给定动作码覆盖默认集合（最小权限账号用）。
# --print-actions 只打印解析后的动作码（不连库），供部署前核对。
#
# 缺省授予 Q9–Q12 六类动作码 + D22 只读四类动作码；D-06 的
# system.read.sensitive 与 L-01 的 ha.degrade.grant/ha.degrade.revoke
# 只允许显式追加（高风险授权），不进入默认集合。
# 重复执行只更新 enabled/granted_by，不产生重复行。
# 令牌本身由 RCS_API_CONSOLE_TOKENS 注入，本脚本不读取、不打印任何令牌。
set -euo pipefail

RUNTIME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PG_URL="${RCS_PG_URL:-postgres://rcs:rcs-dev-secret@127.0.0.1:15432/rcs}"
SITE_ID="${RCS_SITE_ID:-}"
GRANTED_BY="${RCS_CONSOLE_GRANTED_BY:-console-bootstrap}"

# 解析开关：--replace 覆盖默认集合，--print-actions 仅打印解析结果。
MODE="append"
PRINT_ONLY=0
POSITIONAL=()
for arg in "$@"; do
  case "$arg" in
    --replace) MODE="replace" ;;
    --print-actions) PRINT_ONLY=1 ;;
    *)
      if [[ "$arg" == --* ]]; then
        echo "未知选项: $arg（支持 --replace / --print-actions）" >&2
        exit 2
      fi
      POSITIONAL+=("$arg")
      ;;
  esac
done
PRINCIPAL="${POSITIONAL[0]:-${RCS_CONSOLE_PRINCIPAL:-}}"
EXTRA_ACTIONS=("${POSITIONAL[@]:1}")

DEFAULT_ACTIONS=(
  callback.read
  callback.resend
  evidence.read
  evidence.export
  dispatch.reevaluation.read
  dispatch.reevaluate
  # D22 运营态势只读（V1.1「运营只读版」）。
  task.read
  fleet.read
  alarm.read
  system.read
  # D23/D24 任务在途控制七细码（单人实名 + 审计；双人确认只限载货取消、
  # 已载货腿改派、强制接管与强制恢复四类，见 core/console_actions.go）。
  task.cancel
  task.pause
  task.resume
  task.reassign
  takeover.create
  takeover.confirm
  takeover.recover
)
# D-06 字段级可见性：生产态势敏感字段（操作者/审批人/票据/租约持有者/
# 降级授权范围/隔离证据）单独授权，仅运维显式授予，不进入默认授权。
SENSITIVE_ACTIONS=(
  system.read.sensitive
)
# D18/L-01 降级授权授予与撤销：高风险显式授权，只允许显式追加，
# 不进入默认集合（与 system.read.sensitive 同策略）。
DEGRADE_ACTIONS=(
  ha.degrade.grant
  ha.degrade.revoke
)
ALLOWED_ACTIONS="${DEFAULT_ACTIONS[*]} ${SENSITIVE_ACTIONS[*]} ${DEGRADE_ACTIONS[*]}"

if [[ -z "$SITE_ID" ]]; then
  echo "缺少 RCS_SITE_ID（站点 ID）" >&2
  exit 2
fi
if [[ -z "$PRINCIPAL" ]]; then
  echo "用法: RCS_SITE_ID=<site> $0 <principal> [action...]" >&2
  exit 2
fi

if [[ "$MODE" == "replace" ]]; then
  if [[ ${#EXTRA_ACTIONS[@]} -eq 0 ]]; then
    echo "--replace 必须显式给出至少一个动作码" >&2
    exit 2
  fi
  ACTIONS=("${EXTRA_ACTIONS[@]}")
else
  # 追加语义：默认集合在前，显式追加去重后追加，绝不覆盖默认集合。
  ACTIONS=("${DEFAULT_ACTIONS[@]}")
  for action in "${EXTRA_ACTIONS[@]}"; do
    case " ${ACTIONS[*]} " in
      *" $action "*) ;;
      *) ACTIONS+=("$action") ;;
    esac
  done
fi
for action in "${ACTIONS[@]}"; do
  case " $ALLOWED_ACTIONS " in
    *" $action "*) ;;
    *)
      echo "非法动作码: $action（允许: $ALLOWED_ACTIONS）" >&2
      exit 2
      ;;
  esac
done

ACTIONS_CSV="$(IFS=,; echo "${ACTIONS[*]}")"

# 仅打印解析结果（部署前核对合并语义，不连接数据库）。
if [[ "$PRINT_ONLY" -eq 1 ]]; then
  echo "$ACTIONS_CSV"
  exit 0
fi

run_psql() {
  if command -v psql >/dev/null 2>&1; then
    psql "$PG_URL" -v ON_ERROR_STOP=1 \
      -v site="$SITE_ID" -v principal="$PRINCIPAL" \
      -v actions="$ACTIONS_CSV" -v granted_by="$GRANTED_BY"
    return
  fi
  # 无本地 psql 时回退到开发编排的 PostgreSQL 容器（生产请直接提供 psql）。
  docker compose -f "$RUNTIME_ROOT/deploy/compose.dev.yaml" exec -T postgres \
    psql -U rcs -d rcs -v ON_ERROR_STOP=1 \
    -v site="$SITE_ID" -v principal="$PRINCIPAL" \
    -v actions="$ACTIONS_CSV" -v granted_by="$GRANTED_BY"
}

echo "== 授权站点 $SITE_ID 主体 $PRINCIPAL: $ACTIONS_CSV =="
run_psql <<'SQL'
INSERT INTO rcs_core.console_grants
    (grant_id, site_id, principal_id, action, scope_type, scope_id, enabled, granted_by)
SELECT 'cg-' || md5(:'site' || ':' || :'principal' || ':' || action_name),
       :'site', :'principal', action_name, 'SITE', '', true, :'granted_by'
FROM unnest(string_to_array(:'actions', ',')) AS actions(action_name)
WHERE action_name <> ''
ON CONFLICT (site_id, principal_id, action, scope_type, scope_id)
DO UPDATE SET enabled=true, granted_by=excluded.granted_by, updated_at=now();

SELECT action, enabled, granted_by, updated_at
FROM rcs_core.console_grants
WHERE site_id=:'site' AND principal_id=:'principal'
  AND scope_type='SITE' AND scope_id=''
ORDER BY action;
SQL
echo "授权初始化完成（幂等）"
