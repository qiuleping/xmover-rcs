#!/usr/bin/env bash
# A23 只读子集：截图与断言一键入口。
#
# 做三件事：
#   1) 从 git 取指定提交的控制台静态站点（默认 PR #35 head 87bc435，不动工作区 HEAD）；
#   2) 调 a23-shots.mjs 跑七卡 + 三态 + 四特例 + 深链断言并出图；
#   3) 打印断言汇总与每张图的 SHA-256（供 A23 证据归档）。
#
# 用法：
#   ./run-a23.sh                        # fixture 模式（无需 PG/core/api）
#   REF=87bc435 ./run-a23.sh --only=c1-ops-full,deep-link
#   ./run-a23.sh --mode=live --base=http://127.0.0.1:8080/console/ \
#       --site=site-b1b --token=ops-token --role=ops --expect=c1-ops-full
#
# 前置：node ≥ 18、playwright-core（默认探测 /home/trae/pw/node_modules）、Chromium。
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="${REPO:-$(cd "$HERE/.." && pwd)}"
REF="${REF:-87bc435}"
OUT="${OUT:-$HERE/out}"
PORT="${PORT:-0}"

ARGS=("$@")
MODE="fixture"
for a in "${ARGS[@]:-}"; do
  case "$a" in
    --mode=*) MODE="${a#--mode=}" ;;
    --out=*) OUT="${a#--out=}" ;;
  esac
done
mkdir -p "$OUT"

# ---------- 1) 取被测前端代码 ----------
CRED=""
if [[ "$MODE" == "fixture" ]]; then
  if ! git -C "$REPO" cat-file -e "$REF^{commit}" 2>/dev/null; then
    echo "本地缺少提交 $REF，尝试从 origin 取回…" >&2
    git -C "$REPO" fetch --depth=50 origin fix/b1b-console-gaps >/dev/null 2>&1 \
      || { echo "取回 $REF 失败：请先 git fetch origin fix/b1b-console-gaps" >&2; exit 2; }
  fi
  CRED="$(git -C "$REPO" rev-parse "$REF^{commit}")"
  # 被测前端导出到临时目录，避免在交付目录里复制一份仓库代码。
  CODE_DIR="${CODE_DIR:-/tmp/a23-code-${REF}}"
  STATIC="$CODE_DIR/rcs-runtime/web/console/static"
  rm -rf "$CODE_DIR"
  mkdir -p "$CODE_DIR"
  git -C "$REPO" archive "$REF" rcs-runtime/web/console | tar -x -C "$CODE_DIR"
  [[ -f "$STATIC/index.html" ]] || { echo "导出的静态站点缺 index.html：$STATIC" >&2; exit 2; }
  echo "被测前端：$CRED（$STATIC）"
fi

# ---------- 2) 定位 Chromium ----------
if [[ -z "${CHROME_PATH:-}" ]]; then
  for cand in \
    "$HOME"/.cache/ms-playwright/chromium-*/chrome-linux/chrome \
    /usr/bin/chromium /usr/bin/chromium-browser /usr/bin/google-chrome; do
    if [[ -x "$cand" ]]; then CHROME_PATH="$cand"; break; fi
  done
fi
[[ -n "${CHROME_PATH:-}" && -x "$CHROME_PATH" ]] \
  || { echo "未找到可用的 Chromium，可用 CHROME_PATH=... 指定" >&2; exit 2; }
export CHROME_PATH

# ---------- 3) 跑断言 ----------
NODE_ARGS=(--out="$OUT" --rev="$CRED" --port="$PORT")
[[ "$MODE" == "fixture" ]] && NODE_ARGS+=(--root="$STATIC")
set +e
node "$HERE/a23-shots.mjs" "${NODE_ARGS[@]}" "${ARGS[@]}"
RC=$?
set -e

# ---------- 4) 证据清单 ----------
echo
echo "== 产物（$OUT）=="
if [[ -f "$OUT/manifest.json" ]]; then
  node -e '
    const fs=require("fs"),c=require("crypto"),p=process.argv[1];
    const m=JSON.parse(fs.readFileSync(p,"utf8"));
    const s=m.summary||{};
    console.log(`模式=${m.mode} 被测提交=${m.implRef||"-"} 断言=${s.total} 失败=${s.failed}`);
    for(const f of m.files||[]){
      const abs=require("path").join(require("path").dirname(p), f.name);
      const buf=fs.readFileSync(abs);
      console.log(`${String(buf.length).padStart(8)}  ${c.createHash("sha256").update(buf).digest("hex")}  ${f.name}`);
    }
  ' "$OUT/manifest.json"
else
  echo "未生成 manifest.json（脚本未跑完）" >&2
fi

exit "$RC"
