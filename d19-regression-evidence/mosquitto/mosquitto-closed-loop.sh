#!/usr/bin/env bash
# D19 补充验证：六服务闭环 + 真实 Mosquitto（替代 e2e 用例内嵌 mochi broker）。
# 目的是证明真实 MQTT broker 下 VDA 5050 主题/QoS 与网关-核心-仿真车链路可用。
# 该脚本只读取仓库代码与二进制，不改动业务代码；结果写入 /tmp/d19b/。
set -uo pipefail

ROOT=/workspace/xmover-rcs-n9bsqev7/rcs-runtime
OUT=/tmp/d19b
BIN=$OUT/bin
LOG=$OUT/logs
DB=d19_mqtt
PGURL="postgres://rcs:rcs-dev-secret@127.0.0.1:15432/$DB?sslmode=disable"
SITE=sim-site
MQTT_ADDR=tcp://127.0.0.1:11899
PIDS=()

mkdir -p "$BIN" "$LOG"
cleanup() {
  for pid in "${PIDS[@]:-}"; do kill "$pid" 2>/dev/null; done
  sleep 1
  for pid in "${PIDS[@]:-}"; do kill -9 "$pid" 2>/dev/null; done
  pkill -f "mosquitto -c $OUT/mosquitto.conf" 2>/dev/null
}
trap cleanup EXIT

step() { echo "== $*"; }

step "准备数据库 $DB"
PGPASSWORD=rcs-dev-secret dropdb -h 127.0.0.1 -p 15432 -U rcs --if-exists "$DB"
PGPASSWORD=rcs-dev-secret createdb -h 127.0.0.1 -p 15432 -U rcs "$DB"
(cd "$ROOT" && RCS_PG_URL="$PGURL" go run ./cmd/migrate -domain core >/dev/null 2>&1) || { echo "core 迁移失败"; exit 1; }
(cd "$ROOT" && RCS_PG_URL="$PGURL" go run ./cmd/migrate -domain map >/dev/null 2>&1) || { echo "map 迁移失败"; exit 1; }

step "调度种子"
PGPASSWORD=rcs-dev-secret psql -h 127.0.0.1 -p 15432 -U rcs -d "$DB" -v ON_ERROR_STOP=1 -q <<'SQL'
INSERT INTO rcs_core.scheduling_domains (domain_id, site_id, state)
VALUES ('domain-1','sim-site','active') ON CONFLICT (domain_id) DO NOTHING;
INSERT INTO rcs_core.vehicles (vehicle_id, site_id, current_domain_id)
VALUES ('sim-agv-21','sim-site','domain-1') ON CONFLICT (vehicle_id) DO UPDATE SET current_domain_id='domain-1';
INSERT INTO rcs_core.scheduling_graph
 (site_id, graph_version, edge_id, start_node, end_node, cost_seconds,
  resource_id, conflict_group_id, wait_point_id, wait_capacity)
VALUES ('sim-site','v1','e1','N1','P-01',2,'R-N1P01','cg1','WP-P01',1)
ON CONFLICT (site_id, graph_version, edge_id) DO NOTHING;
INSERT INTO rcs_core.resource_authorizations
 (site_id, physical_resource_id, authorization_version, state, capacity_unit, conflict_group_id)
VALUES ('sim-site','R-N1P01',1,'RELEASED',1,'cg1')
ON CONFLICT (site_id, physical_resource_id) DO UPDATE SET state='RELEASED';
SQL
[ $? -ne 0 ] && { echo "种子失败"; exit 1; }

step "启动真实 Mosquitto"
cat > "$OUT/mosquitto.conf" <<EOF
listener 11899 127.0.0.1
allow_anonymous true
persistence false
log_dest file $LOG/mosquitto.log
EOF
/usr/sbin/mosquitto -c "$OUT/mosquitto.conf" &
PIDS+=($!)
sleep 1
mosquitto_sub -h 127.0.0.1 -p 11899 -t '$SYS/broker/version' -C 1 -W 3 > "$LOG/broker-version.txt" 2>&1
echo "broker: $(cat "$LOG/broker-version.txt")"

step "构建服务二进制"
(cd "$ROOT" && go build -o "$BIN/" ./cmd/...) || { echo "构建失败"; exit 1; }

step "启动六服务（MQTT 指向真实 Mosquitto）"
envs_core=(
  "RCS_SITE_ID=$SITE" "RCS_GRPC_ADDR=127.0.0.1:19101" "RCS_PG_URL=$PGURL"
  "RCS_LUA_ADDR=127.0.0.1:19102" "RCS_ROBOT_ADDR=127.0.0.1:19103"
  "RCS_PERIPH_ADDR=127.0.0.1:19104" "RCS_WORKER_INTERVAL_MS=200"
)
env RCS_SITE_ID=$SITE RCS_GRPC_ADDR=127.0.0.1:19102 RCS_LUA_ALLOWED_SITES=$SITE "$BIN/rcs-lua" >"$LOG/lua.log" 2>&1 &
PIDS+=($!)
env RCS_PERIPH_SITE_ID=$SITE RCS_PERIPH_GRPC_ADDR=127.0.0.1:19104 RCS_PERIPH_DEVICES=door-01:gate "$BIN/rcs-periph" >"$LOG/periph.log" 2>&1 &
PIDS+=($!)
env "${envs_core[@]}" "$BIN/rcs-core" >"$LOG/core.log" 2>&1 &
PIDS+=($!)
env RCS_VDA_SITE_ID=$SITE RCS_VDA_GRPC_ADDR=127.0.0.1:19103 RCS_VDA_MQTT_ADDR=$MQTT_ADDR \
  RCS_VDA_NS=rcs/sim RCS_VDA_VEHICLES=sim-agv-21:2.1.0 RCS_CORE_ADDR=127.0.0.1:19101 \
  "$BIN/rcs-vda5050" >"$LOG/vda.log" 2>&1 &
PIDS+=($!)
# 仿真车上线即发布一次状态（QoS0 非 retain）；等网关订阅完成再启动，避免首发丢失。
sleep 3
env RCS_SIM_SITE_ID=$SITE RCS_SIM_WMS_CLIENT_ID=sim-wms-01 RCS_SIM_API_ADDR=http://127.0.0.1:19105 \
  RCS_SIM_CB_ADDR=127.0.0.1:19106 RCS_SIM_HTTP_ADDR=127.0.0.1:19107 RCS_SIM_MQTT_ADDR=$MQTT_ADDR \
  RCS_SIM_NS=rcs/sim RCS_SIM_VEHICLES=sim-agv-21:2.1.0 \
  "$BIN/rcs-simulator" >"$LOG/sim.log" 2>&1 &
PIDS+=($!)
env RCS_SITE_ID=$SITE RCS_WMS_CLIENT_ID=sim-wms-01 RCS_CORE_ADDR=127.0.0.1:19101 \
  RCS_HTTP_ADDR=127.0.0.1:19105 RCS_WMS_CALLBACK_STATUS_URL=http://127.0.0.1:19106/external/v2.0/task/status \
  RCS_WMS_CALLBACK_CLIENT_ID=RCS-01 "$BIN/rcs-api" >"$LOG/api.log" 2>&1 &
PIDS+=($!)

step "等待就绪"
for i in $(seq 1 100); do
  ok=1
  for p in 19101 19102 19103 19104 19105 19107; do
    (echo > /dev/tcp/127.0.0.1/$p) 2>/dev/null || ok=0
  done
  [ $ok -eq 1 ] && break
  sleep 0.3
done
curl -sf http://127.0.0.1:19105/readyz >/dev/null || { echo "api 未就绪"; tail -5 "$LOG/api.log"; exit 1; }
curl -sf http://127.0.0.1:19107/readyz >/dev/null || { echo "sim 未就绪"; tail -5 "$LOG/sim.log"; exit 1; }
echo "六服务就绪"

step "等车辆位置上报 N1（经真实 Mosquitto）"
pos_ok=0
for i in $(seq 1 200); do
  frame=$(PGPASSWORD=rcs-dev-secret psql -h 127.0.0.1 -p 15432 -U rcs -d "$DB" -Atc \
    "SELECT snapshot::text FROM rcs_core.device_states WHERE site_id='$SITE' AND device_id='sim-agv-21'" 2>/dev/null)
  case "$frame" in *'"frameId": "N1"'*) pos_ok=1; break;; esac
  sleep 0.3
done
[ $pos_ok -eq 1 ] || {
  echo "车辆位置未上报"
  mosquitto_sub -h 127.0.0.1 -p 11899 -t 'rcs/sim/#' -W 5 -v > "$OUT/tap.txt" 2>&1
  echo "--- MQTT 抓包（rcs/sim/# 5s）"; head -n 10 "$OUT/tap.txt"
  echo "--- device_states 行数"; PGPASSWORD=rcs-dev-secret psql -h 127.0.0.1 -p 15432 -U rcs -d "$DB" -Atc "select count(*) from rcs_core.device_states"
  for f in vda sim; do echo "--- $f"; tail -n 30 "$LOG/$f.log"; done
  exit 1
}
echo "车辆状态经 Mosquitto 到达核心"

step "WMS 发布 load→wait→unload"
REQ="$(date -u +%Y-%m-%dT%H:%M:%S.%7N)"
BODY=$(printf '{"ReqId":"E2E-MQTT-1","ClientId":"sim-wms-01","ReqTime":"%s","Data":{"Id":"E2E-T-1","Priority":"normal","Tasks":[{"Type":"load","Station":"P-01","Layer":1},{"Type":"wait","Station":"P-01","Layer":1},{"Type":"unload","Station":"D-01","Layer":1}]}}' "$REQ")
RESP=$(curl -s -X POST -H 'Content-Type: application/json' -d "$BODY" http://127.0.0.1:19105/ep/rcs/v2.0/task)
echo "publish: $RESP"
echo "$RESP" | grep -q '"IsSuccess":true' || {
  echo "WMS 发布被拒"
  for f in core api; do echo "--- $f"; tail -n 25 "$LOG/$f.log"; done
  ss -ltn | grep -E '1910[0-9]' || echo "服务端口均未监听"
  exit 1
}

step "断言 1：任务 SUCCEEDED + wms_state=finished"
t1=0
for i in $(seq 1 300); do
  row=$(PGPASSWORD=rcs-dev-secret psql -h 127.0.0.1 -p 15432 -U rcs -d "$DB" -Atc \
    "SELECT state||'|'||wms_state FROM rcs_core.tasks WHERE site_id='$SITE' AND external_task_id='E2E-T-1'" 2>/dev/null)
  [ "$row" = "9|finished" ] && { t1=1; break; }
  sleep 0.3
done
echo "task=$row (期望 9|finished) -> $([ $t1 -eq 1 ] && echo PASS || echo FAIL)"

step "断言 2：车辆物理动作 pick/drop 各一次"
t2=0
for i in $(seq 1 100); do
  rec=$(curl -s http://127.0.0.1:19107/api/v1/sim/records)
  pick=$(echo "$rec" | jq '[.records[]|select(.kind=="action" and .subject=="sim-agv-21" and .detail=="pick")]|length')
  drop=$(echo "$rec" | jq '[.records[]|select(.kind=="action" and .subject=="sim-agv-21" and .detail=="drop")]|length')
  [ "$pick" = "1" ] && [ "$drop" = "1" ] && { t2=1; break; }
  sleep 0.3
done
echo "pick=$pick drop=$drop -> $([ $t2 -eq 1 ] && echo PASS || echo FAIL)"

step "断言 3：车辆解绑"
t3=0
for i in $(seq 1 100); do
  a=$(PGPASSWORD=rcs-dev-secret psql -h 127.0.0.1 -p 15432 -U rcs -d "$DB" -Atc \
    "SELECT coalesce(assigned_task_id,'') FROM rcs_core.vehicles WHERE site_id='$SITE' AND vehicle_id='sim-agv-21'" 2>/dev/null)
  [ -z "$a" ] && { t3=1; break; }
  sleep 0.3
done
echo "assigned='$a' -> $([ $t3 -eq 1 ] && echo PASS || echo FAIL)"

step "断言 4：资源预约释放"
t4=0
for i in $(seq 1 100); do
  n=$(PGPASSWORD=rcs-dev-secret psql -h 127.0.0.1 -p 15432 -U rcs -d "$DB" -Atc \
    "SELECT count(*) FROM rcs_core.resource_reservations WHERE site_id='$SITE' AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')" 2>/dev/null)
  [ "$n" = "0" ] && { t4=1; break; }
  sleep 0.3
done
echo "active_reservations=$n -> $([ $t4 -eq 1 ] && echo PASS || echo FAIL)"

step "断言 5：WMS 回调 finished 入账"
t5=0
for i in $(seq 1 200); do
  rec=$(curl -s http://127.0.0.1:19107/api/v1/sim/records)
  fin=$(echo "$rec" | jq -r '[.records[]|select(.kind=="booking" and .subject=="status:E2E-T-1" and (.detail|startswith("finished ")))]|length')
  [ "$fin" != "0" ] && { t5=1; break; }
  sleep 0.3
done
echo "finished_bookings=$fin -> $([ $t5 -eq 1 ] && echo PASS || echo FAIL)"

step "MQTT 侧证据"
grep -c 'CONNECT' "$LOG/mosquitto.log" 2>/dev/null | sed 's/^/mosquitto CONNECT 次数: /'
mosquitto_sub -h 127.0.0.1 -p 11899 -t 'rcs/sim/state/sim-agv-21' -C 1 -W 3 > "$LOG/state-sample.json" 2>&1
echo "最后状态采样: $(head -c 160 "$LOG/state-sample.json" 2>/dev/null)"

echo
echo "== 汇总: t1=$t1 t2=$t2 t3=$t3 t4=$t4 t5=$t5"
if [ $t1 -eq 1 ] && [ $t2 -eq 1 ] && [ $t3 -eq 1 ] && [ $t4 -eq 1 ] && [ $t5 -eq 1 ]; then
  echo "RESULT=PASS"
else
  echo "RESULT=FAIL"
fi
