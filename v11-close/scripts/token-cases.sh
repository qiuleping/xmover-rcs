#!/usr/bin/env bash
# /ops/status 令牌口径取证：逐用例发起真实请求并落盘请求/响应原文。
# 口径结论（与 internal/api/ops.go authorizeOps、config.go parseAdminTokens 对齐）：
#   /ops/* 只认 RCS_API_ADMIN_TOKENS（Bearer <token>，token→siteId 一对一），
#   不接受控制台令牌（RCS_API_CONSOLE_TOKENS）与策略令牌；
#   无令牌/未登记令牌 = 401 UNAUTHORIZED；令牌站点与路径站点不一致 = 403 SITE_ACCESS_DENIED；
#   每次拒绝都写审计（recordDeniedAudit），成功读取不写审计。
set -uo pipefail
RUN=${RUN:-/tmp/v11run}
OUT=$RUN/evidence/token
B=http://127.0.0.1:18100
mkdir -p "$OUT"
: > "$OUT/cases.txt"

run() { # $1=编号 $2=说明 $3=Authorization 头（空=不带） $4=路径 $5=期望码
  local id=$1 desc=$2 auth=$3 path=$4 want=$5
  local hdr=()
  [ -n "$auth" ] && hdr=(-H "Authorization: $auth")
  local code; code=$(curl -s --noproxy '*' -o "$OUT/$id.body.json" -D "$OUT/$id.headers.txt" -w "%{http_code}" "${hdr[@]}" "$B$path")
  local rid; rid=$(grep -i '^x-request-id:' "$OUT/$id.headers.txt" | tr -d '\r' | awk '{print $2}')
  local verdict; [ "$code" = "$want" ] && verdict=PASS || verdict=FAIL
  {
    echo "case=$id"
    echo "desc=$desc"
    echo "request=GET $path"
    echo "authorization=${auth:-<none>}"
    echo "expected_status=$want"
    echo "actual_status=$code"
    echo "request_id=${rid:-}"
    echo "body=$(cat "$OUT/$id.body.json")"
    echo "verdict=$verdict"
    echo "---"
  } >> "$OUT/cases.txt"
  echo "$verdict $id ($code, 期望 $want) $desc"
}

run ops-01 "运维只读令牌（RCS_API_ADMIN_TOKENS，站点 v11-site）" "Bearer admin-ops-token" "/api/v1/sites/v11-site/ops/status" 200
run ops-02 "控制台令牌用于 /ops/*（应拒绝：两套令牌分离）" "Bearer tok-ops" "/api/v1/sites/v11-site/ops/status" 401
run ops-03 "未登记令牌" "Bearer not-registered-token" "/api/v1/sites/v11-site/ops/status" 401
run ops-04 "无 Authorization 头" "" "/api/v1/sites/v11-site/ops/status" 401
run ops-05 "令牌站点与路径站点不一致" "Bearer admin-ops-token" "/api/v1/sites/other-site/ops/status" 403
run ops-06 "非 Bearer 方案（Basic）" "Basic YWRtaW46YWRtaW4=" "/api/v1/sites/v11-site/ops/status" 401
run ops-07 "控制台只读路由用控制台令牌（对照，应 200）" "Bearer tok-ops" "/api/v1/sites/v11-site/console/tasks" 200
run ops-08 "控制台只读路由用运维令牌（应 401：反向也不通）" "Bearer admin-ops-token" "/api/v1/sites/v11-site/console/tasks" 401
run ops-09 "越权站点访问控制台路由（路径站点不符）" "Bearer tok-ops" "/api/v1/sites/other-site/console/tasks" 403
run ops-10 "无授权行的主体（控制台令牌登记但 grant 缺失）" "Bearer tok-nogrant" "/api/v1/sites/v11-site/console/tasks" 403

echo "== /ops/status 令牌口径用例汇总" 
grep -c '^verdict=PASS' "$OUT/cases.txt" | xargs echo "PASS 数:"
grep '^verdict=FAIL' "$OUT/cases.txt" || echo "无 FAIL"
