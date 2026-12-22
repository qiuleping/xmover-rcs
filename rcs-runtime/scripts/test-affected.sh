#!/usr/bin/env bash
# 受影响包单测入口：按分支改动推断受影响 Go 包，只跑这些包的单测。
#
# 用途与边界：给本地快速反馈（PR 快层同口径的单测子集）用，不替代 CI。
#   - 只覆盖不需要外部依赖的单元/契约测试（./internal/... 与 ./tests/contract/...）；
#     集成、e2e、HA 故障注入属全量层，脚本不负责调度。
#   - 只做「删减」不做「扩围」：推断不确定时一律退回全量单测，宁可多跑不可漏跑。
#
# 映射规则（先按表判定，命不中即退回全量）：
#   1. 共享路径——改动即影响全仓，直接全量：
#        go.mod、go.sum
#        internal/gen/**        生成代码，被各域共同引用
#        internal/store/**      数据库适配层与存储，被核心/地图/API 共同引用
#        internal/platform/**   进程公共设施（配置、地址打印、日志）
#        cmd/**                 进程入口不在快层单测范围内
#        scripts/**、deploy/**、migrations/**   构建与部署侧输入
#        tests/integration/**、tests/e2e/**、tests/ha/**  全量层用例
#        rcs-runtime 之外的路径（设计文档、Proto 契约、.github/** 等）
#   2. internal/<a>/<b>/...   归属最近的 Go 包目录（如 internal/core 下的文件归
#      internal/core；internal/core/policy 归 internal/core/policy；
#      internal/core/testdata/** 归最近的上级包 internal/core）。
#   3. tests/contract/**      归 ./tests/contract。
#   4. 改动文件在 Go 包目录之外、或一个可归属包都没推断出来：退回全量单测。
#
# 推断出直接受影响包后，再按 go list 的 import 表做反向依赖闭包：被改包的上游包
# （例如改了 internal/core/policy，引用它的 internal/core 与 schedbench）一并纳入。
#
# 用法（依赖前端产物：internal/api 经 go:embed 引入 dist，未构建时脚本明确失败）：
#   bash scripts/build-web.sh                # 首次或 dist 缺失时先构建
#   bash scripts/test-affected.sh            # 对比 origin/master...HEAD，跑受影响包
#   bash scripts/test-affected.sh --list     # 只打印推断结果与命令，不执行
#   RCS_AFFECTED_BASE=origin/dev bash scripts/test-affected.sh   # 指定对比基线
set -euo pipefail

RUNTIME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BASE_REF="${RCS_AFFECTED_BASE:-origin/master}"
MODULE="rcs.local/runtime"
# 快层单测范围：与 CI 快层保持同一口径，避免本地与门禁跑的不是同一批包。
TEST_SCOPE=(./internal/... ./tests/contract/...)

LIST_ONLY=0
case "${1:-}" in
  --list) LIST_ONLY=1 ;;
  "") ;;
  *) echo "未知参数: $1（支持 --list）" >&2; exit 2 ;;
esac

cd "$RUNTIME_ROOT"

# internal/api 经 go:embed 引入前端产物，缺 dist 时 go list 直接失败；
# 这里先给出可执行的处置提示，避免把编译错误误读成改动推断问题。
if [ ! -f web/map-editor/dist/index.html ]; then
  echo "缺少前端产物 web/map-editor/dist/index.html（go:embed 依赖它）；请先运行 bash scripts/build-web.sh" >&2
  exit 1
fi

# 全量单测：推断失败或改动落在共享路径时的唯一出口。
run_full() {
  echo "退回全量单测：$1"
  echo "go test ${TEST_SCOPE[*]}"
  if [ "$LIST_ONLY" -eq 1 ]; then
    return 0
  fi
  go test "${TEST_SCOPE[@]}"
}

# 基线不可用（浅克隆、未 fetch、游离 HEAD）时无法推断，按全量处理。
if ! git rev-parse --git-dir >/dev/null 2>&1; then
  run_full "当前目录不是 Git 仓库，无法推断改动"
  exit 0
fi
if ! git rev-parse --verify --quiet "$BASE_REF" >/dev/null; then
  run_full "基线 $BASE_REF 不存在（请先 git fetch origin master 或设置 RCS_AFFECTED_BASE）"
  exit 0
fi
if [ "$(git rev-parse "$BASE_REF")" = "$(git rev-parse HEAD)" ]; then
  run_full "HEAD 与 $BASE_REF 相同，没有可推断的提交差异"
  exit 0
fi

# 改动文件按「运行目录相对路径」归一化：Git 根在仓库上级，Go 工程在 rcs-runtime。
REPO_ROOT="$(git rev-parse --show-toplevel)"
RUNTIME_REL="$(realpath --relative-to="$REPO_ROOT" "$RUNTIME_ROOT")"
# core.quotepath=false：中文文件名原样输出，否则 Git 会转义成 "\344..." 导致路径判定失效。
# 不带路径过滤：工作目录在 rcs-runtime，而设计文档与 Proto 契约位于仓库上级，需一并看到。
CHANGED="$(git -c core.quotepath=false diff --name-only "$BASE_REF...HEAD" || true)"

if [ -z "$CHANGED" ]; then
  run_full "与 $BASE_REF 相比没有文件改动"
  exit 0
fi

SHARED_REASONS=()
CANDIDATES=()
FILES=()
while IFS= read -r path; do
  [ -n "$path" ] || continue
  case "$path" in
    "$RUNTIME_REL"/*) f="${path#"$RUNTIME_REL"/}" ;;
    *)
      # 工程外改动（设计文档、Proto 契约、仓库级配置）全部按共享处理。
      FILES+=("$path")
      SHARED_REASONS+=("$path 不在 rcs-runtime 工程内")
      continue
      ;;
  esac
  FILES+=("$f")
  case "$f" in
    go.mod|go.sum)                   SHARED_REASONS+=("$f 变更 module 依赖，全仓重编") ;;
    internal/gen/*)                  SHARED_REASONS+=("$f 属生成契约代码，被各域共同引用") ;;
    internal/store/*)                SHARED_REASONS+=("$f 属存储与适配层，被核心/地图/API 共同引用") ;;
    internal/platform/*)             SHARED_REASONS+=("$f 属进程公共设施，被各进程共同引用") ;;
    cmd/*)                           SHARED_REASONS+=("$f 属进程入口，不在快层单测范围") ;;
    scripts/*|deploy/*|migrations/*) SHARED_REASONS+=("$f 属构建/部署/迁移输入") ;;
    tests/integration/*|tests/e2e/*|tests/ha/*)
                                     SHARED_REASONS+=("$f 属全量层用例，单测口径无法覆盖") ;;
    internal/*|tests/contract/*)     CANDIDATES+=("$f") ;;
    *)                               SHARED_REASONS+=("$f 不在快层单测路径内") ;;
  esac
done <<< "$CHANGED"

if [ "${#SHARED_REASONS[@]}" -gt 0 ]; then
  echo "命中共享路径（${#SHARED_REASONS[@]} 个）："
  printf '  - %s\n' "${SHARED_REASONS[@]}"
  run_full "改动落在共享路径"
  exit 0
fi

# 包目录表：import path 去掉 module 前缀即目录，用于把文件路径归到最近的 Go 包。
PKG_TABLE="$(go list -f '{{.ImportPath}}' "${TEST_SCOPE[@]}" | sed "s|^$MODULE/||" | LC_ALL=C sort)"
DIRECT=()
for f in "${CANDIDATES[@]}"; do
  dir="$(dirname "$f")"
  match=""
  while IFS= read -r pkgdir; do
    [ -n "$pkgdir" ] || continue
    if [ "$dir" = "$pkgdir" ] || [[ "$dir" == "$pkgdir"/* ]]; then
      # 取最长（最贴近文件）的包目录，跨过排序中较短的上级候选。
      if [ -z "$match" ] || [ "${#pkgdir}" -gt "${#match}" ]; then
        match="$pkgdir"
      fi
    fi
  done <<< "$PKG_TABLE"
  if [ -n "$match" ]; then
    DIRECT+=("$match")
  else
    echo "未归属到 Go 包：$f"
  fi
done

if [ "${#DIRECT[@]}" -eq 0 ]; then
  run_full "改动文件没有归属到任何 Go 包"
  exit 0
fi

# 去重后转 import path。
mapfile -t DIRECT < <(printf '%s\n' "${DIRECT[@]}" | LC_ALL=C sort -u)
DIRECT_IMPORTS=()
for d in "${DIRECT[@]}"; do
  DIRECT_IMPORTS+=("$MODULE/$d")
done

# 反向依赖闭包：被改包的上游包只要有 import 关系就一并纳入，避免漏跑受影响包。
IMPORT_GRAPH="$(mktemp)"
trap 'rm -f "$IMPORT_GRAPH"' EXIT
go list -f '{{.ImportPath}}|{{join .Imports " "}}' "${TEST_SCOPE[@]}" > "$IMPORT_GRAPH"

mapfile -t AFFECTED < <(awk -F'|' -v direct="${DIRECT_IMPORTS[*]}" '
  BEGIN {
    n = split(direct, d, " ")
    for (i = 1; i <= n; i++) if (d[i] != "") aff[d[i]] = 1
  }
  { pkg[NR] = $1; imports[NR] = $2 }
  END {
    # 迭代到不动点：某一轮新增上游包后，它的上游也要在下一轮补进来。
    do {
      added = 0
      for (r = 1; r <= NR; r++) {
        if (pkg[r] in aff) continue
        m = split(imports[r], imps, " ")
        for (i = 1; i <= m; i++) {
          if (imps[i] in aff) { aff[pkg[r]] = 1; added++; break }
        }
      }
    } while (added > 0)
    for (p in aff) print p
  }' "$IMPORT_GRAPH" | LC_ALL=C sort)

echo "改动文件 ${#FILES[@]} 个，直接归属包 ${#DIRECT[@]} 个，含反向依赖共 ${#AFFECTED[@]} 个："
printf '  - %s\n' "${AFFECTED[@]}"

if [ "$LIST_ONLY" -eq 1 ]; then
  echo "go test ${AFFECTED[*]}"
  exit 0
fi
go test "${AFFECTED[@]}"
