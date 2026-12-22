#!/usr/bin/env bash
# V1.1 交付校验断言：运营只读版环境 HA 必须关闭。
#
# 背景：V1.1 没有 WRITE_PAUSED 写入栅栏（见 rcs-architecture/20双机接管设计.md
# §8.2 U9，该项标注「V1.2 实现」）。当前 internal/core/outbox.go 只实现
# 「停写期可领取已提交事件」，调度工作者的三个写入入口没有 PAUSED 栅栏，
# 开启 HA 后停写期仍可能继续写入。因此 V1.1 用「HA 必须关闭」规避该缺口，
# 本脚本即交付前的环境断言。
#
# 判定与 cmd/rcs-core 的 buildHAGuard 一致：
#   - RCS_HA_GATE_DIR、RCS_INGRESS_APPROVED 任一非空即隐式开启门禁；
#   - RCS_HA_MODE 非空且不等于 off 即开启（active/standby 都属于 HA 模式）；
#   - RCS_HA_ENABLED 取值 1/true/yes/on 显式开启，其它非空值显式关闭；
#   - RCS_HA_ENABLED 显式关闭只覆盖推断结果；残留的 RCS_HA_MODE/RCS_HA_GATE_DIR/
#     RCS_INGRESS_APPROVED 仍判未关闭（少一个变量就会重新推回开启）。
#
# 用法：
#   bash scripts/check-v11-ha-disabled.sh
#     校验当前进程环境（rcs-core 等服务所在单元的 Environment/EnvironmentFile
#     已由 systemd 注入时可直接在交付检查步骤执行）。
#   bash scripts/check-v11-ha-disabled.sh /etc/rcs/app.env [更多 env 文件...]
#     校验一个或多个 KEY=VALUE 环境文件，支持注释与 export 前缀。
#
# 退出码：0 已关闭；1 HA 未关闭；2 用法或读取错误。
set -euo pipefail

usage() {
  sed -n '2,24p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

case "${1:-}" in
  -h|--help)
    usage
    exit 0
    ;;
esac

declare -A HA_ENV=()

# trim 去掉首尾空白，供解析 KEY=VALUE 使用。
trim() {
  local s="$1"
  s="${s#"${s%%[![:space:]]*}"}"
  s="${s%"${s##*[![:space:]]}"}"
  printf '%s' "$s"
}

if [ "$#" -gt 0 ]; then
  SOURCE="环境文件: $*"
  for file in "$@"; do
    if [ ! -r "$file" ]; then
      echo "V1.1 交付校验失败：环境文件不可读 $file" >&2
      exit 2
    fi
    while IFS= read -r line || [ -n "$line" ]; do
      line="$(trim "$line")"
      case "$line" in
        ''|'#'*) continue ;;
      esac
      line="${line#export }"
      key="$(trim "${line%%=*}")"
      [ "$key" = "$line" ] && continue
      case "$key" in
        RCS_HA_*|RCS_INGRESS_APPROVED) ;;
        *) continue ;;
      esac
      value="$(trim "${line#*=}")"
      case "$value" in
        \"*\") value="${value#\"}"; value="${value%\"}" ;;
        \'*\') value="${value#\'}"; value="${value%\'}" ;;
        *) value="$(printf '%s' "$value" | sed 's/[[:space:]]#.*$//')" ;;
      esac
      HA_ENV["$key"]="$value"
    done <"$file"
  done
else
  SOURCE="当前进程环境"
  while IFS= read -r key; do
    case "$key" in
      RCS_HA_*|RCS_INGRESS_APPROVED) HA_ENV["$key"]="${!key}" ;;
    esac
  done < <(compgen -e)
fi

enabled="$(trim "${HA_ENV[RCS_HA_ENABLED]:-}")"
mode="$(trim "${HA_ENV[RCS_HA_MODE]:-}")"
gate_dir="$(trim "${HA_ENV[RCS_HA_GATE_DIR]:-}")"
ingress="$(trim "${HA_ENV[RCS_INGRESS_APPROVED]:-}")"
lower() { printf '%s' "$1" | tr '[:upper:]' '[:lower:]'; }

reasons=()
# RCS_HA_ENABLED 显式关闭只覆盖推断结果，不清理残留变量：残留由下面三项分别判失败。
case "$(lower "$enabled")" in
  1|true|yes|on) reasons+=("RCS_HA_ENABLED=$enabled（显式开启 HA 门禁）") ;;
esac
if [ -n "$mode" ] && [ "$(lower "$mode")" != "off" ]; then
  reasons+=("RCS_HA_MODE=$mode（active/standby 都是 HA 模式，只有 off 才是关闭）")
fi
if [ -n "$gate_dir" ]; then
  reasons+=("RCS_HA_GATE_DIR=$gate_dir（配置门禁目录即隐式开启 HA）")
fi
if [ -n "$ingress" ]; then
  reasons+=("RCS_INGRESS_APPROVED=$ingress（配置入口授权文件即隐式开启 HA）")
fi

if [ "${#reasons[@]}" -eq 0 ]; then
  echo "V1.1 交付校验通过：环境 HA 已关闭（$SOURCE）"
  echo "  已确认：RCS_HA_ENABLED/RCS_HA_MODE/RCS_HA_GATE_DIR/RCS_INGRESS_APPROVED 均未开启"
  exit 0
fi

{
  echo "V1.1 交付校验失败：环境 HA 未关闭（V1.1 只读版要求 HA 必须关闭）"
  echo "  来源：$SOURCE"
  echo "  原因：V1.1 未实现 WRITE_PAUSED 写入栅栏（20 双机接管设计 §8.2 U9 标注「V1.2 实现」），"
  echo "        HA 开启后停写期仍可能写入，故 V1.1 环境要求 HA 关闭。"
  echo "  检测到："
  for reason in "${reasons[@]}"; do
    echo "    - $reason"
  done
  echo "  处置：删除上述变量；或显式设 RCS_HA_ENABLED=off，并移除 RCS_HA_MODE/RCS_HA_GATE_DIR/RCS_INGRESS_APPROVED，"
  echo "        重启后确认 rcs-core 日志为 \"ha gate disabled: standalone mode\"。"
} >&2
exit 1
