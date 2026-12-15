#!/usr/bin/env bash
# 端到端测试门禁与执行入口。
#
# D02 落地脚本行为：依赖不健康或无 e2e 场景时明确失败；退出时回收本次启动的容器，
# RCS_DEV_KEEP=1 可保留本地调试。e2e 场景依赖独立仿真器（D07）与仿真地图。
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

# 必需依赖健康门禁，任一不健康即失败。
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
[ "$unhealthy" -eq 0 ] || { echo "必需依赖未就绪，e2e 测试中止" >&2; exit 1; }
echo "依赖健康: postgres / redis / mosquitto"

# 无 e2e 场景时明确失败：tests/e2e 下没有任何 *_test.go。
shopt -s nullglob
scenes=("$RUNTIME_ROOT"/tests/e2e/*_test.go)
if [ "${#scenes[@]}" -eq 0 ]; then
  echo "无 e2e 场景：tests/e2e 尚无用例（D07 独立仿真器就绪后落地），按验收要求明确失败" >&2
  exit 1
fi

# 场景存在时运行 e2e 测试。
go test -count=1 ./tests/e2e/...
echo "e2e 测试通过"
