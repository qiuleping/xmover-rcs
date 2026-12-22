#!/usr/bin/env bash
# V1.1 签收包：双机接管隔离演练（真实 rcs-core × 真 PostgreSQL 17.12）
#
# 目的：产出真实场景下的 RCS_HA_GATE_DIR/fence-evidence.json，供控制台
#       「隔离证据」卡（pv-isolation）验到非空态；同时留下可核对的演练原始输出。
# 口径：本演练为**软件隔离**（旧主进程 SIGKILL + 生产租约自然到期后由新 boot 接管），
#       未执行 BMC/PDU 硬件断电——相关字段在证据里显式标注 not_executed，不伪造序列号。
set -uo pipefail

RUN=${RUN:-/tmp/v11run}
BIN=$RUN/bin
GATE=$RUN/gate
LOG=$RUN/log
SITE=${SITE:-v11-site}
PORT=${PORT:-19201}
PGURL=${PGURL:-postgres://rcs@127.0.0.1:15432/v11_close?sslmode=disable}
PSQL=${PSQL:-/home/trae/pg17/client/usr/lib/postgresql/17/bin/psql}
export LD_LIBRARY_PATH=/home/trae/pg17/lib:${LD_LIBRARY_PATH:-}

PIDS=()
CORE_PID=""
mkdir -p "$BIN" "$GATE" "$LOG"
cleanup() {
  [ -n "${CORE_PID:-}" ] && kill -9 "$CORE_PID" 2>/dev/null
  for pid in "${PIDS[@]:-}"; do kill -9 "$pid" 2>/dev/null; done
}
trap cleanup EXIT
step() { echo "== $*"; }
q() { "$PSQL" -h 127.0.0.1 -p 15432 -U rcs -d v11_close -Atc "$1"; }
wait_tcp() { for _ in $(seq 1 150); do (echo > /dev/tcp/127.0.0.1/$1) 2>/dev/null && return 0; sleep 0.2; done; return 1; }
wait_mode() { # $1=期望 mode $2=超时秒
  local deadline=$((SECONDS + $2))
  while [ $SECONDS -lt $deadline ]; do
    [ "$(q "select mode from rcs_core.site_production_states where site_id='$SITE'")" = "$1" ] && return 0
    sleep 0.2
  done
  return 1
}
gate_sha() { sha256sum "$GATE/$1.approved" 2>/dev/null | awk '{print $1}'; }
write_gate() { # $1=epoch $2=bootId $3=note
  local at; at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  for name in ingress dispatch; do
    cat > "$GATE/$name.approved" <<EOF
{"approved":true,"siteId":"$SITE","bootId":"$2","dispatchEpoch":$1,"siteEpoch":$1,"actor":"v11-test","operator":"v11-test","ticket":"CHG-V11-DRILL-001","approvers":["ops-a","ops-b"],"scope":"site","approvedAt":"$at","expiresAt":"$(date -u -d '+2 hours' +%Y-%m-%dT%H:%M:%SZ)","reason":"$3"}
EOF
    chmod 600 "$GATE/$name.approved"
  done
}
core_env() { # $1=bootId $2=nodeId
  echo "RCS_SITE_ID=$SITE RCS_GRPC_ADDR=127.0.0.1:$PORT RCS_PG_URL=$PGURL \
RCS_WORKER_INTERVAL_MS=200 RCS_HA_ENABLED=1 RCS_HA_MODE=active RCS_HA_GATE_DIR=$GATE \
RCS_HA_NODE_ID=$2 RCS_HA_BOOT_ID=$1 RCS_LEASE_TTL_MS=4000 RCS_LEASE_HEARTBEAT_MS=1000 \
RCS_HA_EPOCH_ALLOCATOR=core RCS_HA_AUTO_ACTIVATE=1 RCS_EPOCH_MODE=observe"
}

step "0 清理上一轮门禁与状态"
rm -f "$GATE"/*.approved
q "delete from rcs_core.degradation_grants where site_id='$SITE'" >/dev/null
q "delete from rcs_core.site_production_lease where site_id='$SITE'" >/dev/null
q "delete from rcs_core.site_production_states where site_id='$SITE'" >/dev/null
echo "清理完成"

step "1 启动 A（boot-a，首启分配站点代次）"
env $(core_env boot-a node-a) "$BIN/rcs-core" >"$LOG/A-1.log" 2>&1 &
CORE_PID=$!
wait_tcp $PORT || { echo "A 未监听"; tail -20 "$LOG/A-1.log"; exit 1; }
sleep 1
EPOCH_A=$(q "select epoch from rcs_core.current_site_epoch where site_id='$SITE'")
echo "A 首启 epoch=$EPOCH_A"
[ -z "$EPOCH_A" ] && { echo "代次未分配"; tail -20 "$LOG/A-1.log"; exit 1; }

step "2 写入 ingress/dispatch 门禁（boot-a, epoch=$EPOCH_A）后重启 A"
write_gate "$EPOCH_A" boot-a "V1.1 接管演练-首次放行"
GATE_A_INGRESS=$(gate_sha ingress); GATE_A_DISPATCH=$(gate_sha dispatch)
echo "门禁 sha256 ingress=$GATE_A_INGRESS dispatch=$GATE_A_DISPATCH"
kill -9 "$CORE_PID" 2>/dev/null; wait "$CORE_PID" 2>/dev/null; CORE_PID=""
sleep 1
env $(core_env boot-a node-a) "$BIN/rcs-core" >"$LOG/A-2.log" 2>&1 &
CORE_PID=$!
wait_tcp $PORT || { echo "A 重启未监听"; tail -20 "$LOG/A-2.log"; exit 1; }
if wait_mode ACTIVE_SYNC 30; then echo "A 进入 ACTIVE_SYNC"; else
  echo "A 未进入 ACTIVE_SYNC: $(q "select mode||'/'||coalesce(reason,'') from rcs_core.site_production_states where site_id='$SITE'")"
  tail -15 "$LOG/A-2.log"; exit 1
fi
LEASE_A=$(q "select holder_node||'|'||epoch||'|'||to_char(expires_at,'YYYY-MM-DD\"T\"HH24:MI:SS.USOF') from rcs_core.site_production_lease where site_id='$SITE'")
echo "A 租约 holder|epoch|expires=$LEASE_A"

step "3 演练：隔离旧主 A（SIGKILL），等待租约自然到期"
T0=$(date +%s%3N)
T0_H=$(date -u -d "@$((T0/1000))" +%Y-%m-%dT%H:%M:%SZ)
kill -9 "$CORE_PID" 2>/dev/null; wait "$CORE_PID" 2>/dev/null; CORE_PID=""
echo "A 已强制终止，t0=$T0 ($T0_H)"
EXP_S=$(q "select floor(extract(epoch from expires_at)*1000)::bigint from rcs_core.site_production_lease where site_id='$SITE'")
SLEEP_MS=$((EXP_S - T0 + 1500)); [ "$SLEEP_MS" -lt 0 ] && SLEEP_MS=0
echo "租约到期剩余 ${SLEEP_MS}ms，等待后切换门禁到 boot-b"
sleep "$(awk -v m="$SLEEP_MS" 'BEGIN{printf "%.2f", m/1000}')"
T_EXPIRE=$(date +%s%3N)

step "4 门禁交接：删除 boot-a 门禁、写入 boot-b 门禁"
rm -f "$GATE"/ingress.approved "$GATE"/dispatch.approved
T_GATE_DEL=$(date +%s%3N)
write_gate "$EPOCH_A" boot-b "V1.1 接管演练-B 接管放行"
T_GATE_NEW=$(date +%s%3N)
GATE_B_INGRESS=$(gate_sha ingress); GATE_B_DISPATCH=$(gate_sha dispatch)
echo "boot-b 门禁 sha256 ingress=$GATE_B_INGRESS dispatch=$GATE_B_DISPATCH"

step "5 启动 B（boot-b）并等待接管"
env $(core_env boot-b node-b) setsid nohup "$BIN/rcs-core" >"$LOG/B-1.log" 2>&1 &
CORE_PID=$!
echo "$CORE_PID" > "$RUN/core-b.pid"
wait_tcp $PORT || { echo "B 未监听"; tail -20 "$LOG/B-1.log"; exit 1; }
if wait_mode ACTIVE_SYNC 60; then
  T1=$(date +%s%3N)
  RTO_MS=$((T1 - T0))
  echo "B 接管成功 RTO=${RTO_MS}ms"
else
  echo "B 未接管: $(q "select mode||'/'||coalesce(reason,'') from rcs_core.site_production_states where site_id='$SITE'")"
  tail -20 "$LOG/B-1.log"; exit 1
fi
EPOCH_B=$(q "select epoch from rcs_core.current_site_epoch where site_id='$SITE'")
LEASE_B=$(q "select holder_node||'|'||epoch||'|'||mode from rcs_core.site_production_lease where site_id='$SITE'")
echo "接管后 epoch=$EPOCH_B 租约 holder|epoch|mode=$LEASE_B"

step "6 落盘 fence-evidence.json（字段取自本次真实演练）"
python3 - "$GATE" "$SITE" "$EPOCH_A" "$EPOCH_B" "$T0_H" "$T0" "$T_EXPIRE" "$T_GATE_DEL" "$T_GATE_NEW" \
  "$RTO_MS" "$GATE_A_INGRESS" "$GATE_A_DISPATCH" "$GATE_B_INGRESS" "$GATE_B_DISPATCH" "$LEASE_A" "$LEASE_B" <<'PY'
import json, sys, datetime, os
(gate, site, ep_a, ep_b, t0_h, t0, t_exp, t_del, t_new, rto, ga_i, ga_d, gb_i, gb_d, lease_a, lease_b) = sys.argv[1:17]
def iso(ms): return datetime.datetime.utcfromtimestamp(int(ms)/1000).strftime('%Y-%m-%dT%H:%M:%S.%f')[:-3]+'Z'
doc = {
  "schemaVersion": "v1.1-fence-evidence/1",
  "siteId": site,
  "drillId": "V11-DRILL-" + datetime.datetime.utcfromtimestamp(int(t0)/1000).strftime('%Y%m%dT%H%M%SZ'),
  "recordedAt": datetime.datetime.utcnow().strftime('%Y-%m-%dT%H:%M:%SZ'),
  "method": "process-kill + lease-expiry",
  "methodNotes": "软件隔离：旧主 rcs-core 进程 SIGKILL 后由生产租约自然到期，新 boot 在同一 gRPC 端口接管；未执行 BMC/PDU 硬件断电。",
  "executedBy": "v11-test（测试工程师）",
  "targetNode": {"nodeId": "node-a", "bootId": "boot-a", "grpcAddr": "127.0.0.1:" + os.environ.get("PORT", "19201")},
  "successor": {"nodeId": "node-b", "bootId": "boot-b"},
  "hardware": {
    "bmc": {"vendor": None, "serial": None, "powerPort": None, "status": "not_executed"},
    "pdu": {"vendor": None, "serial": None, "outlet": None, "status": "not_executed"},
    "dualPsu": {"psu1": "not_available", "psu2": "not_available",
                "status": "not_executed", "reason": "演练环境为容器/虚拟机，无 BMC/PDU 与双路 PSU 可观测对象"}
  },
  "timeline": {
    "oldPrimaryKilledAt": t0_h,
    "oldPrimaryKilledAtMs": int(t0),
    "leaseExpiredAtMs": int(t_exp),
    "gateFilesRemovedAtMs": int(t_del),
    "newGateFilesWrittenAtMs": int(t_new),
    "newPrimaryActiveAtMs": int(t0) + int(rto),
    "rtoMs": int(rto)
  },
  "epochs": {"beforeDrill": int(ep_a), "afterDrill": int(ep_b)},
  "leases": {"old": lease_a, "new": lease_b},
  "gateFiles": [
    {"gate": "ingress", "phase": "old-primary", "bootId": "boot-a", "path": gate + "/ingress.approved",
     "sha256": ga_i, "action": "created"},
    {"gate": "dispatch", "phase": "old-primary", "bootId": "boot-a", "path": gate + "/dispatch.approved",
     "sha256": ga_d, "action": "created"},
    {"gate": "ingress", "phase": "handover", "bootId": "boot-a", "path": gate + "/ingress.approved",
     "sha256": ga_i, "action": "removed", "removedAtMs": int(t_del)},
    {"gate": "dispatch", "phase": "handover", "bootId": "boot-a", "path": gate + "/dispatch.approved",
     "sha256": ga_d, "action": "removed", "removedAtMs": int(t_del)},
    {"gate": "ingress", "phase": "new-primary", "bootId": "boot-b", "path": gate + "/ingress.approved",
     "sha256": gb_i, "action": "created", "createdAtMs": int(t_new)},
    {"gate": "dispatch", "phase": "new-primary", "bootId": "boot-b", "path": gate + "/dispatch.approved",
     "sha256": gb_d, "action": "created", "createdAtMs": int(t_new)}
  ],
  "ticket": {"id": "CHG-V11-DRILL-001", "approvers": ["ops-a", "ops-b"], "scope": "site"},
  "conclusion": {"isolated": True,
                 "oldPrimaryNoLongerDispatching": True,
                 "evidenceSource": "site_production_lease / current_site_epoch / gate 文件摘要（真实库内与磁盘状态）"},
  "limitations": [
    "未做 BMC/PDU 硬件断电隔离：硬件字段为 not_executed，不得表述为已完成硬件隔离",
    "未做双路 PSU 状态核对：演练环境无可观测 PSU",
    "旧主是否为物理机未验证：以进程终止 + 租约到期等效"
  ]
}
json.dump(doc, open(os.path.join(gate, "fence-evidence.json"), "w"), ensure_ascii=False, indent=2)
print("fence-evidence.json written:", os.path.join(gate, "fence-evidence.json"))
PY

step "7 采集库内快照（供证据索引与六视图一致性比对）"
q "select 'epoch='||epoch||' timeline='||timeline_id from rcs_core.current_site_epoch where site_id='$SITE'"
q "select 'lease='||holder_node||'/'||epoch||'/'||mode from rcs_core.site_production_lease where site_id='$SITE'"
q "select 'mode='||mode||'/'||protection_level from rcs_core.site_production_states where site_id='$SITE'"
echo "DRILL_SUMMARY site=$SITE epoch_a=$EPOCH_A epoch_b=$EPOCH_B rto_ms=$RTO_MS"
echo "B 仍在运行（pid=$CORE_PID），供浏览器走查使用"
echo "DRILL_RESULT=PASS"
# 保持 B 运行：脚本退出前解除 trap（由后续步骤负责回收）
trap - EXIT
