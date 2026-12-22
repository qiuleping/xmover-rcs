#!/usr/bin/env bash
# A23 证据采集（master bb806fe）：真环境截图 + 六条只读路由原文 + 403 三件套 + 库内快照。
#
# 前置（本脚本不负责拉起服务，避免隐式改环境）：
#   1) PostgreSQL 已迁移，rcs-core 已进入 ACTIVE_SYNC（HA 门禁 0600）；
#   2) rcs-api 监听 $BASE，令牌为 ops-token / dispatch-token / nogrant-token；
#   3) rcs-core 与 rcs-api 日志分别可读（$CORE_LOG / $API_LOG）。
#
# 用法：
#   ./collect-a23.sh --base=http://127.0.0.1:8080 --site=site-b1b \
#       --pg='postgres://rcs:rcs-dev-secret@127.0.0.1:15432/postgres' \
#       --gate-dir=/tmp/b1b/gates --api-log=/tmp/b1b/api.log --out=evidence-bb806fe
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BASE="http://127.0.0.1:8080"
SITE="site-b1b"
PG="postgres://rcs:rcs-dev-secret@127.0.0.1:15432/postgres"
GATE_DIR="/tmp/b1b/gates"
API_LOG="/tmp/b1b/api.log"
OUT="$HERE/evidence-bb806fe"
REF="bb806fe"
OPS_TOKEN="ops-token"
DISPATCH_TOKEN="dispatch-token"
NOGRANT_TOKEN="nogrant-token"

for a in "$@"; do
  case "$a" in
    --base=*) BASE="${a#*=}" ;;
    --site=*) SITE="${a#*=}" ;;
    --pg=*) PG="${a#*=}" ;;
    --gate-dir=*) GATE_DIR="${a#*=}" ;;
    --api-log=*) API_LOG="${a#*=}" ;;
    --out=*) OUT="${a#*=}" ;;
    --ref=*) REF="${a#*=}" ;;
  esac
done
mkdir -p "$OUT"/{live,routes,denied,db,gates}

SITE_ENC="$SITE"
ROUTES=(tasks devices facilities resources waiting-graph)

echo "== 1/5 六条只读路由响应原文 =="
: > "$OUT/routes/headers.txt"
for r in "${ROUTES[@]}"; do
  code=$(curl -sS -D "$OUT/routes/$r.hdr" -o "$OUT/routes/$r.json" -w '%{http_code}' \
    -H "Authorization: Bearer $OPS_TOKEN" "$BASE/api/v1/sites/$SITE_ENC/console/$r")
  rid=$(grep -i '^x-request-id:' "$OUT/routes/$r.hdr" | tr -d '\r' | awk '{print $2}')
  printf '%-14s HTTP %s  requestId=%s  bytes=%s\n' "$r" "$code" "${rid:-—}" "$(stat -c%s "$OUT/routes/$r.json")" | tee -a "$OUT/routes/headers.txt"
done
# taskDetail 需要真实任务号：取列表首条，空库时记录 404 原文作为「无可查任务」的证据。
TASK_ID=$(python3 -c "import json,sys;d=json.load(open('$OUT/routes/tasks.json'));print((d.get('items') or [{}])[0].get('taskId',''))" 2>/dev/null)
echo "-- tasks 列表首条 taskId=${TASK_ID:-<空库>}" | tee -a "$OUT/routes/headers.txt"
if [[ -n "$TASK_ID" ]]; then
  code=$(curl -sS -D "$OUT/routes/taskDetail.hdr" -o "$OUT/routes/taskDetail.json" -w '%{http_code}' \
    -H "Authorization: Bearer $OPS_TOKEN" "$BASE/api/v1/sites/$SITE_ENC/console/tasks/$TASK_ID")
  rid=$(grep -i '^x-request-id:' "$OUT/routes/taskDetail.hdr" | tr -d '\r' | awk '{print $2}')
  printf '%-14s HTTP %s  requestId=%s  bytes=%s\n' "taskDetail" "$code" "${rid:-—}" "$(stat -c%s "$OUT/routes/taskDetail.json")" | tee -a "$OUT/routes/headers.txt"
fi

echo "== 2/5 页面断言与七卡截图（运维 / 调度员 / 403） =="
CHROME_PATH="${CHROME_PATH:-$(ls "$HOME"/.cache/ms-playwright/chromium-*/chrome-linux/chrome 2>/dev/null | head -1)}"
export CHROME_PATH
node "$HERE/a23-shots.mjs" --mode=live --base="$BASE/console/" --site="$SITE" \
  --out="$OUT/live" --rev="$REF" | tee "$OUT/live/run.log"
LIVE_RC=${PIPESTATUS[0]}

echo "== 3/5 403 三件套（页面 / 审计 / 访问日志） =="
DENIED_RID=$(python3 -c "
import json;d=json.load(open('$OUT/live/responses/production-state--live-403.json'));print(d['headers'].get('x-request-id',''))" 2>/dev/null)
echo "denied requestId=${DENIED_RID:-<未取到>}" | tee "$OUT/denied/summary.txt"
grep -F "$DENIED_RID" "$API_LOG" > "$OUT/denied/access-log.txt" 2>/dev/null || true
grep -c . "$OUT/denied/access-log.txt" | sed 's/^/access log 命中行数=/' | tee -a "$OUT/denied/summary.txt"
python3 - "$PG" "$DENIED_RID" "$OUT/denied/audit-row.txt" <<'PY'
import sys, psycopg
dsn, rid, path = sys.argv[1], sys.argv[2], sys.argv[3]
with psycopg.connect(dsn) as c, c.cursor() as cur:
    cur.execute("""select audit_id, site_id, request_id, principal_id, action, object_key, result, occurred_at
                   from rcs_core.audit_log where request_id=%s order by occurred_at desc""", (rid,))
    rows = cur.fetchall()
    cols = [d[0] for d in cur.description]
    with open(path, "w", encoding="utf-8") as f:
        f.write(" | ".join(cols) + "\n")
        for r in rows:
            f.write(" | ".join(str(x) for x in r) + "\n")
    print(f"audit rows={len(rows)}")
PY

echo "== 4/5 库内快照与门禁文件摘要 =="
python3 - "$PG" "$SITE" "$OUT/db/snapshot.txt" <<'PY'
import sys, psycopg
dsn, site, path = sys.argv[1], sys.argv[2], sys.argv[3]
Q = [
 ("site_production_states", """select mode, coalesce(reconcile_phase,'') phase, protection_level, site_epoch,
        lease_token is not null as token_present, coalesce(degraded_grant_id,'') grant_id, reason, updated_by, updated_at
        from rcs_core.site_production_states where site_id=%s"""),
 ("current_site_epoch", "select epoch, timeline_id, promoted_by, promoted_at from rcs_core.current_site_epoch where site_id=%s"),
 ("site_epoch_policies", "select coalesce(enforcement,'observe') from rcs_core.site_epoch_policies where site_id=%s"),
 ("site_production_lease", """select holder_node, holder_instance, mode, protection_tier, coalesce(grant_id,''),
        epoch, heartbeat_at, expires_at, expires_at > now() as active from rcs_core.site_production_lease where site_id=%s"""),
 ("degradation_grants", """select grant_id, state, protection_level, approved_by, ticket, granted_at, expires_at, scope::text
        from rcs_core.degradation_grants where site_id=%s order by granted_at desc limit 1"""),
 ("console_grants", """select principal_id, count(*) as actions,
        bool_or(action='system.read.sensitive') as has_sensitive, bool_or(action='system.read') as has_read
        from rcs_core.console_grants where site_id=%s and enabled group by 1 order by 1"""),
 ("tasks", "select count(*) from rcs_core.tasks where site_id=%s"),
 ("command_intents", "select count(*) from rcs_core.command_intents where site_id=%s"),
]
out = []
with psycopg.connect(dsn) as c, c.cursor() as cur:
    for name, sql in Q:
        try:
            cur.execute(sql, (site,))
            rows = cur.fetchall() if cur.description else []
            cols = [d[0] for d in cur.description] if cur.description else []
            out.append(f"== {name}")
            out.append(" | ".join(cols))
            for r in rows:
                out.append(" | ".join(str(x) for x in r))
            out.append("")
        except Exception as e:  # 表缺失时保留证据，不中断采集
            out.append(f"== {name}\n<查询失败: {e}>\n")
open(path, "w", encoding="utf-8").write("\n".join(out))
print("db snapshot ok")
PY
( cd "$GATE_DIR" 2>/dev/null && for f in ingress.approved dispatch.approved ingress.json dispatch.json fence-evidence.json; do
    [[ -f "$f" ]] && printf '%s  %s  mode=%s\n' "$(sha256sum "$f" | cut -d' ' -f1)" "$f" "$(stat -c%a "$f")"
  done ) > "$OUT/gates/sha256.txt"
[[ -f "$GATE_DIR/fence-evidence.json" ]] || echo "fence-evidence.json 不存在（隔离证据按口径为 present=false，且只对运维可见）" >> "$OUT/gates/sha256.txt"

echo "== 5/5 清单与报告 =="
( cd "$OUT" && find . -type f ! -name SHA256SUMS -print0 | sort -z | xargs -0 sha256sum ) > "$OUT/SHA256SUMS"
echo "LIVE_RC=$LIVE_RC"
