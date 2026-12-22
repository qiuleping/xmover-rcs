#!/usr/bin/env bash
# 端到端测试门禁与执行入口。
#
# D02 落地脚本行为：依赖不健康或无 e2e 场景时明确失败；退出时回收本次启动的容器，
# RCS_DEV_KEEP=1 可保留本地调试。e2e 场景依赖独立仿真器（D07）与仿真地图。
set -euo pipefail

RUNTIME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
COMPOSE_FILE="$RUNTIME_ROOT/deploy/compose.dev.yaml"
# PostgreSQL 版本口径断言：e2e 用库与集成共用开发编排，必须与部署基线 17.12 一致。
# 镜像标签漂移时明确失败，避免在别的版本上跑出「通过」而掩盖版本差异。
PG_IMAGE="$(sed -n 's/^[[:space:]]*image:[[:space:]]*\(postgres:[^[:space:]]*\).*/\1/p' "$COMPOSE_FILE" | head -1)"
case "$PG_IMAGE" in
  postgres:17.12*) echo "PostgreSQL 基线: $PG_IMAGE" ;;
  *)
    echo "开发编排 PostgreSQL 镜像为 ${PG_IMAGE:-未找到}，与部署基线 17.12 不一致" >&2
    exit 1
    ;;
esac
# 日志落固定路径并保留：CI 失败时上传 artifact，避免偶发问题无原始输出可查。
TEST_LOG="$RUNTIME_ROOT/test-artifacts/e2e.log"
mkdir -p "$(dirname "$TEST_LOG")"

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

# 场景存在时运行 e2e 测试；数据库连接缺省指向开发编排，六服务闭环用例依赖该变量
# （test-e2e.sh 与 test-integration.sh 各自注入，不依赖上一步环境残留）。
export RCS_TEST_PG_URL="${RCS_TEST_PG_URL:-postgres://rcs:rcs-dev-secret@127.0.0.1:15432/rcs}"
# 必需用例被跳过时门禁明确失败。
set +e
# 显式放宽包级超时：e2e 要多进程起停，默认 10m 在慢机器上会中途杀死进程并把
# 当时正在运行的用例误报为失败。
go test -count=1 -v -timeout 30m ./tests/e2e/... 2>&1 | tee "$TEST_LOG"
status=${PIPESTATUS[0]}
set -e
if [ "$status" -ne 0 ]; then
  exit "$status"
fi
if grep -q -- '--- SKIP' "$TEST_LOG"; then
  echo "存在被跳过的必需 e2e 用例，e2e 门禁失败：" >&2
  grep -- '--- SKIP' "$TEST_LOG" >&2
  exit 1
fi
echo "e2e 测试通过（0 跳过）"
