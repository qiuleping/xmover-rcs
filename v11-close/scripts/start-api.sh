#!/usr/bin/env bash
# 启动 rcs-api（V1.1 签收包浏览器走查用）：真网关 + 真核心 + 真 PG。
# 令牌口径：控制台令牌走 RCS_API_CONSOLE_TOKENS（带 principal），
#           /ops/* 运维只读走 RCS_API_ADMIN_TOKENS（token→siteId，无 principal）。
set -uo pipefail
RUN=${RUN:-/tmp/v11run}
BIN=$RUN/bin
LOG=$RUN/log
SITE=v11-site
PORT=${API_PORT:-18100}
export RCS_SITE_ID=$SITE
export RCS_WMS_CLIENT_ID=wms-v11
export RCS_CORE_ADDR=127.0.0.1:19201
export RCS_HTTP_ADDR=127.0.0.1:$PORT
export RCS_HA_GATE_DIR=$RUN/gate
export RCS_API_CONSOLE_TOKENS="tok-ops:$SITE:ops-zhang;tok-dispatcher:$SITE:disp-li;tok-nogrant:$SITE:no-grant-user"
export RCS_API_ADMIN_TOKENS="admin-ops-token:$SITE"
mkdir -p "$LOG"
setsid nohup "$BIN/rcs-api" >"$LOG/api.log" 2>&1 &
echo $! > "$RUN/api.pid"
for _ in $(seq 1 100); do
  (echo > /dev/tcp/127.0.0.1/$PORT) 2>/dev/null && { echo "api listening on $PORT pid=$(cat "$RUN/api.pid")"; exit 0; }
  sleep 0.2
done
echo "api 未监听"; tail -20 "$LOG/api.log"; exit 1
