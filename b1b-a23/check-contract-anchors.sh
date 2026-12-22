#!/usr/bin/env bash
# 契约取数锚点校验（DEV-5 / DEV-6 复检）。
#
# 教训：本仓库工作区 HEAD 是 trae/* 分支，其 `rcs-runtime/doc/22-1...md` 是 478 行的旧版本，
# 直接 grep 工作区文件会得到「§9.2 不存在」「gates 不在契约里」的错误结论。
# 因此本脚本一律从 **提交对象** 取数（git show <ref>:<path>），并先校验文件身份。
#
# 用法：./check-contract-anchors.sh [ref]（缺省 bb806fe）
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/.." && pwd)"
REF="${1:-bb806fe}"
DOC="rcs-runtime/doc/22-1D22运营态势只读接口契约.md"
EXPECT_SHA="c70987500e637d625f70ca2091cb4d9143a2a4adbabe3c673826221fb66d47c9"
EXPECT_LINES="530"
EXPECT_BLOB_PREFIX="41b7fb43a3"

TMP="$(mktemp)"
trap 'rm -f "$TMP"' EXIT
git -C "$REPO" show "$REF:$DOC" > "$TMP"

pass=0
fail=0
chk() { # chk <说明> <实际> <期望>
  if [[ "$2" == "$3" ]]; then printf '[PASS] %s（%s）\n' "$1" "$2"; pass=$((pass+1))
  else printf '[FAIL] %s（实际=%s 期望=%s）\n' "$1" "$2" "$3"; fail=$((fail+1)); fi
}
chk_ge() {
  if [[ "$2" -ge "$3" ]]; then printf '[PASS] %s（命中 %s ≥ %s）\n' "$1" "$2" "$3"; pass=$((pass+1))
  else printf '[FAIL] %s（命中 %s < %s）\n' "$1" "$2" "$3"; fail=$((fail+1)); fi
}

echo "== 0. 文件身份（防止再取到旧版本） =="
echo "ref=$REF  path=$DOC"
chk "契约文件 SHA-256" "$(sha256sum "$TMP" | cut -d' ' -f1)" "$EXPECT_SHA"
chk "契约行数" "$(grep -c '' "$TMP")" "$EXPECT_LINES"
chk "blob 前缀" "$(git -C "$REPO" ls-tree "$REF" -- "$DOC" | awk '{print substr($3,1,10)}')" "$EXPECT_BLOB_PREFIX"

echo
echo "== 1. DEV-5：write 派生章节存在，且是 ## 9 下的三级标题 =="
# 锚点必须是 h3：`^### 9\.2`；用 `^## 9\.2` 会必然为 0，这是上一轮的错因。
chk_ge "h3 锚点 '^### 9\.2 写入态（\`write\`）派生'" "$(grep -cE '^### 9\.2 写入态（`write`）派生$' "$TMP")" 1
chk "h2 锚点 '^## 9\.2'（反例，应为 0）" "$(grep -cE '^## 9\.2' "$TMP")" "0"
L9=$(grep -nE '^## 9\. ' "$TMP" | cut -d: -f1)
L92=$(grep -nE '^### 9\.2 ' "$TMP" | cut -d: -f1)
if [[ -n "$L9" && -n "$L92" && "$L92" -gt "$L9" ]]; then
  printf '[PASS] 9.2 位于 ## 9 之后（## 9 在第 %s 行，### 9.2 在第 %s 行）\n' "$L9" "$L92"; pass=$((pass+1))
else
  printf '[FAIL] 9.2 未挂在 ## 9 下（L9=%s L92=%s）\n' "$L9" "$L92"; fail=$((fail+1))
fi
# §9.2 的 OPEN 行必须写明两条门禁同时批准，才能支撑 #36 的实现口径。
chk_ge "§9.2 OPEN 行含 ingress 与 dispatch 均批准" \
  "$(grep -cE 'gate=ingress.*gate=dispatch.*均为 `true`' "$TMP")" 1

echo
echo "== 2. DEV-6：gates 读失败写在整句里，不在 unavailableBlocks 枚举列 =="
chk_ge "整句锚点：只登记一次 blockErrors[block=gates]" \
  "$(grep -cE '只登记一次 `blockErrors\[block=gates\]`' "$TMP")" 1
chk_ge "同句声明不列入 unavailableBlocks" \
  "$(grep -cE '只登记一次 `blockErrors\[block=gates\]`.*不列入 `unavailableBlocks`' "$TMP")" 1
chk_ge "同句声明门禁照常完整下发并各带 error" \
  "$(grep -cE '照常完整下发.*各带 `error`' "$TMP")" 1
# 事实核对（不是缺陷）：unavailableBlocks 枚举串里确实没有 gates。
chk "unavailableBlocks 枚举串不含 gates（事实，非缺陷）" \
  "$(grep -oE 'unavailableBlocks` 块名 `[a-zA-Z/]+`' "$TMP" | grep -c 'gates')" "0"
chk_ge "unavailableBlocks 枚举串 = mode/epoch/epochDetail/lease/degradedGrant/reconciliation" \
  "$(grep -cE 'unavailableBlocks` 块名 `mode/epoch/epochDetail/lease/degradedGrant/reconciliation`' "$TMP")" 1

echo
echo "== 3. 附带取证：§9.2 的 UNKNOWN 口径含 gates[].error（与实现对照用） =="
chk_ge "UNKNOWN 行含 gates[].error 非空 或 blockErrors[].block=gates" \
  "$(grep -cE '`gates` 读失败（`gates\[\]\.error` 非空，或 `blockErrors\[\]\.block=gates`）' "$TMP")" 1

echo
echo "断言 $((pass+fail)) 条，失败 $fail 条"
[[ "$fail" -eq 0 ]] && echo "结论：PASS" || echo "结论：FAIL"
exit $((fail > 0))
