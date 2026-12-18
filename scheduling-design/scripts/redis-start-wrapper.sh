#!/usr/bin/env bash
# Redis 无持久化启动包装脚本（移动机器人调度系统）
#
# 设计背景：Redis 采用无持久化方案（不启用 RDB/AOF），彻底消除
#   "异常断电 -> 数据文件损坏 -> 启动失败需人工介入" 场景。
# 本脚本职责：
#   1) 启动参数强制覆盖为无持久化（appendonly no / save ""），杜绝误开持久化；
#   2) 支持以副本模式加入主从 + Sentinel 集群（REDIS_REPLICA_OF），
#      原主恢复后自动作为从节点全量同步，实现零人工介入；
#   3) 启动后健康检查（redis-cli ping），失败自动重试。
#
# 用法：
#   redis-start-wrapper.sh [redis-server 参数...]
#
# 环境变量：
#   REDIS_REPLICA_OF   "<master-host> <master-port>"   以副本模式加入集群（可选）
#   REDIS_BIN          redis-server 路径（默认 redis-server）
#   REDIS_CLI          redis-cli 路径（默认 redis-cli）
#   REDIS_LOG          包装脚本日志（默认 /var/log/monitor-ops/redis-start.log）
#   REDIS_MAX_RETRY    最大启动重试次数（默认 5）
#   REDIS_RETRY_INTERVAL 重试间隔秒（默认 2）
#
# 部署：配合 scripts/redis-wrapped.service 以 systemd 开机自启，
#   断电来电后由 UPS + BIOS 来电自启 + systemd 自动拉起本脚本。

set -u

REDIS_BIN="${REDIS_BIN:-redis-server}"
REDIS_CLI="${REDIS_CLI:-redis-cli}"
REDIS_LOG="${REDIS_LOG:-/var/log/monitor-ops/redis-start.log}"
REDIS_REPLICA_OF="${REDIS_REPLICA_OF:-}"
REDIS_MAX_RETRY="${REDIS_MAX_RETRY:-5}"
REDIS_RETRY_INTERVAL="${REDIS_RETRY_INTERVAL:-2}"

mkdir -p "$(dirname "$REDIS_LOG")" 2>/dev/null || true
log() { echo "[$(date '+%F %T')] $*" >> "$REDIS_LOG"; }

# ---------- 1. 强制无持久化参数（覆盖配置文件） ----------
PERSISTENCE_FLAGS=(--appendonly no --save "")

# ---------- 2. 副本模式参数（可选） ----------
REPLICA_FLAGS=()
if [ -n "$REDIS_REPLICA_OF" ]; then
  # shellcheck disable=SC2086
  REPLICA_FLAGS=(--replicaof $REDIS_REPLICA_OF)
  log "running as replica of: $REDIS_REPLICA_OF"
fi

# ---------- 3. 启动 + 健康检查 + 自动重试 ----------
attempt=0
while [ "$attempt" -lt "$REDIS_MAX_RETRY" ]; do
  attempt=$((attempt + 1))
  log "starting redis (attempt $attempt/$REDIS_MAX_RETRY)"

  "$REDIS_BIN" "${PERSISTENCE_FLAGS[@]}" "${REPLICA_FLAGS[@]}" "$@" &
  REDIS_PID=$!

  # 等待就绪（最多 30 秒）
  ready=0
  for _ in $(seq 1 30); do
    if "$REDIS_CLI" -h 127.0.0.1 ping 2>/dev/null | grep -q PONG; then
      ready=1
      break
    fi
    if ! kill -0 "$REDIS_PID" 2>/dev/null; then
      break   # 进程已退出，进入重试
    fi
    sleep 1
  done

  if [ "$ready" -eq 1 ]; then
    log "redis started OK (pid=$REDIS_PID, attempt=$attempt)"
    wait "$REDIS_PID"   # 前台保持，交给 systemd 管理
    log "redis exited (code=$?)"
    exit 0
  fi

  log "redis not ready within 30s or exited; retry in ${REDIS_RETRY_INTERVAL}s"
  kill "$REDIS_PID" 2>/dev/null || true
  sleep "$REDIS_RETRY_INTERVAL"
done

log "FATAL: redis failed to start after $REDIS_MAX_RETRY attempts"
exit 1
