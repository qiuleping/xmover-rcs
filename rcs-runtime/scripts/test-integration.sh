#!/usr/bin/env bash
# 集成测试门禁与执行入口。
#
# D02 落地脚本行为：必需依赖不健康或无集成场景时明确失败（exit 1 并报告原因），
# 而不是静默通过；退出时回收本次启动的容器，RCS_DEV_KEEP=1 可保留本地调试。
set -euo pipefail

RUNTIME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
COMPOSE_FILE="$RUNTIME_ROOT/deploy/compose.dev.yaml"

cleanup() {
  if [ "${RCS_DEV_KEEP:-}" != "1" ]; then
    # 回收本次启动的容器；清理失败不影响测试结果与退出码。
    docker compose -f "$COMPOSE_FILE" down >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

# 启动并等待依赖健康。
docker compose -f "$COMPOSE_FILE" up -d --wait

# 逐一校验依赖健康状态，任一不健康即失败。
unhealthy=0
for svc in postgres redis mosquitto; do
  cid="$(docker compose -f "$COMPOSE_FILE" ps -q "$svc")"
  if [ -z "$cid" ]; then
    echo "依赖未运行: $svc" >&2
    unhealthy=1
    continue
  fi
  status="$(docker inspect --format '{{.State.Health.Status}}' "$cid")"
  if [ "$status" != "healthy" ]; then
    echo "依赖不健康: $svc (状态 $status)" >&2
    unhealthy=1
  fi
done
[ "$unhealthy" -eq 0 ] || { echo "必需依赖未就绪，集成测试中止" >&2; exit 1; }
echo "依赖健康: postgres / redis / mosquitto"

# 无集成场景时明确失败：tests/integration 下没有任何 *_test.go。
shopt -s nullglob
scenes=("$RUNTIME_ROOT"/tests/integration/*_test.go)
if [ "${#scenes[@]}" -eq 0 ]; then
  echo "无集成场景：tests/integration 尚无用例，按验收要求明确失败" >&2
  exit 1
fi

# 场景存在时在已就绪依赖上运行集成测试；数据库连接缺省指向开发编排。
export RCS_TEST_PG_URL="${RCS_TEST_PG_URL:-postgres://rcs:rcs-dev-secret@127.0.0.1:15432/rcs}"
go test -count=1 ./tests/integration/...
echo "集成测试通过"
