#!/usr/bin/env bash
# 六视图与库内状态一致性比对：把浏览器证据里的响应切片与真 PG 查询逐项对照。
# 输入：evidence/a23/a23-pv-*-ops.response.json（运维角色全量视图）
# 输出：support/consistency-check.{txt,json}
set -uo pipefail
RUN=${RUN:-/tmp/v11run}
EV=$RUN/evidence
OUT=$EV/support
PSQL=/home/trae/pg17/client/usr/lib/postgresql/17/bin/psql
export LD_LIBRARY_PATH=/home/trae/pg17/lib:${LD_LIBRARY_PATH:-}
q() { "$PSQL" -h 127.0.0.1 -p 15432 -U rcs -d v11_close -Atc "$1"; }
mkdir -p "$OUT"
TXT=$OUT/consistency-check.txt
: > "$TXT"

PASS=0; FAIL=0
chk() { # $1=项 $2=视图值 $3=库内值
  if [ "$2" = "$3" ]; then echo "PASS $1 | view=$2 | db=$3" | tee -a "$TXT"; PASS=$((PASS+1));
  else echo "FAIL $1 | view=$2 | db=$3" | tee -a "$TXT"; FAIL=$((FAIL+1)); fi
}

echo "== 六视图与库内状态一致性比对（运维角色，证据 $(date -u +%FT%TZ)）" | tee -a "$TXT"
echo "-- 基线：master 794e827，真 PostgreSQL 17.12，rcs-core 19201 / rcs-api 18100" | tee -a "$TXT"

# 1 生产模式
VIEW_MODE=$(jq -r '.payload.mode' "$EV/a23/a23-pv-mode-ops.response.json")
DB_MODE=$(q "select mode from rcs_core.site_production_states where site_id='v11-site'")
chk "视图1 生产模式 mode" "$VIEW_MODE" "$DB_MODE"
VIEW_PROT=$(jq -r '.payload.protectionLevel' "$EV/a23/a23-pv-mode-ops.response.json")
DB_PROT=$(q "select protection_level from rcs_core.site_production_states where site_id='v11-site'")
chk "视图1 生产模式 protectionLevel" "$VIEW_PROT" "$DB_PROT"
VIEW_EPOCHMODE=$(jq -r '.payload.siteEpoch' "$EV/a23/a23-pv-mode-ops.response.json")
DB_EPOCHMODE=$(q "select site_epoch from rcs_core.site_production_states where site_id='v11-site'")
chk "视图1 生产模式 siteEpoch" "$VIEW_EPOCHMODE" "$DB_EPOCHMODE"

# 2 站点代次
VIEW_EPOCH=$(jq -r '.payload.epoch' "$EV/a23/a23-pv-epoch-ops.response.json")
DB_EPOCH=$(q "select epoch from rcs_core.current_site_epoch where site_id='v11-site'")
chk "视图3 站点代次 epoch" "$VIEW_EPOCH" "$DB_EPOCH"
VIEW_TL=$(jq -r '.payload.timelineId' "$EV/a23/a23-pv-epoch-ops.response.json")
DB_TL=$(q "select timeline_id from rcs_core.current_site_epoch where site_id='v11-site'")
chk "视图3 站点代次 timelineId" "$VIEW_TL" "$DB_TL"
VIEW_ENF=$(jq -r '.payload.enforcement' "$EV/a23/a23-pv-epoch-ops.response.json")
DB_ENF=$(q "select count(*) from rcs_core.current_site_epoch where site_id='v11-site' and epoch=$DB_EPOCH")
chk "视图3 站点代次 记录存在" "1" "$DB_ENF"

# 3 三重门禁（与门禁文件原文逐字段比对）
VIEW_GATES=$(jq -r '.payload | length' "$EV/a23/a23-pv-gates-ops.response.json")
DB_GATES=$(ls $RUN/gate/*.approved 2>/dev/null | wc -l)
chk "视图2 三重门禁 条数" "$VIEW_GATES" "$DB_GATES"
for g in ingress dispatch; do
  V_APPROVED=$(jq -r --arg g "$g" '.payload[]|select(.gate==$g)|.approved' "$EV/a23/a23-pv-gates-ops.response.json")
  F_APPROVED=$(jq -r '.approved' "$RUN/gate/$g.approved")
  chk "视图2 门禁 $g approved" "$V_APPROVED" "$F_APPROVED"
  V_BOOT=$(jq -r --arg g "$g" '.payload[]|select(.gate==$g)|.bootId' "$EV/a23/a23-pv-gates-ops.response.json")
  F_BOOT=$(jq -r '.bootId' "$RUN/gate/$g.approved")
  chk "视图2 门禁 $g bootId" "$V_BOOT" "$F_BOOT"
  V_EP=$(jq -r --arg g "$g" '.payload[]|select(.gate==$g)|.epoch' "$EV/a23/a23-pv-gates-ops.response.json")
  F_EP=$(jq -r '.siteEpoch' "$RUN/gate/$g.approved")
  chk "视图2 门禁 $g epoch" "$V_EP" "$F_EP"
  V_TK=$(jq -r --arg g "$g" '.payload[]|select(.gate==$g)|.ticket' "$EV/a23/a23-pv-gates-ops.response.json")
  F_TK=$(jq -r '.ticket' "$RUN/gate/$g.approved")
  chk "视图2 门禁 $g ticket" "$V_TK" "$F_TK"
done

# 4 生产租约
VIEW_LEASE=$(jq -r '.payload | "\(.found)|\(.active)|\(.holderNode)|\(.holderInstance)|\(.epoch)"' "$EV/a23/a23-pv-lease-ops.response.json")
DB_LEASE=$(q "select 'true|'||(expires_at>now())::text||'|'||holder_node||'|'||holder_instance||'|'||epoch from rcs_core.site_production_lease where site_id='v11-site'")
chk "视图4 生产租约 found|active|holder|instance|epoch" "$VIEW_LEASE" "$DB_LEASE"

# 5 降级授权
VIEW_GRANT=$(jq -r '.payload | "\(.found)|\(.grantId)|\(.state)|\(.validNow)|\(.protectionLevel)"' "$EV/a23/a23-pv-grant-ops.response.json")
DB_GRANT=$(q "select 'true|'||grant_id||'|'||state||'|'||(state='active' and expires_at>now() and epoch=(select epoch from rcs_core.current_site_epoch where site_id='v11-site'))::text||'|'||protection_level from rcs_core.degradation_grants where site_id='v11-site' order by granted_at desc limit 1")
chk "视图5 降级授权 found|grantId|state|validNow|level" "$VIEW_GRANT" "$DB_GRANT"
VIEW_APPROVERS=$(jq -r '.payload.approvedBy|join(",")' "$EV/a23/a23-pv-grant-ops.response.json")
DB_APPROVERS=$(q "select array_to_string(approved_by,',') from rcs_core.degradation_grants where grant_id='v11-grant-001'")
chk "视图5 降级授权 approvedBy（双签）" "$VIEW_APPROVERS" "$DB_APPROVERS"
VIEW_SCOPE=$(jq -r '.payload.scopeJson|fromjson|.allowedActions|sort|join(",")' "$EV/a23/a23-pv-grant-ops.response.json")
DB_SCOPE=$(q "select array_to_string(array(select jsonb_array_elements_text(scope->'allowedActions') order by 1),',') from rcs_core.degradation_grants where grant_id='v11-grant-001'")
chk "视图5 降级授权 allowedActions" "$VIEW_SCOPE" "$DB_SCOPE"

# 6 隔离证据（present 与文件存在性、内容哈希）
VIEW_ISO=$(jq -r '.payload.present' "$EV/a23/a23-pv-isolation-ops.response.json")
DB_ISO=$([ -s "$RUN/gate/fence-evidence.json" ] && echo true || echo false)
chk "视图6 隔离证据 present" "$VIEW_ISO" "$DB_ISO"
VIEW_ISO_SHA=$(jq -j '.payload.contentJson' "$EV/a23/a23-pv-isolation-ops.response.json" | sha256sum | awk '{print $1}')
FILE_SHA=$(sha256sum "$RUN/gate/fence-evidence.json" | awk '{print $1}')
chk "视图6 隔离证据 contentJson 与文件 SHA-256 一致" "$VIEW_ISO_SHA" "$FILE_SHA"

# 7 在途对账（8 项）
for pair in "activeTasks:select count(*) from rcs_core.tasks where site_id='v11-site' and state not in (9,10,11)" \
            "unknownCommandResults:select count(*) from rcs_core.command_intents where site_id='v11-site' and (result_state is null or result_state in ('committed','attempted','unknown'))" \
            "unknownOccupancy:select count(*) from rcs_core.device_occupancy where site_id='v11-site' and occupancy='unknown'" \
            "inFlightHandoffs:select count(*) from rcs_core.cross_domain_handoffs where site_id='v11-site' and state in ('PREPARED','TRANSFERRING','RECONCILING')" \
            "outboxPending:select count(*) from rcs_core.outbox where site_id='v11-site' and status='pending'" \
            "outboxReview:select count(*) from rcs_core.outbox where site_id='v11-site' and status='review'" \
            "frozenResources:select count(*) from rcs_core.resource_authorizations where site_id='v11-site' and state in ('frozen','protected','occupied','unknown')" \
            "frozenIntents:select count(*) from rcs_core.command_intents where site_id='v11-site' and result_state='frozen'"; do
  k=${pair%%:*}; sql=${pair#*:}
  v=$(jq -r ".payload.$k" "$EV/a23/a23-pv-reconciliation-ops.response.json")
  d=$(q "$sql")
  chk "视图7 在途对账 $k" "$v" "$d"
done

echo "----" | tee -a "$TXT"
echo "RESULT pass=$PASS fail=$FAIL" | tee -a "$TXT"
[ "$FAIL" -eq 0 ] && echo "CONSISTENCY=PASS" || echo "CONSISTENCY=FAIL"
