#!/usr/bin/env bash
# 生成脚本：从 rcs-architecture/proto 契约目录生成 Go/gRPC 代码与描述符集。
#
# D01 契约生成。生成代码落在 rcs-runtime/internal/gen/rcsv1，属单向生成产物，禁止手改。
# 生成结果由 scripts/check-generated.sh 校验可复现性。
# 契约文件通过 go_package 注册生成目录，本脚本用 module 前缀剥离得到 internal/gen/rcsv1 布局。
set -euo pipefail

# 锁定工具版本：与 D01 记录保持一致，版本不符时生成失败而非生成差异代码。
PROTOC_GEN_GO_VERSION="v1.34.2"
PROTOC_GEN_GO_GRPC_VERSION="1.6.1"
MODULE="rcs.local/runtime"

RUNTIME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PROTO_ROOT="$(cd "$RUNTIME_ROOT/../rcs-architecture/proto" && pwd)"
# GEN_OUT_ROOT 可由 check-generated.sh 覆盖为临时目录，用于可复现性对比。
GEN_OUT_ROOT="${GEN_OUT_ROOT:-$RUNTIME_ROOT}"

# 解析 protoc：优先使用环境变量 PROTOC，其次用户工具目录，最后 PATH。
PROTOC="${PROTOC:-}"
if [ -z "$PROTOC" ]; then
  if [ -x "$HOME/tools/protoc-25.1/bin/protoc" ]; then
    PROTOC="$HOME/tools/protoc-25.1/bin/protoc"
  else
    PROTOC="$(command -v protoc || true)"
  fi
fi
[ -n "$PROTOC" ] || { echo "未找到 protoc 25.1，请设置 PROTOC 或安装到 \$HOME/tools/protoc-25.1" >&2; exit 1; }
for tool in protoc-gen-go protoc-gen-go-grpc; do
  command -v "$tool" >/dev/null 2>&1 || { echo "未找到 $tool，请先安装 $PROTOC_GEN_GO_VERSION / $PROTOC_GEN_GO_GRPC_VERSION" >&2; exit 1; }
done

# 校验工具版本与锁定基线一致，避免用错版本生成不可比对的代码。
proto_ver="$("$PROTOC" --version 2>/dev/null | awk '{print $2}')"
case "$proto_ver" in
  25.*) ;;
  *) echo "protoc 版本 $proto_ver 与锁定基线 25.1 不符" >&2; exit 1 ;;
esac
"$(command -v protoc-gen-go)" --version 2>/dev/null | grep -q "v1.34.2" \
  || { echo "protoc-gen-go 版本与锁定基线 v1.34.2 不符" >&2; exit 1; }
"$(command -v protoc-gen-go-grpc)" --version 2>/dev/null | grep -q "1.6.1" \
  || { echo "protoc-gen-go-grpc 版本与锁定基线 1.6.1 不符" >&2; exit 1; }

# 生成 Go 消息代码与 gRPC 服务代码。module 剥离 go_package 前缀后输出到 internal/gen/rcsv1。
"$PROTOC" -I "$PROTO_ROOT" \
  --go_out="$GEN_OUT_ROOT" \
  --go_opt=module="$MODULE" \
  --go-grpc_out="$GEN_OUT_ROOT" \
  --go-grpc_opt=module="$MODULE" \
  rcs/v1/common.proto \
  rcs/v1/core.proto \
  rcs/v1/device.proto \
  rcs/v1/release.proto \
  rcs/v1/workflow.proto \
  rcs/v1/console.proto

# 生成描述符集作为契约基线，check-generated.sh 用同一产物校验可复现性。
mkdir -p "$GEN_OUT_ROOT/scripts"
"$PROTOC" -I "$PROTO_ROOT" --include_imports \
  --descriptor_set_out="$GEN_OUT_ROOT/scripts/rcs-v1.pb" \
  rcs/v1/common.proto \
  rcs/v1/core.proto \
  rcs/v1/device.proto \
  rcs/v1/release.proto \
  rcs/v1/workflow.proto \
  rcs/v1/console.proto

echo "proto 生成完成: $GEN_OUT_ROOT/internal/gen/rcsv1"
