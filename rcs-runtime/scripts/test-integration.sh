#!/usr/bin/env bash
# 集成测试门禁与执行入口。
#
# D02 落地脚本行为：必需依赖不健康或无集成场景时明确失败（exit 1 并报告原因），
# 而不是静默通过；退出时回收本次启动的容器，RCS_DEV_KEEP=1 可保留本地调试。
set -euo pipefail

RUNTIME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
COMPOSE_FILE="$RUNTIME_ROOT/deploy/compose.dev.yaml"
# PostgreSQL 版本口径断言：集成用库以 deploy/compose.dev.yaml 为唯一来源，且必须与部署
# 基线 17.12 一致。镜像标签漂移时明确失败，避免在别的版本上跑出「通过」而掩盖版本差异。
PG_IMAGE="$(sed -n 's/^[[:space:]]*image:[[:space:]]*\(postgres:[^[:space:]]*\).*/\1/p' "$COMPOSE_FILE" | head -1)"
case "$PG_IMAGE" in
  postgres:17.12*) echo "PostgreSQL 基线: $PG_IMAGE" ;;
  *)
    echo "开发编排 PostgreSQL 镜像为 ${PG_IMAGE:-未找到}，与部署基线 17.12 不一致" >&2
    exit 1
    ;;
esac
# 日志落固定路径并保留：CI 失败时上传 artifact，避免偶发问题无原始输出可查。
TEST_LOG="$RUNTIME_ROOT/test-artifacts/integration.log"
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
# 逐条输出并保留日志：必需用例被跳过（例如缺少数据库环境）时门禁必须明确失败。
set +e
# 显式放宽包级超时：默认 10m 会在慢机器上于中途杀死进程，并把当时正在运行的
# 用例误报为失败（非该用例缺陷），签名极难辨认。
go test -count=1 -v -timeout 30m ./tests/integration/... 2>&1 | tee "$TEST_LOG"
status=${PIPESTATUS[0]}
set -e
if [ "$status" -ne 0 ]; then
  exit "$status"
fi
if grep -q -- '--- SKIP' "$TEST_LOG"; then
  echo "存在被跳过的必需集成用例，集成门禁失败：" >&2
  grep -- '--- SKIP' "$TEST_LOG" >&2
  exit 1
fi
echo "集成测试通过（0 跳过）"
