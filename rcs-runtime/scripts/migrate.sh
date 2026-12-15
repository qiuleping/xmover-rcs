#!/usr/bin/env bash
# 迁移入口：把 rcs-runtime/migrations 下的 SQL 按文件名顺序应用到开发 PostgreSQL。
#
# D02 提供入口，D03 起随数据迁移落地真实 SQL。应用启动只校验数据库版本，
# 迁移由本脚本作为独立发布步骤执行（10软件开发方案 §5）。
set -euo pipefail

RUNTIME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
COMPOSE_FILE="$RUNTIME_ROOT/deploy/compose.dev.yaml"
MIGRATIONS_DIR="$RUNTIME_ROOT/migrations"

# 先确保依赖服务健康（compose v2 的 --wait 等待全部健康检查通过）。
docker compose -f "$COMPOSE_FILE" up -d --wait postgres

# 无迁移文件时明确提示，不算失败。
shopt -s nullglob
files=("$MIGRATIONS_DIR"/*.sql)
if [ "${#files[@]}" -eq 0 ]; then
  echo "暂无迁移文件：D03 数据迁移落地后使用本入口"
  exit 0
fi

# 按文件名顺序逐个应用，任一失败即中断（ON_ERROR_STOP=1 保证事务内全部生效或全不回）。
for f in "${files[@]}"; do
  echo "应用迁移: $(basename "$f")"
  docker compose -f "$COMPOSE_FILE" exec -T postgres \
    psql -U rcs -d rcs -v ON_ERROR_STOP=1 -f - < "$f"
done
echo "迁移完成"
