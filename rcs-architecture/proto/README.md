# RCS v1 Protobuf 契约

根导入目录为本目录，协议包名为 `rcs.v1`。运行时行为、访问权限和错误映射见 [服务间接口契约](../08服务间接口契约.md)。

| 文件 | 服务及作用 |
| --- | --- |
| [common.proto](rcs/v1/common.proto) | 请求上下文、业务身份、错误详情、发布版本和公共测量类型 |
| [core.proto](rcs/v1/core.proto) | `rcs-core` 的任务、设备事件、回传租约和版本激活接口 |
| [device.proto](rcs/v1/device.proto) | `rcs-vda5050` 与 `rcs-periph` 的命令、执行查询、设备状态和诊断遥测契约 |
| [release.proto](rcs/v1/release.proto) | `rcs-map` 的地图草稿、发布和制品读取接口及核心激活消息 |
| [workflow.proto](rcs/v1/workflow.proto) | `rcs-lua` 的脚本加载、检查点和下一步意图接口 |
| [console.proto](rcs/v1/console.proto) | `ConsoleOps` 控制台处置：回传重投、证据查询与导出、派发门禁人工复核（22 契约 Q9–Q12） |

`rcs-api` 对 WMS 和管理界面提供 HTTPS 接口，作为这些 gRPC 服务的客户端。Proto 字段与 JSON 键统一使用 lowerCamelCase，例如 `siteId`、`taskId`。内部消息格式由 Proto 文件定义，HTTP 路径和回调语义由接口契约定义。

## 编译校验

在 `rcs-architecture/proto` 目录运行以下命令验证契约可编译。使用可解析 `google/protobuf` 标准类型的 `protoc`；若安装包需要显式配置标准库导入目录，添加安装包的 `include` 路径。

```powershell
protoc -I . --include_imports --descriptor_set_out=rcs-v1.pb rcs/v1/common.proto rcs/v1/core.proto rcs/v1/device.proto rcs/v1/release.proto rcs/v1/workflow.proto rcs/v1/console.proto
```

六个文件已注册 `option go_package = "rcs.local/runtime/internal/gen/rcsv1"`（仅生成指令，不影响线格式）。生成 Go 桩由 [generate-proto.sh](../../rcs-runtime/scripts/generate-proto.sh) 按该路径剥离 `module` 前缀后落到 `rcs-runtime/internal/gen/rcsv1`，可复现性由 [check-generated.sh](../../rcs-runtime/scripts/check-generated.sh) 校验。生成文件和描述符作为构建产物管理。 [Go Protobuf 代码生成](https://protobuf.dev/reference/go/go-generated/#package)
