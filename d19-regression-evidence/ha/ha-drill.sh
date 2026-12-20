#!/usr/bin/env bash
# D19 补充验证：双实例主备接管本地演练。
# 复用同一 PostgreSQL 实例与共享门禁目录模拟"两节点 + VIP 端口切换"：
#   A（19201）生产 → SIGKILL → B 在租约到期后于同一地址接管 → 复跑业务。
# 仅读取仓库代码与二进制，不改动业务代码。结果写入 /tmp/d19b/。
set -uo pipefail

ROOT=/workspace/xmover-rcs-n9bsqev7/rcs-runtime
OUT=/tmp/d19b
BIN=$OUT/bin
LOG=$OUT/ha-log
GATE=$OUT/ha-gate
DB=d19_ha
PGURL="postgres://rcs:rcs-dev-secret@127.0.0.1:15432/$DB?sslmode=disable"
SITE=sim-site
MQTT_ADDR=tcp://127.0.0.1:11898
PSQL="psql -h 127.0.0.1 -p 15432 -U rcs -d $DB -Atc"
BOOT=$(cat /proc/sys/kernel/random/boot_id)
PIDS=()
CORE_PID=""

mkdir -p "$BIN" "$LOG" "$GATE"
cleanup() {
  [ -n "${CORE_PID:-}" ] && kill "$CORE_PID" 2>/dev/null
  for pid in "${PIDS[@]:-}"; do kill "$pid" 2>/dev/null; done
  sleep 1
  [ -n "${CORE_PID:-}" ] && kill -9 "$CORE_PID" 2>/dev/null
  for pid in "${PIDS[@]:-}"; do kill -9 "$pid" 2>/dev/null; done
  pkill -f "mosquitto -c $OUT/mosquitto-ha.conf" 2>/dev/null
}
trap cleanup EXIT
step() { echo "== $*"; }
q() { PGPASSWORD=rcs-dev-secret $PSQL "$1" 2>/dev/null; }

core_env() { # $1=grpc $2=node $3=bootId
  echo "RCS_SITE_ID=$SITE RCS_GRPC_ADDR=127.0.0.1:$1 RCS_PG_URL=$PGURL \
RCS_LUA_ADDR=127.0.0.1:19302 RCS_ROBOT_ADDR=127.0.0.1:19303 RCS_PERIPH_ADDR=127.0.0.1:19304 \
RCS_WORKER_INTERVAL_MS=200 RCS_HA_ENABLED=1 RCS_HA_MODE=active RCS_HA_GATE_DIR=$GATE \
RCS_HA_NODE_ID=$2 RCS_HA_BOOT_ID=$3 RCS_LEASE_TTL_MS=4000 RCS_LEASE_HEARTBEAT_MS=1000 \
RCS_HA_EPOCH_ALLOCATOR=core RCS_HA_AUTO_ACTIVATE=1 RCS_EPOCH_MODE=observe"
}

wait_tcp() { for i in $(seq 1 100); do (echo > /dev/tcp/127.0.0.1/$1) 2>/dev/null && return 0; sleep 0.2; done; return 1; }
wait_mode() { # $1=期望 mode $2=超时秒
  local deadline=$((SECONDS + $2))
  while [ $SECONDS -lt $deadline ]; do
    [ "$(q "select mode from rcs_core.site_production_states where site_id='$SITE'")" = "$1" ] && return 0
    sleep 0.2
  done
  return 1
}
write_gate() { # $1=epoch $2=bootId
  for name in ingress dispatch; do
    cat > "$GATE/$name.approved" <<EOF
{"approved":true,"siteId":"$SITE","bootId":"$2","dispatchEpoch":$1,"siteEpoch":$1,"actor":"d19-test","ticket":"D19-HA-DRILL","reason":"本地双实例演练"}
EOF
    chmod 600 "$GATE/$name.approved"
  done
}
wms_publish() { # $1=taskId
  local req; req="$(date -u +%Y-%m-%dT%H:%M:%S.%7N)"
  curl -s -X POST -H 'Content-Type: application/json' \
    -d "{\"ReqId\":\"HA-$1\",\"ClientId\":\"sim-wms-01\",\"ReqTime\":\"$req\",\"Data\":{\"Id\":\"$1\",\"Priority\":\"normal\",\"Tasks\":[{\"Type\":\"load\",\"Station\":\"P-01\",\"Layer\":1},{\"Type\":\"wait\",\"Station\":\"P-01\",\"Layer\":1},{\"Type\":\"unload\",\"Station\":\"D-01\",\"Layer\":1}]}}" \
    http://127.0.0.1:19305/ep/rcs/v2.0/task
}
wms_publish_retry() { # $1=taskId $2=超时秒
  local deadline=$((SECONDS + $2)) resp=""
  while [ $SECONDS -lt $deadline ]; do
    resp=$(wms_publish "$1")
    case "$resp" in *'"IsSuccess":true'*) echo "$resp"; return 0;; esac
    sleep 1
  done
  echo "$resp"; return 1
}
wait_task() { # $1=taskId $2=超时
  local deadline=$((SECONDS + $2))
  while [ $SECONDS -lt $deadline ]; do
    [ "$(q "select state||'|'||wms_state from rcs_core.tasks where site_id='$SITE' and external_task_id='$1'")" = "9|finished" ] && return 0
    sleep 0.3
  done
  return 1
}
actions() { # $1=动作
  curl -s http://127.0.0.1:19307/api/v1/sim/records | jq --arg a "$1" '[.records[]|select(.kind=="action" and .subject=="sim-agv-21" and .detail==$a)]|length'
}

step "准备数据库与调度种子"
PGPASSWORD=rcs-dev-secret dropdb -h 127.0.0.1 -p 15432 -U rcs --if-exists "$DB"
PGPASSWORD=rcs-dev-secret createdb -h 127.0.0.1 -p 15432 -U rcs "$DB"
(cd "$ROOT" && RCS_PG_URL="$PGURL" go run ./cmd/migrate -domain core >/dev/null 2>&1) || { echo "迁移失败"; exit 1; }
PGPASSWORD=rcs-dev-secret psql -h 127.0.0.1 -p 15432 -U rcs -d "$DB" -q -v ON_ERROR_STOP=1 <<'SQL'
INSERT INTO rcs_core.scheduling_domains (domain_id, site_id, state) VALUES ('domain-1','sim-site','active') ON CONFLICT (domain_id) DO NOTHING;
INSERT INTO rcs_core.vehicles (vehicle_id, site_id, current_domain_id) VALUES ('sim-agv-21','sim-site','domain-1') ON CONFLICT (vehicle_id) DO UPDATE SET current_domain_id='domain-1';
INSERT INTO rcs_core.scheduling_graph (site_id, graph_version, edge_id, start_node, end_node, cost_seconds, resource_id, conflict_group_id, wait_point_id, wait_capacity)
VALUES ('sim-site','v1','e1','N1','P-01',2,'R-N1P01','cg1','WP-P01',1),
       ('sim-site','v1','e2','D-01','P-01',2,'R-D01P01','cg1','WP-P01',1) ON CONFLICT (site_id, graph_version, edge_id) DO NOTHING;
INSERT INTO rcs_core.resource_authorizations (site_id, physical_resource_id, authorization_version, state, capacity_unit, conflict_group_id)
VALUES ('sim-site','R-N1P01',1,'RELEASED',1,'cg1'),
       ('sim-site','R-D01P01',1,'RELEASED',1,'cg1') ON CONFLICT (site_id, physical_resource_id) DO UPDATE SET state='RELEASED';
SQL
[ $? -ne 0 ] && { echo "种子失败"; exit 1; }
rm -f "$GATE"/*.approved

step "启动 Mosquitto 与 A 节点（首启，分配站点代次）"
cat > "$OUT/mosquitto-ha.conf" <<EOF
listener 11898 127.0.0.1
allow_anonymous true
persistence false
log_dest file $LOG/mosquitto.log
EOF
/usr/sbin/mosquitto -c "$OUT/mosquitto-ha.conf" &
PIDS+=($!)
sleep 1
env $(core_env 19201 a boot-a) "$BIN/rcs-core" >"$LOG/A-1.log" 2>&1 &
CORE_PID=$!
wait_tcp 19201 || { echo "A 未监听"; exit 1; }
EPOCH=$(q "select epoch from rcs_core.current_site_epoch where site_id='$SITE'")
echo "分配站点代次 epoch=$EPOCH"
[ -z "$EPOCH" ] && { echo "代次未分配"; tail -5 "$LOG/A-1.log"; exit 1; }

step "写入 ingress/dispatch 门禁（bootId=$BOOT，epoch=$EPOCH）后重启 A"
write_gate "$EPOCH" boot-a
kill "$CORE_PID"; wait "$CORE_PID" 2>/dev/null; CORE_PID=""
sleep 1
env $(core_env 19201 a boot-a) "$BIN/rcs-core" >"$LOG/A-2.log" 2>&1 &
CORE_PID=$!
wait_tcp 19201 || { echo "A 重启未监听"; exit 1; }
if wait_mode ACTIVE_SYNC 20; then echo "A 进入 ACTIVE_SYNC"; else echo "A 未进入 ACTIVE_SYNC: $(q "select mode||'/'||coalesce(reason,'') from rcs_core.site_production_states where site_id='$SITE'")"; tail -8 "$LOG/A-2.log"; exit 1; fi

step "启动其余服务（lua/periph/vda/sim/api 指向 19201）"
env RCS_SITE_ID=$SITE RCS_GRPC_ADDR=127.0.0.1:19302 RCS_LUA_ALLOWED_SITES=$SITE "$BIN/rcs-lua" >"$LOG/lua.log" 2>&1 &
PIDS+=($!)
env RCS_PERIPH_SITE_ID=$SITE RCS_PERIPH_GRPC_ADDR=127.0.0.1:19304 RCS_PERIPH_DEVICES=door-01:gate "$BIN/rcs-periph" >"$LOG/periph.log" 2>&1 &
PIDS+=($!)
env RCS_VDA_SITE_ID=$SITE RCS_VDA_GRPC_ADDR=127.0.0.1:19303 RCS_VDA_MQTT_ADDR=$MQTT_ADDR \
  RCS_VDA_NS=rcs/sim RCS_VDA_VEHICLES=sim-agv-21:2.1.0 RCS_CORE_ADDR=127.0.0.1:19201 \
  "$BIN/rcs-vda5050" >"$LOG/vda.log" 2>&1 &
VDA_PID=$!
PIDS+=($VDA_PID)
sleep 3
env RCS_SIM_SITE_ID=$SITE RCS_SIM_WMS_CLIENT_ID=sim-wms-01 RCS_SIM_API_ADDR=http://127.0.0.1:19305 \
  RCS_SIM_CB_ADDR=127.0.0.1:19306 RCS_SIM_HTTP_ADDR=127.0.0.1:19307 RCS_SIM_MQTT_ADDR=$MQTT_ADDR \
  RCS_SIM_NS=rcs/sim RCS_SIM_VEHICLES=sim-agv-21:2.1.0 "$BIN/rcs-simulator" >"$LOG/sim.log" 2>&1 &
SIM_PID=$!
PIDS+=($SIM_PID)
env RCS_SITE_ID=$SITE RCS_WMS_CLIENT_ID=sim-wms-01 RCS_CORE_ADDR=127.0.0.1:19201 \
  RCS_HTTP_ADDR=127.0.0.1:19305 RCS_WMS_CALLBACK_STATUS_URL=http://127.0.0.1:19306/external/v2.0/task/status \
  RCS_WMS_CALLBACK_CLIENT_ID=RCS-01 "$BIN/rcs-api" >"$LOG/api.log" 2>&1 &
PIDS+=($!)
for p in 19201 19302 19303 19304 19305 19307; do wait_tcp $p || { echo "端口 $p 未就绪"; exit 1; }; done
sleep 2
for i in $(seq 1 150); do
  frame=$(q "select snapshot::text from rcs_core.device_states where site_id='$SITE' and device_id='sim-agv-21'")
  case "$frame" in *'"frameId": "N1"'*) break;; esac
  sleep 0.3
done
case "$frame" in *'"frameId": "N1"'*) echo "车辆状态已上报";; *) echo "车辆状态未上报"; tail -5 "$LOG/vda.log"; exit 1;; esac

step "接管前：提交任务 T1 并等完成"
R1=$(wms_publish_retry HA-T-1 30); echo "publish1: $R1"
wait_task HA-T-1 90 && echo "T1 SUCCEEDED" || { echo "T1 未完成"; exit 1; }
echo "T1 动作 pick=$(actions pick) drop=$(actions drop)"

step "SIGKILL A（模拟主机断电）"
T0=$(date +%s.%N)
kill -9 "$CORE_PID" 2>/dev/null; wait "$CORE_PID" 2>/dev/null; CORE_PID=""
echo "A 已强制终止，t0=$T0"

step "等待租约到期后由 B 在同一地址接管"
EXP=$(q "select extract(epoch from expires_at) from rcs_core.site_production_lease where site_id='$SITE'")
NOW=$(date +%s.%N)
SLEEP=$(awk -v e="$EXP" -v n="$NOW" 'BEGIN{d=e-n+1.5; if(d<0)d=0; printf "%.1f", d}')
echo "租约剩余 ${SLEEP}s，等待后启动 B"
sleep "$SLEEP"
write_gate "$EPOCH" boot-b
env $(core_env 19201 b boot-b) "$BIN/rcs-core" >"$LOG/B-1.log" 2>&1 &
CORE_PID=$!
wait_tcp 19201 || { echo "B 未监听"; exit 1; }
if wait_mode ACTIVE_SYNC 40; then
  T1=$(date +%s.%N)
  RTO=$(awk -v a="$T0" -v b="$T1" 'BEGIN{printf "%.1f", b-a}')
  echo "B 接管成功，接管耗时 RTO=${RTO}s"
else
  echo "B 未接管: $(q "select mode||'/'||coalesce(reason,'') from rcs_core.site_production_states where site_id='$SITE'")"
  tail -10 "$LOG/B-1.log"; exit 1
fi
echo "接管后租约: $(q "select holder_node||'|'||epoch||'|'||mode from rcs_core.site_production_lease where site_id='$SITE'")"

PRE_PICK=$(actions pick); PRE_DROP=$(actions drop)
echo "接管前累计动作 pick=$PRE_PICK drop=$PRE_DROP"
step "接管后：重启 vda/sim 完成设备重连（新核心无内存会话）"
kill "$VDA_PID" 2>/dev/null; wait "$VDA_PID" 2>/dev/null
kill "$SIM_PID" 2>/dev/null; wait "$SIM_PID" 2>/dev/null
sleep 1
env RCS_VDA_SITE_ID=$SITE RCS_VDA_GRPC_ADDR=127.0.0.1:19303 RCS_VDA_MQTT_ADDR=$MQTT_ADDR \
  RCS_VDA_NS=rcs/sim RCS_VDA_VEHICLES=sim-agv-21:2.1.0 RCS_CORE_ADDR=127.0.0.1:19201 \
  "$BIN/rcs-vda5050" >"$LOG/vda-2.log" 2>&1 &
VDA_PID=$!; PIDS+=($VDA_PID)
sleep 3
env RCS_SIM_SITE_ID=$SITE RCS_SIM_WMS_CLIENT_ID=sim-wms-01 RCS_SIM_API_ADDR=http://127.0.0.1:19305 \
  RCS_SIM_CB_ADDR=127.0.0.1:19306 RCS_SIM_HTTP_ADDR=127.0.0.1:19307 RCS_SIM_MQTT_ADDR=$MQTT_ADDR \
  RCS_SIM_NS=rcs/sim RCS_SIM_VEHICLES=sim-agv-21:2.1.0 "$BIN/rcs-simulator" >"$LOG/sim-2.log" 2>&1 &
SIM_PID=$!; PIDS+=($SIM_PID)
sleep 4

step "接管后：提交任务 T2 并等完成（验证唯一派发、无重复物理动作）"
R2=$(wms_publish_retry HA-T-2 30); echo "publish2: $R2"
wait_task HA-T-2 90 && echo "T2 SUCCEEDED" || {
  echo "T2 未完成"
  echo "task: $(q "select state||'|'||wms_state from rcs_core.tasks where site_id='$SITE' and external_task_id='HA-T-2'")"
  echo "states: $(q "select count(*) from rcs_core.device_states where site_id='$SITE'")"
  tail -n 15 "$LOG/B-1.log"
  exit 1
}
PK=$(actions pick); DP=$(actions drop)
echo "重启后动作 pick=$PK drop=$DP（期望 1/1，即 T2 单次执行）"
TASKS=$(q "select count(*) from rcs_core.tasks where site_id='$SITE'")
echo "任务行数=$TASKS（期望 2）"

step "旧主复电：起 A2 于 19202，不得取得派发权"
# 门禁保持在线节点（boot-b）的批准：旧主既拿不到租约，也不得把门禁改回自己的 boot_id。
write_gate "$EPOCH" boot-b
env $(core_env 19202 a boot-a) "$BIN/rcs-core" >"$LOG/A-3.log" 2>&1 &
A2=$!
PIDS+=($A2)
sleep 6
MODE_A2=$(grep -o 'production lease held by other boot' "$LOG/A-3.log" | head -1)
echo "A2 日志: ${MODE_A2:-未出现租约冲突告警}"
echo "租约仍属: $(q "select holder_node from rcs_core.site_production_lease where site_id='$SITE'")"
echo "站点状态: $(q "select mode from rcs_core.site_production_states where site_id='$SITE'")"
PK2=$(actions pick); DP2=$(actions drop)
echo "复电后动作 pick=$PK2 drop=$DP2（应仍为 1/1，旧主不得派发）"

step "旧主复电后：B 是否仍能派发（验证状态投影一致性）"
R3=$(wms_publish_retry HA-T-3 60); echo "publish3: $R3"
if wait_task HA-T-3 90; then T3=1; else T3=0; fi
echo "T3=$T3 站点状态=$(q "select mode from rcs_core.site_production_states where site_id='$SITE'") 租约=$(q "select holder_node from rcs_core.site_production_lease where site_id='$SITE'")"
PK3=$(actions pick); DP3=$(actions drop)
echo "T3 后动作 pick=$PK3 drop=$DP3（期望 2/2）"
echo "T3_succeeded=$T3"

echo
PASS=1
[ "$PK" = "1" ] && [ "$DP" = "1" ] || PASS=0
[ "$PRE_PICK" = "1" ] && [ "$PRE_DROP" = "1" ] || PASS=0
[ "$TASKS" = "2" ] || PASS=0
[ "$PK2" = "1" ] && [ "$DP2" = "1" ] || PASS=0
[ "$(q "select holder_node from rcs_core.site_production_lease where site_id='$SITE'")" = "b" ] || PASS=0
[ "${T3:-0}" = "1" ] || PASS=0
[ "$(q "select mode from rcs_core.site_production_states where site_id='$SITE'")" = "ACTIVE_SYNC" ] || PASS=0
[ "$PK3" = "2" ] && [ "$DP3" = "2" ] || PASS=0
echo "RESULT=$([ $PASS -eq 1 ] && echo PASS || echo FAIL) RTO=${RTO}s"
