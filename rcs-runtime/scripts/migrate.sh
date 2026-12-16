#!/usr/bin/env bash
# 迁移入口：以独立发布步骤应用执行域（core）与制品域（map）的数据库迁移。
#
# D03 落地。迁移由 cmd/migrate 在单个事务中执行并记录版本，任一迁移失败整体回滚。
# 依赖服务不健康时明确失败。用法：./scripts/migrate.sh [core|map]（缺省同时执行两域）。
set -euo pipefail

RUNTIME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
COMPOSE_FILE="$RUNTIME_ROOT/deploy/compose.dev.yaml"
# 连接串缺省指向开发编排的 PostgreSQL（隔离端口 15432），可被 RCS_PG_URL 覆盖。
PG_URL="${RCS_PG_URL:-postgres://rcs:rcs-dev-secret@127.0.0.1:15432/rcs}"

# 先确保依赖服务健康（compose v2 的 --wait 等待健康检查通过）。
docker compose -f "$COMPOSE_FILE" up -d --wait postgres

# 应用指定域（缺省 core 与 map 全量执行）。从模块根运行，迁移目录按 cwd 解析。
cd "$RUNTIME_ROOT"
for domain in "${@:-core map}"; do
  echo "== 迁移域: $domain =="
  RCS_PG_URL="$PG_URL" go run ./cmd/migrate -domain "$domain"
done
echo "迁移完成"
