# RCS 应用工程

本工程对应 [D00 工程初始化](../rcs-architecture/11开发计划.md#1-工程任务和仿真环境)、[D01 契约生成与固定样例](../rcs-architecture/11开发计划.md#1-工程任务和仿真环境)、[D04 WMS 入口与报文映射](../rcs-architecture/11开发计划.md#1-工程任务和仿真环境)、[D05 核心任务状态机](../rcs-architecture/11开发计划.md#1-工程任务和仿真环境)、[D06 WMS 回传与投递](../rcs-architecture/11开发计划.md#1-工程任务和仿真环境)、[D07 独立仿真器](../rcs-architecture/11开发计划.md#1-工程任务和仿真环境)、[D08 地图草稿与布局接收](../rcs-architecture/11开发计划.md#1-工程任务和仿真环境)、[D09 版本发布、激活和回退](../rcs-architecture/11开发计划.md#1-工程任务和仿真环境)、[D10 Lua 工作流](../rcs-architecture/11开发计划.md#1-工程任务和仿真环境)、[D11 机器人适配](../rcs-architecture/11开发计划.md#1-工程任务和仿真环境)、[D12 外设、遥测与诊断](../rcs-architecture/11开发计划.md#1-工程任务和仿真环境) 与 [D13 发令与现场证据](../rcs-architecture/11开发计划.md#1-工程任务和仿真环境)。六个生产服务和独立仿真器均可独立构建。内部 gRPC 代码已由 [D01 契约生成](../rcs-architecture/proto/README.md) 生成到 `internal/gen/rcsv1`；`rcs-api` 承载 V2.13 五条任务路由与回传投递，`rcs-core` 实现任务/批次状态机、等待态控制、Outbox 领取确认、版本激活、Lua 检查点/步骤/命令意图提交与设备会话/许可/回执（发令与现场证据），`rcs-lua` 提供脚本加载与下一步意图求值，`rcs-vda5050` 提供 VDA 5050 2.1.0/3.0.1 机器人接入（订单/即时动作/地图准备/执行查询与状态能力归一化），`rcs-periph` 提供四类设施动作接入、遥测归集与诊断查询（配额隔离），`rcs-simulator` 提供固定种子、可重放故障注入的 WMS/车辆/设施仿真，`rcs-map` 提供布局接收、地图草稿与发布制品。

## 工程目录

| 构建目标 | 实现目录 | 职责 |
| --- | --- | --- |
| `./cmd/rcs-api` | `internal/api` | API 网关、WMS V2.13 适配和任务回传 |
| `./cmd/rcs-core` | `internal/core` | 任务与流程状态机、调度与发令、版本激活 |
| `./cmd/rcs-map` | `internal/maps` | 布局接收、地图草稿与修订比较更新、发布制品与激活提交 |
| `./cmd/rcs-periph` | `internal/periph` | 外设通信、遥测和诊断 |
| `./cmd/rcs-vda5050` | `internal/vda5050` | 机器人通信、任务执行和监控 |
| `./cmd/rcs-lua` | `internal/lua` | Lua 调度流程求值 |
| `./cmd/rcs-simulator` | `internal/simulator` | 固定种子 WMS 驱动/回调接收端、VDA 5050 2.1.0/3.0.1 车辆与门/电梯/滚筒线/充电桩模拟，可重放故障注入 |
| `./cmd/migrate` | `internal/store` | 数据库迁移发布步骤（适配层驱动配置，core/map 域分组，事务化执行） |

`internal/platform` 放共享启动逻辑，`internal/gen/rcsv1` 接收 D01 生成结果。`tests/contract`、`tests/integration`（真 PG + 嵌入式 MQTT）与 `tests/e2e`（进程级）已落地测试场景；`api/testdata`、`migrations`、`web/map-editor`、`deploy` 和 `scripts` 按 [软件开发方案](../rcs-architecture/10软件开发方案.md#2-工程结构与构建约定) 组织。**每个代码文件的功能与登记规则见 [代码描述](doc/00代码描述.md)**（新增代码文件必须在该文件登记，规则写入 rcs-development skill）。

## 构建与启动

本地开发和测试环境为本机 WSL（Ubuntu 18.04）。日常编码、构建、单元测试、集成测试和仿真测试均在该 WSL 发行版内进行。生产服务节点使用 Ubuntu Server 24.04。生产部署版本清单见 `scheduling-design/doc/03部署版本与目录清单.md`（该目录为本地派生文档，未纳入本仓库）。

Go 基线为 `1.27.5`。当前 Go module 路径为 `rcs.local/runtime`，待确定正式仓库地址后统一调整 `go.mod`、内部导入及 Proto 生成映射。 [Go 官方下载](https://go.dev/dl/)

在 WSL Ubuntu 18.04 的 Bash 终端进入 `rcs-runtime/` 后执行以下命令。

```bash
cat /etc/os-release
go version
go vet ./...
go test ./...
go build ./cmd/...
```

在同一 WSL 环境启动本地 API 服务。

```bash
RCS_SITE_ID=dev-site RCS_HTTP_ADDR=127.0.0.1:8080 go run ./cmd/rcs-api
```

同时运行多个进程时分别配置本地端口。使用 `127.0.0.1:0` 可由系统分配端口，实际地址见日志的 `address` 字段。配置缺失或端口绑定失败时，进程报告对应配置项并以非零状态退出。

另开终端访问 `http://127.0.0.1:8080/healthz` 和 `http://127.0.0.1:8080/readyz`。前者返回进程存活状态，后者返回当前健康监听的就绪状态。两处探针和日志均以 `service` 提供固定服务 ID，启动显示文字由日志字段 `displayName` 提供。D00 探针范围是本地进程，业务依赖检查随对应模块实现。前台运行时使用 Ctrl+C 停止，Linux 服务管理器可用 SIGTERM 通知退出。

## D02 开发依赖与测试入口

本地开发依赖（PostgreSQL、Redis、Mosquitto）由 [deploy/compose.dev.yaml](deploy/compose.dev.yaml) 编排，项目名 `rcs-dev`，与生产及本机已装服务隔离。

| 服务 | 镜像版本 | 宿主端口 | 说明 |
| --- | --- | --- | --- |
| PostgreSQL | `postgres:17.12-alpine` | `127.0.0.1:15432` | 用户 `rcs`，开发凭据 `rcs-dev-secret`，库 `rcs` |
| Redis | `redis:8.2-alpine` | `127.0.0.1:16379` | 关闭 RDB/AOF，数据可重建 |
| Mosquitto | `eclipse-mosquitto:2.0.20` | `127.0.0.1:11883` | 部署基线 2.1.4，Docker Hub 官方镜像仅到 2.0.20 |

```bash
docker compose -f deploy/compose.dev.yaml up -d --wait   # 启动并等待健康
docker compose -f deploy/compose.dev.yaml down            # 回收容器（卷保留）
./scripts/migrate.sh                                      # 迁移入口（D03 起落地 SQL）
./scripts/test-integration.sh                             # 集成门禁与执行（无场景时明确失败）
./scripts/test-e2e.sh                                     # e2e 门禁与执行（依赖 D07 仿真器）
bash ./scripts/test-affected.sh                           # 受影响包单测（本地快速反馈）
```

### CI 分层门禁（PR 快层 / master 合批全量）

Linux CI 定义见 [.github/workflows/ci.yml](../.github/workflows/ci.yml)（Q09 修复后位于仓库根，GitHub 仅识别仓库根工作流），按「谁需要多快反馈」分两层：

| 层 | 触发条件 | 检查内容 |
| --- | --- | --- |
| fast（PR 快层） | `pull_request`（open/synchronize/reopen/label） | `gofmt -l`、`go vet`、`go build ./cmd/...`、`scripts/check-generated.sh`、`go test $UNIT_TEST_PKGS`（即 `./internal/... ./tests/contract/...`） |
| full（集成 + e2e） | `push` 到 `master`、`schedule`（UTC 18:30 / 北京 02:30 夜间）、`workflow_dispatch`、PR 打上 `full-ci` 标签 | 快层全部检查 + `tests/ha` 故障注入 + `docker compose config` 编排校验 + 真实 PostgreSQL 集成 + 多进程 e2e（集成与 e2e 各只跑一次，单元步骤不再重复跑这两个包） |

PR 默认只付快层成本，集成与 e2e 合批到 master 之后（或夜间、或手动加 `full-ci` 标签）才跑；脚本仍以显式 `bash` 调用且 Git 记录可执行位，集成/e2e 脚本在依赖不健康、无场景或必需用例被跳过（`--- SKIP`）时明确失败。

### PostgreSQL 版本口径

集成、e2e 与开发编排统一为 **PostgreSQL 17.12**：镜像只在 [deploy/compose.dev.yaml](deploy/compose.dev.yaml) 定义（`postgres:17.12-alpine`），[scripts/test-integration.sh](scripts/test-integration.sh) 与 [scripts/test-e2e.sh](scripts/test-e2e.sh) 会读取该镜像标签并断言 `17.12`，标签漂移即失败，避免在别的版本上跑出「通过」。

环境限制（不作为测试逻辑改动依据）：没有 Docker 的沙箱/开发机在未设置 `RCS_TEST_PG_URL` 时由 `embedded-postgres` 起进程内实例，其默认版本是 **16.4**，与 17.12 存在小版本差异。该路径只为在无编排环境保持用例可执行，结论按「真 PG 17.12 由 CI 全量层与 `test-integration.sh` 覆盖，embedded 只作本地兜底」解读。

### 受影响包单测

`bash ./scripts/test-affected.sh` 按 `git diff --name-only origin/master...HEAD` 推断受影响 Go 包并只跑这些包的单测（`--list` 只打印推断结果）。映射规则：`internal/<pkg>/**` 归最近的 Go 包、`tests/contract/**` 归契约包，再按 import 表补反向依赖；`go.mod`/`go.sum`、`internal/gen/**`、`internal/store/**`、`internal/platform/**`、`cmd/**`、`scripts/**`、`deploy/**`、`migrations/**`、`tests/integration|e2e|ha/**`、`rcs-runtime` 之外的路径，以及推断不出任何 Go 包的改动，一律退回全量单测。该脚本只做本地快速反馈，不替代 CI 快层与全量层。


## D00 验证记录

2026-12-15 使用 Go 1.27.5 完成 Windows amd64 构建和 Linux amd64 交叉构建。在 Windows 本机回环环境逐个运行七个二进制，验证缺少必填配置时会报告字段并退出，健康及就绪探针返回固定服务 ID，接收 Ctrl+Break 后正常退出。

## D01 验证记录

2026-12-15 使用 protoc 25.1 + protoc-gen-go v1.34.2 + protoc-gen-go-grpc 1.6.1 从五个原始 Proto 生成 Go/gRPC 代码到 `internal/gen/rcsv1`（工具链说明见 [生成脚本](scripts/generate-proto.sh)）。系统自带 protoc 3.13 与 3.0 均无法转发插件参数或解析 proto3 optional，故工具基线固定为 25.1。五个契约文件按 proto README 注册 `go_package`。`scripts/check-generated.sh` 在空临时目录重建同一份代码并逐字节比对通过。`tests/contract` 覆盖 JSON lowerCamelCase 映射、关键字段编号与 `rcs.v1` 服务方法名。V2.13 契约样例见 [api/testdata/v213](api/testdata/v213/README.md)。`go vet ./...`、`go test ./...`、`go build ./cmd/...` 全部通过。

## D06 验证记录

2026-12-16 完成 D06 WMS 回传与投递。[internal/core/outbox.go](internal/core/outbox.go) 实现 `CallbackOutbox`：`ClaimEvents` 按目的端原子分配租约（`lease_token`/到期时间/尝试号，`SKIP LOCKED` 保序领取），`RecordDelivery` 核对租约后登记送达/重试/转待处置（退避 `attempt×2s`，超过 5 次转 `NEEDS_REVIEW`，旧租约确认被拒）。Outbox 事件改为携带完整 WMS 投影快照（protojson `CallbackEvent`，按 `event_key` 定位）。[internal/api/outbox_worker.go](internal/api/outbox_worker.go) 实现回传工作者：领取 → 构造 V2.13 状态/资源控制回调（重投沿用原 `ReqId`/`ReqTime`）→ 按 `IsSuccess` 确认送达；资源控制回传按开关启用，未启用不做网络调用。`cmd/rcs-api` 配置回调地址与 RCS 身份后启动工作者（独立于入站 handler）。

真 PostgreSQL 集成测试 8 项全部通过：成功闭环（受理→回调→送达且不再领取）、业务拒绝重试（重投保留 ReqId/ReqTime、尝试号递增）、非法回执退避、回调超时退避、租约过期重领与旧租约确认被拒、慢回调期间入站受理可用、未启用资源控制回传无网络调用、网关重启续投（领取后在途中止工作者，租约到期后重启网关按原 ReqId/ReqTime/负载续投并确认送达，受理数与尝试号核对）。`go vet ./...`、`go test ./...`、`go build ./cmd/...` 全部通过。可选异常/心跳/任务信号订阅与 WMS 约定后接入；资源控制事件来源由 D13 闭环。

## D05 验证记录

2026-12-16 完成 D05 核心任务状态机。[internal/core](internal/core) 实现 `TaskControl`：单任务幂等受理（同键同参 `REPLAYED`、异参 `IDEMPOTENCY_CONFLICT`）、批次整组原子受理（任一非法整组拒绝）、依赖图校验（环与跨站点引用拒绝）、等待态控制（`WAIT_ONLY` 取消/调优先级）、内部暂停恢复、终态归档、任务/批次/操作/交接查询；状态投影与 Outbox 事件同事务提交。[migrations/core/0003_tasks.sql](migrations/core/0003_tasks.sql) 增加任务状态机数据模型；`cmd/rcs-core` 提供 gRPC 服务入口（站点隔离由服务实例持有单一站点 ID 保证）。

真 PostgreSQL 集成测试 10 项全部通过：同键同参/异参、批次整组失败无部分受理、组内依赖环拒绝、跨站点依赖引用拒绝、`none` 暂缓与调整优先级恢复、活跃任务归档拒绝与终态归档成功、等待态取消与投影/Outbox 同事务、暂停恢复、组内依赖批次受理（依赖任务进入 `WAITING_DEPENDENCY`）、跨站点查询拒绝。`go vet ./...`、`go test ./...`、`go build ./cmd/...` 全部通过。发令与调度在 D13/D14 闭环。

## D04 验证记录

2026-12-16 完成 D04 WMS 入口与报文映射。[internal/api](internal/api) 实现 V2.13 五条任务路由（`/ep/rcs/v2.0/task` 发布、`/cancel`、`/status`、`/priority`、`/clear`）：PascalCase 报文严格键校验、`ReqId`/`ClientId`/`ReqTime` 入口校验、站点登记鉴权（`RCS_WMS_CLIENT_ID`）、能力开关（`RCS_V213_ENABLE_PRIORITY`/`ENABLE_CLEAR`）、`Data.Tasks` 原序映射为一次 `SubmitTask`、错误映射为 V2.13 信封（业务失败 HTTP 200 + `IsSuccess:false`，鉴权与格式错误按 HTTP 状态）。`cmd/rcs-api` 组装站点配置与核心 gRPC 客户端。

入口契约测试（替身核心经 bufconn，测试结果标记为入口契约验证）12 项全部通过：动作原序、幂等受理与同键异参冲突、无效输入（未知类型/优先级/缺动作/小写信封/非法时间）、`WAIT_ONLY` 取消、优先级与清除功能开关、状态查询投影、未登记客户端拒绝（403）、空格分隔时间、D01 样例文件驱动发布。`go vet ./...`、`go test ./...`、`go build ./cmd/...` 全部通过。核心持久实现由 D05 落地，D04 结果均来自替身核心。

## D08 验证记录

2026-12-16 完成 D08 地图草稿与布局接收。[internal/maps](internal/maps) 实现布局接收（`LayoutReceiver` 校验 `status.type=SUCCESS`、`maps` 非空、路网点非空；`requestId`/`mapGroupId`/原 `hash` 原样保存，hash 不重算；按 `mapGroupId+hash` 判定幂等重推或内容冲突）、草稿存储与修订比较更新（`Store`：`layout_receipts` 唯一收据、`map_drafts` 乐观锁版本、`draft_documents` 文档内容；收据/草稿/文档同事务整组写入，接收仅生成草稿）以及 `MapRelease` gRPC 草稿方法（`CreateDraft` 按 `operationId` 幂等、`UpdateDraftDocument` 按 `expectedDraftRevision` 比较更新并递增版本、`GetDraft`/`GetDraftDocument`/`ValidateDraft` 基础校验）。[cmd/rcs-map](cmd/rcs-map/main.go) 提供 `POST /api/v1/warehouse/layouts/generate`（响应仅 `code`/`msg`）与健康探针，以及 `MapRelease` gRPC 监听。[migrations/map/0002_layout_receipts.sql](migrations/map/0002_layout_receipts.sql) 增加布局收据与草稿文档表。发布/激活/制品读取由 D09 闭环。

真 PostgreSQL 集成测试 6 项全部通过（布局样例由 fixture 驱动，闭合 D01 布局样例消费项）：fixture 原样（路网点为空）坏路网 400、注入有效路网后 200 且 `requestId/mapGroupId/hash` 原样保存、信封仅 `code/msg`、整组写入草稿且 `releases` 无记录（仅草稿）、同键幂等重推 200 不重复写、同 `mapGroupId` 内容冲突 409、`PARTIAL_SUCCESS` 与缺少 `maps` 400、非法 JSON 400、草稿修订比较更新（版本不匹配 `FailedPrecondition`、匹配递增、删除文档、跨站点拒绝）。`scripts/check-generated.sh`、`go vet ./...`、`go test ./...`（含真 PG 集成套件 41s）与 `go build ./cmd/...` 全部通过。布局接收路由的鉴权由 D17 落实。

## D09 验证记录

2026-12-16 完成 D09 版本发布、激活和回退。[internal/maps/release.go](internal/maps/release.go) 实现发布闭环：`FreezeRelease` 冻结验证通过的草稿（生成不可变 `releaseId`，清单与制品按原始字节计算 SHA-256，事务整组保存到 `release_artifacts`）、`RequestRelease` 提交核心激活（新发布引用草稿版本、回退引用已发布 `rollbackReleaseId`，带稳定 `operationId` 与预期激活 ID）、`GetRelease` 转发核心状态对账、`FetchReleaseArtifact` 流式读取制品（按偏移分块交付，校验期望摘要与短期 `artifactReadGrant` 绑定：站点/设备/发布/制品/摘要/有效期）。[internal/core/activation.go](internal/core/activation.go) 实现 `ReleaseActivation`：`ActivateRelease` 持久登记激活请求（重复 `activationId` 原参幂等返回、异参 `ALREADY_EXISTS`）、校验清单引用（坏摘要拒绝）、生效指针行锁比较切换（并发发布串行化，预期激活不匹配 `VERSION_CONFLICT`）、排空等待（绑定其他版本的活跃任务时 `WAITING_DRAIN`，排空后按原 ID 续激活）、任务受理绑定激活版本（旧任务切换后仍绑定原版本）；`GetActivationStatus` 供配置服务重启后按原激活 ID 对账。迁移：[migrations/core/0006_activations.sql](migrations/core/0006_activations.sql)（激活请求/生效指针/任务绑定）、[migrations/map/0003_releases.sql](migrations/map/0003_releases.sql)（制品与发布请求）。

真 PostgreSQL 集成测试 7 项全部通过（core 与 rcs-map 经 bufconn 互联）：发布闭环（草稿冻结→核心激活→任务绑定激活版本→清单/文档制品流式读取）、坏摘要与缺/过期授权拒绝（`INVALID_ARGUMENT`/`PERMISSION_DENIED`）、重复激活原参幂等与异参冲突、并发发布仅一个成功（生效指针行锁）、排空等待与回退（活跃任务清空后切换、回退引用已发布版本、旧任务保持原绑定）、配置服务停机（核心仍持久登记并按原激活 ID 查唯一状态）、跨站点激活与制品读取拒绝。`scripts/check-generated.sh`、`go vet ./...`、`go test ./...`（含真 PG 集成套件 46s）与 `go build ./cmd/...` 全部通过。车端地图准备（D11 装载授权）与真实车型兼容在 D11/D13/D20 联测；授权机制（mTLS/短期授权签发）由 D17 强化。

## D10 验证记录

2026-12-16 完成 D10 Lua 工作流。[internal/lua](internal/lua) 实现 Lua 流程运行器：`Runtime.LoadWorkflow` 校验 ABI（`rcs.lua.v1`）与源码 SHA-256（坏摘要拒绝，同版本异内容 `IDEMPOTENCY_CONFLICT`）并按版本缓存；`Runtime.Evaluate` 在沙箱中求值下一步意图——仅打开受限语言库（base/table/string/math，禁用 `io`/`os`/`loadstring`/`load`/`dofile` 等入口），注册宿主业务函数 `rcs.step`/`rcs.compensate`/`rcs.reserve`/`rcs.wait`/`rcs.complete`，检查点/输入/已确认事件以 JSON 桥注入脚本可读写，预算经 context 截止时间强制（超时 `EVALUATION_TIMEOUT`，多意图/无意图/输出超限拒绝），单次求值仅产生一个意图。[internal/core/workflow.go](internal/core/workflow.go) 实现 `CommitWorkflowStep`：复核任务版本（`VERSION_CONFLICT`）与检查点版本（旧求值响应 `CHECKPOINT_CONFLICT`），稳定步骤键同键同意图幂等重放、异意图 `IDEMPOTENCY_CONFLICT`，检查点、步骤、等待记录与命令意图同事务提交；`GetWorkflowState` 供运行器重启后以持久化检查点恢复。[cmd/rcs-lua](cmd/rcs-lua/main.go) 提供 LuaRuntime gRPC 服务（允许调用站点白名单，越权 `SITE_ACCESS_DENIED`）。迁移：[migrations/core/0007_workflow_checkpoints.sql](migrations/core/0007_workflow_checkpoints.sql)（workflow_checkpoints/workflow_steps/command_intents）。

真 PostgreSQL 集成测试 4 项全部通过（rcs-core 与 rcs-lua 经 bufconn 互联）：全链路与运行器重启恢复（第一步求值提交动作步骤与命令意图落库，提交响应丢失后原键重试幂等重放且命令意图条数不变——已提交动作只生效一次；以持久化检查点重新求值推进下一步 deliver，检查点版本递增）、重复步骤异意图与旧求值/任务版本冲突（`IDEMPOTENCY_CONFLICT`/`CHECKPOINT_CONFLICT`/`VERSION_CONFLICT`，冲突后检查点与步骤无部分写入）、wait 意图等待记录随检查点落库并可恢复（不产生命令意图）、脚本阻塞超预算（`EVALUATION_TIMEOUT`，核心无提交）与越权调用拒绝（非白名单站点加载/求值 `PERMISSION_DENIED`）。运行器单测 7 项通过（加载/缓存/坏摘要/ABI、四类意图提取与检查点改写、预算超时、多意图/无意图/输出超限、越权、事件与输入注入、沙箱无系统访问）。`scripts/check-generated.sh`、`go vet ./...`、`go test ./...`（含真 PG 集成套件）与 `go build ./cmd/...` 全部通过。流程编排驱动（核心调度器调用 rcs-lua）在 D13/D14 联调时闭环；指令数/内存预算与 mTLS 调用身份由 D17 强化。

## D11 验证记录

2026-12-16 完成 D11 机器人适配。[internal/vda5050](internal/vda5050) 实现 VDA 5050 2.1.0 与 3.0.1 两套协议适配：`protocol.go` 锁定主题（3.0.1 在命名空间下增加 `/v3` 前缀）、QoS 与报文 Schema；`normalize.go` 把 state/connection 报文归一化为 DeviceSnapshot（模式/位姿/电量/载荷/故障/动作进度，非预期版本、旧 headerId 与旧订单更新号拒绝，OFFLINE 置离线、ONLINE 递增连接代次作为重连恢复基线，activeProtocolCommands 提供订单证据）；`adapter.go` 实现 RobotAdapter gRPC 服务——`SendCommand` 把 RCS `commandId` 稳定映射到车辆协议标识（订单 `orderId=robotOrderKey`、`orderUpdateId=updateIndex`；即时动作 `actionId=commandId`；地图准备登记待装载地图并经车辆状态核对），只接受机器人载荷、`expiresAt` 过期拒绝外发；`QueryExecution` 按协议关联与最新现场状态推断执行结果；`GetCapabilities`/`GetDeviceState` 返回能力矩阵与归一化快照（长期无反馈标记离线）。[cmd/rcs-vda5050](cmd/rcs-vda5050/main.go) 连接 MQTT broker 并注册 gRPC 服务，车辆清单经 `RCS_VDA_VEHICLES` 配置（版本白名单）。

验证结果：包内单测 6 项通过（主题构建、状态归一化、旧报文/非预期版本拒绝、连接代次递增、执行状态推断、稳定映射）；集成测试 3 项通过（嵌入式 MQTT + 仿真车辆 + bufconn）——订单下发稳定映射与同 `commandId` 重试协议引用不变、仿真车辆执行后 `QueryExecution` SUCCEEDED、快照订单证据、OFFLINE/ONLINE 重连代次递增、旧状态与非预期版本报文不回退快照；即时动作稳定 `actionId` 与车辆回执后执行查询、地图准备状态核对 SUCCEEDED、载荷归一化（PRESENT + loadId）；越权站点、外设载荷与过期命令拒绝。`scripts/check-generated.sh`、`go vet ./...`、`go test ./...`（含真 PG 集成套件）与 `go build ./cmd/...` 全部通过。会话登记/控制事件上报与核心对账（StartDeviceSession/ReportDeviceState/ReportControlEvent）、资源授权复核与真实车型兼容分别在 D13/D20 联调验收。

## D12 验证记录

2026-12-16 完成 D12 外设、遥测与诊断。[internal/periph](internal/periph) 实现设施接入与遥测诊断：`schemas.go` 登记四类设施动作 Schema（08契约 §4：`gate.request_passage`/`lift.request_floor`/`conveyor.request_transfer`/`charger.start|stop` 的必填业务参数、`direction` 枚举与 Schema ID 校验，未登记动作或参数缺失明确拒绝）；`drivers.go` 提供四类设施模拟驱动（Driver 接口 + 有限状态机握手：同 `commandId` 幂等、`charger.start` 保持执行中等待 `charger.stop`、stuck 故障模拟状态失联，现场驱动按同一接口接入）；`adapter.go` 实现 PeripheralAdapter gRPC——`SendCommand`（Schema/会话代次校验、控制配额）、`QueryExecution`、`GetCapabilities`/`GetDeviceState`（超过阈值无活动标记 OFFLINE）、`ReportTelemetry`（单批上限 256 与遥测写入配额，拥塞整批丢弃）、`QueryDiagnostics`（查询配额、按对象/指标/时间范围分页、返回最新可信样本时间与窗口完整性标记）；`telemetry.go` 提供有界环形遥测存储（容量覆盖最旧、按对象/指标索引最新样本）。控制回执、遥测及查询分别配额（08契约 §7）。[cmd/rcs-periph](cmd/rcs-periph/main.go) 提供 gRPC 服务入口，设施清单经 `RCS_PERIPH_DEVICES` 配置。

验证结果：包内单测 4 项通过（Schema 校验、模拟驱动握手含充电流程与幂等/stuck、遥测存储查询含容量覆盖/分页/窗口完整性/指标隔离、能力矩阵）；集成测试 3 项通过（bufconn + 内存驱动）——四类设施模拟握手与能力矩阵、未配置/越权拒绝；Schema 缺参与非法方向、旧会话 `STALE_SESSION`、非外设载荷拒绝、状态失联标记 OFFLINE；遥测批次上限（300→接受 256 丢弃 44）、诊断查询（样本数/最新样本时间/窗口 incomplete/指标隔离）与跨站点组隔离拒绝。`scripts/check-generated.sh`、`go vet ./...`、`go test ./...`（含真 PG 集成套件）与 `go build ./cmd/...` 全部通过。会话登记/控制事件上报与核心对账（StartDeviceSession/ReportControlEvent）、真实厂商驱动与实物握手分别在 D13/D20 联调验收；现场驱动及厂商样例验证状态由 D20 逐项登记。

## D16 验证记录

2026-12-16 完成 D16 地图编辑界面。[internal/api/admin.go](internal/api/admin.go) 实现站点授权管理路由（08契约 §5）：路径相对 `/api/v1/sites/{siteId}`，草稿创建（`POST /map-drafts`，首次建图）、草稿查询、文档获取（`GET /documents/{id}?revision=N`）、保存/删除（`PUT`/`DELETE`，`expectedDraftRevision` 版本比较，并发修改 409 保存冲突）、校验定位（`POST /validate`，未通过 422 + issues）、发布受理（`POST /releases` → 202 + activationId，前端按原 ID 轮询最终状态）与回退（`rollbackReleaseId`）。Bearer 令牌鉴权（`RCS_API_ADMIN_TOKENS` token:siteId 登记）：无令牌/未登记 401、令牌站点或路径站点与网关站点不符 403（越权拒绝）；代理 `rcs-map` 的 `MapRelease` gRPC，错误按 08契约 §8 映射。[ui_html.go](internal/api/ui_html.go) 提供地图编辑器前端单页（原生 HTML/CSS/JS + SVG，无外部依赖，编译进二进制，`/ui/` 访问）：点线编辑（主干/支线）、楼层字段与跨层连接、工位映射（库位 → 路网点）、冲突组/资源配置、保存（版本冲突提示并重新加载）、校验定位展示问题、发布受理轮询与回退；刷新后从持久化文档重绘（首次建图 → 保存 → 刷新恢复闭环）。[config.go](internal/api/config.go) 增加 `RCS_MAP_ADDR` 与 `RCS_API_ADMIN_TOKENS`；[cmd/rcs-api/main.go](cmd/rcs-api/main.go) 配置 rcs-map 地址时挂载管理路由与界面。maps 侧：`UpdateDraftDocument` 文档以 protojson 保存（与读取/校验解包格式一致），`GetDraftDocument` 返回不高于指定版本的最近文档，`ValidateDraft` 支持 MapDocument 格式校验定位（边端点/连接节点/工位 pointId 引用检查）。

真 PostgreSQL 集成测试 3 项全部通过（bufconn 互联真 rcs-map + 真 rcs-core）：首次建图 → 保存文档（版本递增）→ 旧版本再保存 409 REVISION_CONFLICT → 刷新后草稿与文档从持久化恢复（节点数一致）；校验定位（合法路网通过、坏文档 422 返回定位问题 EDGE_NODE_MISSING）→ 发布受理 202 → 按 activationId 查询 ACTIVE → 回退引用原 releaseId 重新生效；越权拒绝（无令牌/未登记令牌 401、令牌站点与路径站点不符 403、跨站点路径 403）与地图编辑器界面可访问。既有 D08 地图、D09 发布集成测试全量回归通过。`scripts/check-generated.sh`、`gofmt`、`go vet ./...`、`go test ./...`（含真 PG 集成套件，77.4s）与 `go build ./cmd/...` 全部通过。浏览器人工验证（画布交互、跨层连接/工位映射/资源配置编辑）按 README 部署步骤在 D19 全量联调环境执行；mTLS 与完整操作审计已在 D17 落实。

## D17 验证记录

2026-12-16 完成 D17 身份、审计与可观测性。**双向 TLS（mTLS）**：[internal/platform/tls.go](internal/platform/tls.go) 提供 `ServerTLSOption`/`ClientTLSOption`——`RCS_TLS_CA`/`RCS_TLS_CERT`/`RCS_TLS_KEY`（服务端，`RequireAndVerifyClientCert` 校验对端证书）、`RCS_TLS_CLIENT_CERT`/`RCS_TLS_CLIENT_KEY`/`RCS_TLS_SERVER_NAME`（客户端，携带调用方证书并校验服务端）；全部未配置明文兼容、部分配置启动报错；接入六个服务入口（api/core/map/lua/vda5050/periph，simulator 仅日志脱敏）。**操作审计**：[migrations/core/0011_audit_ops.sql](migrations/core/0011_audit_ops.sql)（rcs_core.audit_log，按站点/请求 ID/操作者/动作/结果索引）；[internal/core/audit.go](internal/core/audit.go) 提供 `RecordAudit`/`QueryAuditLog`（按请求 ID/操作者/动作/结果过滤，audit_id 游标分页）/`GetOutboxBacklog`（按目的端未确认/待修复数量与最老积压龄期）/`GetBusinessHealth`（活跃/等待/执行中/失败任务、冻结资源、当前生效激活版本）；core.proto 新增 `OpsStatus` 服务。服务层落审计：受理（task.submit）、控制（task.control）、发布激活（release.activate，发布人身份）、交接（task.handover）、补偿（task.compensation），越权拒绝（access.denied）也可按请求 ID 追查；管理路由经核心 `RecordAudit` 登记越权审计，操作身份用令牌哈希派生标识 `operatorID`（不落原始令牌）。**运维接口**：[internal/api/ops.go](internal/api/ops.go) 提供 `/api/v1/sites/{siteId}/ops/{status,outbox-backlog,diagnostics,audit}` 只读路由（监控链路依赖可达性、回传积压、rcs-periph 诊断缺样 lastSampleAt/incomplete 代理、按 ID 审计），Bearer 令牌鉴权、单次 RPC 预算 1.5s；[config.go](internal/api/config.go) 增加 `RCS_PERIPH_ADDR`。**日志脱敏**：[internal/platform/log.go](internal/platform/log.go) `NewLogger` 以 `ReplaceAttr` 在写入前把令牌/密码/密钥/凭据字段替换为 `[REDACTED]`（后缀匹配），`Redact` 对自由文本做 Bearer/键值凭据脱敏；全部服务入口改用统一日志器。

验证结果：platform 单测 4 项通过——mTLS 配置解析（全空明文、部分配置报错）、真实 TCP 双向 TLS 握手（同一 CA 合法对端通过、无对端证书拒绝、异 CA 调用方拒绝、客户端校验服务端证书）、日志脱敏（敏感字段名判定、日志写入 token/password 替换为 `[REDACTED]` 且 siteId 保留、自由文本 Bearer/键值凭据替换）。真 PostgreSQL 集成测试 5 项全部通过（bufconn 互联真核心/真 rcs-map/真 rcs-periph）：受理/控制/发布/交接/补偿审计记录与按请求 ID/动作查询（操作者/对象/结果字段齐全）；跨站点受理 PermissionDenied 且按请求 ID 审计可追查（access.denied + denied + 调用身份），跨站点查询审计本身被拒；运维积压（两任务两条未确认事件、按目的端列出）与业务健康（活跃任务 2、取消后 1、outboxPending 一致）；管理网关运维只读路由（监控链路 core/map/periph 全部可达、回传积压 totalPending=1、诊断缺样样本数与最新可信时间、按 ID 审计）与管理路由无令牌 401 落 denied:UNAUTHORIZED 审计、受理审计经运维路由可查；配置服务（rcs-map 指向未监听端口）与运维节点（rcs-periph 失联）时管理/诊断路由 503、监控链路标记不可达，核心受理流程继续成功。既有 D16 管理路由、D05–D15 真 PG 集成套件全量回归通过。`scripts/check-generated.sh`、`gofmt`、`go vet ./...`、`go test ./...`（含真 PG 集成套件，80.3s）与 `go build ./cmd/...` 全部通过。设备组隔离（periph 组隔离）、诊断缺样与控制证据分离已在 D12 验证；真实站点 CA 部署、按站点主备与告警阈值的全量联测在 D19 执行。

## D15 验证记录

2026-12-16 完成 D15 智能充电与算法策略。[internal/core/policy/contract](internal/core/policy/contract) 定义四类算法接口与计算对象（AssignmentPolicy/RoutePlanner/TrafficPolicy/ChargingPolicy 及输入输出、候选/原因/时窗/充电决策），调度快照类型迁入 contract（核心经类型别名共享，依赖方向为核心调用 policy、实现包依赖 contract）。[registry.go](internal/core/policy/registry.go) 策略注册表：按完整策略键（kind+policyId+实现版本+接口版本）注册，重复键装配错误、参数按实现版本校验。[executor.go](internal/core/policy/executor.go) 有界执行：预算截止 + ctx 协作取消 + 调用边界 panic 恢复 + 晚到结果丢弃，连续超限（3 次）暂停接收该实现新计算并转基线。[config.go](internal/core/policy/config.go) 配置解析与 `RegisterDefaults`（基线 baseline.greedy/dijkstra/sequential/fixed，主策略 batch.mincost/route.astar/traffic.window/charging.rolling）。实现：批量最优匹配（同层任务带容量 1 的最小费用最大流，先提高可分配数再降总成本）、分层 A* 路径（静态可达代价下界可采纳）、滚动时窗交通（调用内已采纳区间对其余候选可见）、滚动预测充电（按电量紧迫度排序、逐项扣减桩位/供电配额容量；失联桩维持占用保护）。[policy_runtime.go](internal/core/policy_runtime.go) 策略运行时配置热加载：`SetPolicyConfig` 校验主策略/基线注册与参数后递增 policyRevision 写入历史行，`LoadPolicyConfig` 按版本加载站点默认 + 域覆盖；受理任务固定策略版本（tasks.policy_revision）。[scheduler.go](internal/core/scheduler.go) 调度接入四类策略：按任务绑定的版本分组，每轮充电先行（强制补电车辆排除业务分配）→ 批量分配 → 分层路径 → 滚动时窗 → 冲突键提交，主策略失败/超时/暂停转基线。[commit.go](internal/core/commit.go) 增加 `SubmitCharging`/`CommitChargingReservation`（补电预约：桩位 + 供电配额，充电建模为资源预约）。迁移：[migrations/core/0010_policy_runtime.sql](migrations/core/0010_policy_runtime.sql)（policy_runtime_configs/chargers，tasks 增补 policy_revision）。

策略包单测 10 项通过：注册重复装配错误与参数校验、主策略阻塞超时基线接替（晚到结果丢弃）、panic 调用边界恢复、连续超限暂停转基线、批量最优匹配（T1→V2、T2→V1 总代价 5s）、同分候选颠倒输入次序一致、A* 封边绕行与最短边、充电固定阈值（预测 14% < 15% 强制、健康不补、过期暂停业务）与共享供电配额争用（容量 1 只允许一台车充电）。真 PostgreSQL 集成测试 6 项通过：批量最优匹配两任务两车最小费用提交（每车每任务各一次）、电量保护与桩失联（强制补电提交桩位预约并排除业务分配、失联桩维持保护不新增预约）、充电高峰争用（共享配额跨域统一计数）、主策略超时基线接替提交（慢策略只调用一次、晚到结果不写入）、热切换/调参（版本递增、新任务绑定新版本、旧任务授权继续受保护）、非法配置拒绝（未注册策略/非法参数/未注册基线均拒绝且不落库）。D14 既有 7 项调度测试全量回归通过（调度流程重构后基线行为一致）。`scripts/check-generated.sh`、`gofmt`、`go vet ./...`、`go test ./...`（含真 PG 集成套件，71.4s）与 `go build ./cmd/...` 全部通过。策略制品随 D09 发布激活联测（policyRevision 入 VersionSet）、热加载期间的吞吐/时延对比与全量多车仿真在 D18/D19 执行。

## D14 验证记录

2026-12-16 完成 D14 调度、交通与跨域。[internal/core/scheduler.go](internal/core/scheduler.go) 实现内存快照与分域增量调度：`BuildSnapshot` 从数据库加载一轮调度的只读输入（调度域与派发代次、受影响任务及版本、车辆归属与最新可信设备状态（模式/位置/电量/观测时间）、调度图边、资源容量视图（容量水位 = 预约+授权+实占+未知，各计一次）、等待点容量与在途交接；快照含任务/车辆/资源版本并派生快照标识）；`Scheduler.ScheduleDomain`/`ScheduleRound` 按域调度（独立域共享同一快照并行推进），基线选车（空闲车匹配：归属域、自动模式、车型、观测新鲜度、无分配与无在途交接过滤）与路径（非负代价 Dijkstra 出有界备选，保护资源封路，同分稳定排序）；候选计算只读内存快照，不发起数据库访问。[traffic.go](internal/core/traffic.go) 实现首段交通管制与死锁恢复：`firstSegmentGrant` 按容量水位、冲突组互斥、段末等待点容量与时窗生成进入许可候选；`RecordWaitEdge`/`ClearWaitEdge` 维护等待图；`RevokeExpiredReservations` 撤销未放行的超窗预约（已授权与实占保持保护）；`ResolveDeadlocks` 三色 DFS 检测等待图闭环并撤销闭环内未放行预约，不可解除域冻结告警（独立冲突组/域继续）；`FreezeDomain` 冻结/解冻调度域（递增派发代次使旧候选失效）。[handoff.go](internal/core/handoff.go) 实现跨域交接：`PrepareHandoff` 原子预留共享连接与目标落点（PREPARED：源域保有推进权、目标域仅持接收预约；同 handoffId 同参幂等、异参冲突）；`CommitHandoff` 未落点持证据推进 TRANSFERRING、落点确认后 COMMITTED 原子切换车辆归属并递增所有权与控制版本；`ReconcileHandoff` 失联冻结双方新动作、`AbortHandoff` 释放预留、`GetHandoff` 恢复入口。[commit.go](internal/core/commit.go) 实现提交入口：`CommitCoordinator` 按冲突键（siteId+taskId、siteId+vehicleId、物理资源 ID）固定顺序排队并限流（有界工作位），独立资源并行；`CommitFirstSegment` 事务内按固定锁序（任务 → 车辆 → 域 → 资源父行）复核任务/所有权/派发代次/授权版本、容量（含等待点）、实占保护与交接冻结，同窗口预约幂等复用，版本/容量竞争返回明确错误供丢弃旧候选重算。迁移：[migrations/core/0009_scheduling.sql](migrations/core/0009_scheduling.sql)（scheduling_domains/vehicles/scheduling_graph/resource_reservations/conflict_groups/cross_domain_handoffs/wait_edges，resource_authorizations 增补容量/所属域/冲突组）。

真 PostgreSQL 集成测试 7 项全部通过（bufconn/直连 store + scheduler）：跨域电梯争用（两域并发提交容量 1 的共享电梯，恰好 1 辆放行且活跃预约 1 份——同一通道最多一份有效授权）；等待点容量（路段容量 2 但段末等待点容量 1，第一辆放行后第二辆在合法等待点等待）；占用超窗（已授权+实占超窗持续保留容量保护、第二辆等待；未放行预约超窗撤销后重算放行）；换域掉线（交接失联置 RECONCILING，源域调度与提交入口均冻结，同 handoffId 幂等恢复）；等待态互锁（等待图闭环检测，撤销闭环内未放行预约，独立域预约保持）；跨版本物理资源（资源/任务版本被推进后旧快照提交 VERSION_CONFLICT 拒绝，重建快照重算放行）；独立域并行推进（争用域保持保护、冻结域暂停新放行，独立域不受影响）。`scripts/check-generated.sh`、`go vet ./...`、`go test ./...`（含真 PG 集成套件，65.7s）与 `go build ./cmd/...` 全部通过。算法主策略接入、发令派发与回执对账在 D15/D18 闭环；全量多车仿真与跨版本联测在 D19 执行。

## D13 验证记录

2026-12-16 完成 D13 发令与现场证据。[internal/core/device.go](internal/core/device.go) 实现 `DeviceEvents` 服务（契约已在 core.proto 定义，D13 落地实现）：`GetDeviceSession`/`StartDeviceSession` 会话登记（同一连接重放幂等返回原会话、新连接通过比较版本取得新代次、旧代次登记 `VERSION_CONFLICT`/`STALE_SESSION` 拒绝）；`CheckCommandPermit` 按会话代次、发送尝试与到期时间复核发令许可并返回最晚发令时间；`ReportControlEvent` 持久化可靠控制事件——`eventId` 幂等（重复返回原处理结果）、会话内 `controlSeq` 单调（重复序号与缺口 `CONTROL_SEQ_GAP` 拒绝并触发冻结与对账）、旧代次回执拒绝，执行证据更新命令意图结果（终态幂等，动作只生效一次）、占用证据更新实占（未知占用保持保护不释放授权）；`ReportDeviceState` 状态快照基线（旧样本 `STALE_SNAPSHOT`、旧会话拒绝）。存储方法：`RegisterSendAttempt`（发送尝试登记，同命令同尝试号幂等，命令意图关联命令/设备）、`RegisterHandover`（稳定 `handover_id` 交接幂等，A13 同 ID 恢复交接）、`RegisterCompensation`（补偿登记关联原命令及操作者，A06 审计可追溯）。迁移：[migrations/core/0008_command_execution.sql](migrations/core/0008_command_execution.sql)（device_sessions/send_attempts/control_events/device_states/device_occupancy/compensations，command_intents 增补命令/设备/结果字段）。

真 PostgreSQL 集成测试 5 项全部通过（bufconn 模拟适配端直连核心）：会话登记（未登记 0、新会话 gen 1、同连接重放幂等、新连接 gen 2、旧代次与跨站点拒绝）；许可检查（返回到期时间、未登记 `COMMAND_NOT_FOUND`、旧会话拒绝、发送尝试重试幂等）与执行回执全流程（丢回执保持 `attempted` → 补报 `succeeded`、重复事件幂等返回原序号、命令意图与发送尝试各一条——动作只生效一次）；序号缺口与重复序号拒绝、实占确认（occupied → unknown 保持保护）；状态快照基线（旧样本/旧会话拒绝）；交接稳定 ID 只生效一次、补偿登记关联原命令且首条操作者保留。`scripts/check-generated.sh`、`go vet ./...`、`go test ./...`（含真 PG 集成套件）与 `go build ./cmd/...` 全部通过。发令出口与适配器联调（核心按命令意图调 `rcs-vda5050`/`rcs-periph` 下发并核对回执）、任务状态推进与设备证据对账在 D14/D18 闭环；真实车型/设施现场证据与人工接管流程在 D19/D20 联验。

## D07 验证记录

2026-12-16 完成 D07 独立仿真器。[internal/simulator](internal/simulator) 实现固定种子记录器（`Recorder`：消息/状态/物理动作计数 + 全局序号事件）、WMS 驱动（`WMSDriver` 按 V2.13 发送发布/取消/查询/优先级/清除，`ReqId` 由固定种子派生）、回调接收端（`CallbackReceiver` 实现 `/external/v2.0/task/status` 与 `/external/v2.0/resource/ctrl`，可配置前 N 次业务失败与同任务同状态去重入账）、VDA 5050 车辆模拟（`VehicleSim` 支持 2.1.0 与 3.0.1 主题命名，3.0.1 增加 `/v3` 前缀；订阅订单/即时动作主题，发布状态/连接报文并计数动作；重复消息按 `orderId+orderUpdateId` 去重、低更新号旧订单忽略）以及门/电梯/滚筒线/充电桩模拟（`FacilitySim` 有限状态机 + 物理动作计数）。故障注入：`duplicate_state`（状态重复发布）、`out_of_order`（终态后补发旧更新号迟到状态）、`drop_receipt`（执行后丢回执）、`disconnect`（执行后 OFFLINE 并重连）、电梯卡住与桩故障（命令被拒且不计数）。[cmd/rcs-simulator](cmd/rcs-simulator/main.go) 提供控制 API（`/api/v1/sim/*`：统计/记录/故障注入/场景重放）与健康探针，`RCS_SIM_PRINT_ADDRS=1` 时打印实际监听地址供脚本读取。场景经 `RunScenario` 按固定种子重放：重复消息、乱序、执行后丢回执、断网、电梯卡住、桩故障、回调失败、回调去重与 WMS 正常闭环。MQTT 依赖 `eclipse/paho.mqtt.golang` v1.5.2；测试使用嵌入式 broker（`mochi-mqtt/server/v2` v2.7.9），不依赖外部 Mosquitto。

验证结果（Go 1.27.5，本机 WSL）：集成测试 13 项通过——2.1.0/3.0.1 车辆订单执行与动作计数、重复消息去重与固定种子重放一致（按 kind|subject 计数不变量）、乱序迟到状态、丢回执无终态、断网 OFFLINE→ONLINE、门/滚筒线动作计数、电梯卡住与桩故障注入与恢复、回调前 2 次失败后成功、回调去重只入账一次、重复状态故障报文翻倍、旧订单低更新号忽略、以及真 PostgreSQL 上的 WMS 驱动→rcs-api→真核心→Outbox→回调接收端闭环（入账一次、无重复报文）。进程级 e2e（[tests/e2e](tests/e2e/simulator_e2e_test.go)）以独立二进制验证车辆订单执行、控制 API 统计、设施故障注入（409）与场景重放。`scripts/check-generated.sh`、`go vet ./...`、`go test ./...`（集成套件含真 PG 用时 32.8s）与 `go build ./cmd/...` 全部通过。`scripts/test-e2e.sh` 依赖 Docker Compose 的依赖健康门禁，本机 Docker daemon 不可用，e2e 场景以 `go test ./tests/e2e/...` 直接验证；车辆/外设故障与回调策略在 D11/D12/D13 联调时复用本仿真器。

## D03 验证记录

2026-12-16 完成 D03 数据迁移与事务基础。`migrations/` 按执行域（`core`）与制品域（`map`）分组；[internal/store/migrate.go](internal/store/migrate.go) 在单个事务中应用每个迁移并记录到 `rcs_meta.schema_migrations`（`domain+name+checksum`），失败整体回滚，无半笔提交；`cmd/migrate` 提供独立发布步骤入口，[scripts/migrate.sh](scripts/migrate.sh) 接入两域执行。[deploy/init-db.sql](deploy/init-db.sql) 建立 `rcs_core`/`rcs_map` 独立角色与最小权限授权。

集成测试在真实 PostgreSQL 上通过（本机隔离实例 10.23，trust 认证，端口 15432；Docker daemon 今日不可达，dev compose 的 17.12 留待环境恢复后复验）：空库初始化、已有样本升级（0001→0002 数据保留且新索引可用）、失败迁移半笔回滚、资源授权乐观锁并发冲突（两并发更新仅一行成功）、外部任务唯一性约束、执行域与制品域权限隔离（core 角色访问 map 域表被拒）。`cmd/migrate` 实测首次迁移、幂等跳过与版本记录正确。`go vet ./...`、`go test ./...`、`go build ./cmd/...` 全部通过。

## D03-1 验证记录

2026-12-16 完成 D03-1 数据库适配层（[16数据库适配层设计](../rcs-architecture/16数据库适配层设计与实现方案.md)）。[internal/store/db.go](internal/store/db.go) 定义适配层接口（`DB`/`Tx`/`Querier`/`Row`/`Rows`/`CommandTag`）与可移植错误类别（`Classify` 把 SQLSTATE 转换为 NotFound/Unique/VersionConflict/Unavailable），业务模块经接口访问、不依赖驱动类型；[internal/store/dbconfig.go](internal/store/dbconfig.go) 解析 `RCS_DB_DRIVER`/`RCS_DB_DSN` 选型并兼容 `RCS_PG_URL`（新旧配置指向不同数据库时启动报冲突，未知驱动可定位）；[internal/store/postgres/postgres.go](internal/store/postgres/postgres.go) 以 pgx 连接池封装首个适配器（pgx.Tx/*pgx.Conn 包装为适配层接口，凭据仅在此进入）。`rcs-core` 与 `rcs-map` 的 Store 改为持有适配层 `DB`（新增 `NewStoreWithDB`，`NewStore(url)` 兼容既有调用）；`cmd/migrate`、`cmd/rcs-core`、`cmd/rcs-map` 经适配层配置选择驱动；迁移执行改经适配层 `DB` 接口（`postgres.WrapConn` 兼容既有测试连接）。

验证结果：适配层单测 6 项通过（兼容入口、选型优先、配置冲突、未知驱动、缺配置、错误类别转换）；真 PostgreSQL 集成测试 2 项通过——经适配层驱动创建核心存储后受理/幂等/异参/Outbox 领取与既有语义一致（回归样本对照），真实 SQLSTATE（重复键/缺失行）按类别转换。既有全量集成套件（D03/D05/D06/D08/D09 等，含迁移空库/存量升级、并发、Outbox 顺序）经适配层后全部通过（85s），`go vet ./...`、`go test ./...`、`go build ./cmd/...` 全部通过。提交不明与主备恢复联验（D18）、性能与容量回归（D19）及新增引擎准入按计划后续执行。

## D02 验证记录

2026-12-15 在本机 WSL 验证 `deploy/compose.dev.yaml`：`docker compose config -q` 通过；`up -d --wait` 后三个服务健康检查全部通过（`rcs-dev-postgres-1`、`rcs-dev-redis-1`、`rcs-dev-mosquitto-1` Healthy）；宿主隔离端口 `15432/16379/11883` 实测可达，Redis PING 返回 `+PONG`。`./scripts/migrate.sh` 在无迁移文件时提示并正常退出。`./scripts/test-integration.sh`、`./scripts/test-e2e.sh` 在依赖健康但无场景时按验收要求明确失败（exit 1 并报告原因），退出时回收容器、保留命名卷。环境约束：本机已运行 PostgreSQL/Redis/Mosquitto（占用 5432/6379/1883），故开发端口采用隔离映射；Docker Hub 官方 mosquitto 镜像最高 2.0.20，开发用 2.0.20，生产仍按基线 2.1.4。Linux CI 已定义，待仓库初始化后随 push/PR 生效。

## Q05、Q09 修复验证记录

2026-12-16 按代码质量评估队列修复 Q09（CI 门禁）与 Q05（回传排序、租约与确认重放）。

**Q09**：工作流从 `rcs-runtime/.github/workflows/ci.yml` 移至仓库根 `.github/workflows/ci.yml`（GitHub 仅识别仓库根工作流），覆盖契约可复现性、`go vet/test/build`、编排校验、真实 PostgreSQL 集成与 e2e；`scripts/*.sh` 在 Git 索引统一记录为 `100755`；CI 与 `check-generated.sh` 统一以显式 `bash` 调用子脚本，不依赖检出后的文件执行位；`test-integration.sh`/`test-e2e.sh` 以 `-v` 输出并保留日志，检测到 `--- SKIP` 即门禁失败（核对必需用例未跳过），Q05 回传回归随集成门禁执行。

**Q05**：新增 [migrations/core/0012_outbox_ordering.sql](migrations/core/0012_outbox_ordering.sql)（outbox 增补 `task_id`/`projection_version`/`claim_id`/`worker_id` 并回填存量负载，建立保序与重放索引）；[store.go](internal/core/store.go) 写入任务事件时落任务键与投影版本；[outbox.go](internal/core/outbox.go) 的 `ClaimEvents` 以同目的端同任务 `(projection_version, event_id)` 约束队首（前序事件处于退避或租约中时后续版本不出队），绑定 `claim_id`/`worker_id`，并支持同一 `claimId` 在租约有效期内重放返回原租约（到期按新领取处理）；`RecordDelivery` 以 `COALESCE`/指针读取可空租约字段，已送达重复确认稳定返回 `DELIVERED`（不再因 NULL 扫描报 Unknown），仅在状态为 `claimed`、令牌一致、工作者一致且租约未到期时允许登记结果，过期未接管与被接管旧确认均以 `LEASE_EXPIRED` 拒绝。

验证结果：真 PostgreSQL 集成测试 `callback_test.go` 12 项通过（原 8 项全量回归 + 4 项 Q05 回归：同任务投影版本保序阻塞且不同任务不受影响、租约过期未接管确认拒绝且状态不变、首次确认后原凭据重复确认稳定返回 `DELIVERED`、同 `claimId` 重放返回原租约且到期后尝试号递增重领）；`scripts/*.sh` 全部 `bash -n` 通过，`git ls-files -s scripts/` 确认 5 个脚本为 `100755`，旧 `rcs-runtime/.github` 已移除；`gofmt`、`go vet ./...`、`go test ./...`（含真 PG 集成套件）与 `go build ./cmd/...` 全部通过。本机 Docker daemon 不可用，`test-integration.sh`/`test-e2e.sh` 的 Compose 健康门禁待 CI 环境执行；集成套件以 `RCS_TEST_PG_URL` 直连真 PostgreSQL 验证。

## Q03 修复验证记录

2026-12-17 按代码质量评估队列修复 Q03（VDA 5050 订单编码与状态证据）。[internal/vda5050/adapter.go](internal/vda5050/adapter.go) 的 `publishOrder`/`buildOrderMessage` 严格订单编码：基础订单节点/边序号交错连续（node 0 → edge 1 → node 2 → edge 3）、节点与边标识唯一非空、边数须为节点数减一且每条边连接相邻节点（无效/跨节点边拒绝）；续单（`updateIndex > 0`）须同订单 ID、更新号连续（+1）、首节点衔接上一已发布订单末节点（锚点保持原序号且 `released=false`），新增节点/边序号自尾段连续递增并标记已释放；发布成功后记录尾段跟踪，失败不推进。[internal/vda5050/protocol.go](internal/vda5050/protocol.go) 增加 `agvPosition.positionInitialized` 解析。[internal/vda5050/normalize.go](internal/vda5050/normalize.go) 状态归一化：定位有效性按 `positionInitialized` 判定（缺省按旧报文启发式），仅有效定位更新位姿并记录位姿时间，心跳刷新不更新位姿时间、位姿超过新鲜度阈值后快照不再输出；状态报文声明时间作为可信时间做单调校验（回退拒绝）；车辆声明 `orderId` 为空时清除活动订单证据（订单未知）；故障/模式/载荷/动作进度合并保持；执行状态推断在订单未知时返回 `UNKNOWN`。[internal/simulator/vehicle.go](internal/simulator/vehicle.go) 仿真车辆按合规订单构造（节点 0/2、边 1）并在接单时严格校验交错序号与相邻连接，不合规订单记为 `order_bad` 拒绝执行。

验证结果：`internal/vda5050` 单测 8 项全部通过（新增 `TestBuildOrderStrictEncoding` 覆盖交错序号/续单衔接/8 类非法订单拒绝，`TestNormalizePositionTimeAndOrder` 覆盖定位未初始化、定位有效、仅心跳刷新位姿超期、可信时间回退拒绝、订单为空清除活动订单与订单未知推断）；真 PG + 嵌入式 MQTT 集成测试 `TestVDA5050*` 3 项通过（订单请求补充合规边后全链路回归）；仿真器集成测试 13 项与 e2e 进程测试全部通过。`gofmt`、`go vet ./...`、`go build ./cmd/...` 通过。

## Q02 修复验证记录

2026-12-17 按代码质量评估队列修复 Q02（发令许可与现场证据权威校验）。新增 [migrations/core/0013_device_guards.sql](migrations/core/0013_device_guards.sql)：`device_sessions` 增补 `frozen`/`frozen_reason`/`frozen_at`，`command_intents` 建立站点/设备/命令索引。[internal/core/device.go](internal/core/device.go) 改造：`CheckCommandPermit` 在单一权威事务中锁定会话行、发送尝试与命令意图，校验站点归属、会话代次、设备冻结（`DEVICE_FROZEN`）、发送尝试处置状态（`COMMAND_CLOSED`，此前读出字段未使用）、到期时间、命令意图设备绑定与终态（`COMMAND_COMPLETED`）、车辆控制版本（`VERSION_CONFLICT`）、所属调度域冻结（`DOMAIN_FROZEN`）、当前设备快照人工接管/故障/离线（`DEVICE_MANUAL_TAKEOVER` 等）及命令目标资源授权（`RESOURCE_AUTH_MISSING`）；`ReportControlEvent` 将会话代次校验移入事务并锁定会话行（换会话与回执写入串行），序号缺口在提交冻结后返回 `CONTROL_SEQ_GAP`（新会话连接建立新基线时解除冻结，冻结期间现场证据仍可补齐序号）；`applyExecutionEvidence` 绑定命令归属设备、核对执行证据协议引用（冲突返回 `EVIDENCE_MISMATCH`）并保持终态只生效一次；`applyOccupancyEvidence` 以 `FOR UPDATE` 读取既有实占，观测时间回退不推进、旧授权版本不得释放/降级保护（转 `unknown` 并保留较新版本）。

验证结果：真 PostgreSQL 集成测试通过——新增 `TestCommandPermitAuthoritativeGuards`（控制版本/域冻结/人工接管/处置态/协议冲突/命令终态/资源授权/序号缺口冻结与新会话恢复）、`TestOccupancyVersionAndTimeProtection`（旧版本清空转 unknown 保持保护、旧时间不推进、新版本正常清空）、`TestSessionSwitchEvidenceAtomic`（换会话与回执并发下无部分写入：成功则结果与事件同事务落库，否则 `STALE_SESSION` 且无写入）；既有 `device_test.go` 5 项与迁移测试全量回归通过（`schema_migrations` 记录数更新为 16）；`gofmt`、`go vet ./...`、`go build ./cmd/...` 通过。

## Q01 修复验证记录

2026-12-17 按代码质量评估队列修复 Q01（正常进程缺少调度、Lua 与设备编排闭环），把调度、工作流求值、命令下发与证据回传装配进正式入口。新增 [internal/core/worker.go](internal/core/worker.go)：站点调度与命令工作者 `Run` 周期轮询——对活跃调度域做增量调度并把放行任务推进 `ASSIGNED`（`AssignTaskFromGrant` 复核车辆唯一分配归属），随后逐任务按命令意图推进：`WAIT` 本地完成、`UNSUPPORTED` 拒绝，设备步骤登记发送尝试→`CheckCommandPermit` 许可复核→经 `RobotAdapter`/`PeripheralAdapter` 下发；已下发未受理的命令超过重发宽限期后复用同一 `commandId` 递增尝试号重发（现场按协议去重不重复动作）；全部意图收敛后调用 rcs-lua 求值并事务提交下一步（默认流程脚本内置 load → wait → unload 映射），命令失败/拒绝收敛任务失败并释放资源占用。新增 [internal/core/worker_store.go](internal/core/worker_store.go)：任务 ASSIGNED/RUNNING/终态迁移、WMS 投影（dispatch/load/unload/finished）与回调事件同事务、预约释放与资源授权复核置 RELEASED、车辆解绑、后置依赖推进。新增 [internal/devicecore/reporter.go](internal/devicecore/reporter.go)：设备上报客户端（会话登记、状态快照按序上报、执行证据 eventId 去重与未确认重试、会话内 controlSeq 连续避免冻结）。接入进程入口：[cmd/rcs-core/main.go](cmd/rcs-core/main.go) 配置 `RCS_LUA_ADDR` 启动工作者（`RCS_ROBOT_ADDR`/`RCS_PERIPH_ADDR` 可选接适配器），[cmd/rcs-vda5050/main.go](cmd/rcs-vda5050/main.go) 与 [cmd/rcs-periph/main.go](cmd/rcs-periph/main.go) 配置 `RCS_CORE_ADDR` 登记会话并上报状态与终态执行证据；[internal/simulator/vehicle.go](internal/simulator/vehicle.go) 仿真车辆上线发布自动模式初始状态并支持即时动作去重执行与回执，适配器侧补 `DeviceIDs`/`TerminalExecutions`（vda5050/periph）与 `CommandStates`（periph 驱动）。

验证结果：真 PostgreSQL 集成测试通过——新增 `TestWorkerClosesLoadWaitUnloadLoop`（WMS 提交 load → wait → unload，真实调度/许可/命令/证据推进到 `SUCCEEDED`，物理动作 load/unload 各一次且 WAIT 不产生设备动作，命令意图 3 项成功、发送尝试 2 条、工作流步骤 4 步，资源预约清零、授权置 RELEASED、车辆解绑、含 finished 回传事件）与 `TestWorkerResumesAfterRestart`（首个设备命令未回执时停止工作者，重启后新会话代次下同一命令 ID 重发由现场幂等去重，物理动作仍为 load/unload 各一次，任务收敛且资源释放）；全量 `go test ./...`（真 PG，含集成/契约/e2e 111 个顶层 PASS）通过；`gofmt`、`go vet ./...`、`go build ./cmd/...` 通过。

进程级验收补充：新增 [tests/e2e/closed_loop_e2e_test.go](tests/e2e/closed_loop_e2e_test.go) 六服务闭环 e2e（真 PG + 嵌入式 MQTT）——独立二进制装配 rcs-core/rcs-lua/rcs-vda5050/rcs-periph/rcs-api/rcs-simulator，WMS 发布 load → wait → unload，断言任务 `SUCCEEDED`、车辆动作 load/unload 各一次、车辆解绑、资源预约释放与 WMS 回调 finished 入账（禁止夹具替代）；配合修复调度位置基线：[internal/vda5050/normalize.go](internal/vda5050/normalize.go) 位姿 `FrameId` 优先取 VDA 状态 `lastNodeId`（车辆最后已知图节点，缺省回退 mapId），[internal/simulator/vehicle.go](internal/simulator/vehicle.go) 仿真车上线初始状态发布图节点 N1、订单行驶逐节点更新（即时动作保持当前节点）；新增 [tests/e2e/pg_test.go](tests/e2e/pg_test.go) e2e 真 PG 辅助（临时库/真实迁移/连接管理）；全量 `go test ./...`（真 PG，集成 + e2e）通过。

## Q04 修复验证记录

2026-12-17 按代码质量评估队列修复 Q04（传输层 mTLS 与业务权限未完整衔接），把证书身份、角色矩阵、设备组授权、关键审计可靠性与外部身份绑定落地。新增 [internal/platform/peer.go](internal/platform/peer.go)：`PeerIdentity` 从 gRPC 对端证书提取调用方身份（CN→principal、首个 OU→角色），`CheckPeerRole` 方法级角色矩阵（明文无证书放行兼容、证书身份角色不在允许集合权限拒绝），`TLSEnforced` 读取 `RCS_TLS_REQUIRE`；[internal/platform/tls.go](internal/platform/tls.go) 强制模式——`RCS_TLS_REQUIRE=1` 时未配置证书启动报错（生产私网强制可验证身份）。新增 [migrations/core/0014_device_auth.sql](migrations/core/0014_device_auth.sql)：`device_sessions` 增补 `peer_principal`/`peer_role`。[internal/core/service.go](internal/core/service.go) 方法级角色核验：TaskControl/CallbackOutbox 仅 `wms`、DeviceEvents 仅 `robot`/`periph`、ReleaseActivation 仅 `map`、OpsStatus 允许 `wms`/`ops`；`checkDeviceAccess` 按设备会话登记身份核验（同站点错误设备组拒绝 `DEVICE_ACCESS_DENIED`）。[internal/core/device.go](internal/core/device.go) `StartDeviceSession` 记录调用方传输身份、新增 `GetDeviceSessionPeer`；[internal/lua/service.go](internal/lua/service.go) 仅 `core` 角色、[internal/maps/service.go](internal/maps/service.go) 仅 `wms`、[internal/vda5050/adapter.go](internal/vda5050/adapter.go) 仅 `core`、[internal/periph/adapter.go](internal/periph/adapter.go) 允许 core/wms/robot/periph。关键审计同事务（Q04 审计可靠）：[internal/core/audit.go](internal/core/audit.go) `recordAuditTx`，[internal/core/store.go](internal/core/store.go) `SubmitTask`/`SubmitBatch`/`ControlTask` 与 [internal/core/activation.go](internal/core/activation.go) `ActivateRelease` 在业务事务内写审计（业务提交则审计必在、审计失败整体回滚），服务层移除事后独立写入。[internal/api/handler.go](internal/api/handler.go) 把已认证 `ClientId` 绑定为 `BusinessActor.principalId` 传核心；[internal/maps/http.go](internal/maps/http.go) 布局接收支持 `RCS_MAP_LAYOUT_TOKEN` Bearer 鉴权（配置后无/错令牌 401）。

验证结果：新增 [internal/platform/tls_test.go](internal/platform/tls_test.go) `TestTLSConfigParsing`（强制模式未配置报错）与 `TestPeerIdentityFromTLS`（证书 CN/OU 提取为 principal/角色）；新增 [tests/integration/auth_test.go](tests/integration/auth_test.go) 5 项真 PG 用例——`TestQ04CoreRoleMatrix`（wms 受理成功、robot 受理/设备查询角色拒绝、wms 调用设备事件拒绝、受理审计操作者落库）、`TestQ04DeviceGroupIsolation`（A 适配器登记会话上报成功，B 适配器同一设备上报/回执 `DEVICE_ACCESS_DENIED`）、`TestQ04AuditSameTransaction`（审计表删除后受理整体回滚、无任务/Outbox 写入）、`TestQ04LayoutTokenAuth`（配置令牌后无/错令牌 401、正确令牌放行）、`TestQ04GatewayBindsActor`（网关把 ClientId 绑定为操作者身份传核心）；迁移测试记录数更新为 17；全量 `go test ./...`（真 PG，160 个顶层 PASS）通过；`gofmt`、`go vet ./...`、`go build ./cmd/...` 通过。

## Q06、Q07 修复验证记录

2026-12-17 按代码质量评估队列修复 Q06（激活制品查验与首次发布竞争、制品授权签名）与 Q07（首次并发受理裸错误）。Q07：[internal/core/store.go](internal/core/store.go) `SubmitTask`/`SubmitBatch` 唯一约束竞争（`ErrClassUnique`）时回滚并以新事务重读，进入同参重放或异参冲突分支（不再向上抛裸数据库错误）；受理事务区分无激活/策略版本与查询失败（查询失败整体拒绝）。Q06：[internal/core/activation.go](internal/core/activation.go) `ActivateRelease` 事务内先取站点级 advisory 锁（`pg_advisory_xact_lock(hashtext('rcs-activate:'||siteId))`），空站点首次并行激活也串行化切换，无覆盖丢失；[internal/maps/release.go](internal/maps/release.go) `VerifyReleaseArtifacts` 激活前制品内容查验（读取清单制品核对长度与 SHA-256，缺失/内容不符拒绝）；制品读取授权改为 HMAC 签名绑定（`MakeReadGrant` 用 `RCS_MAP_GRANT_SECRET` 签发 `siteId|deviceId|releaseId|artifactId|sha256|expiry|hmac`，`validateReadGrant` 校验签名与字段绑定含设备主体 + 过期拒绝，未配置密钥兼容旧未签名格式），`FetchReleaseArtifact` 同时校验调用方证书身份与授权设备绑定（Q04 peer）；[internal/maps/config.go](internal/maps/config.go) 增 `RCS_MAP_GRANT_SECRET`，[cmd/rcs-map/main.go](cmd/rcs-map/main.go) 传入服务；MapRelease 角色范围扩展为 wms/robot/periph（车端适配器读取制品）。

验证结果：新增 [tests/integration/q06q07_test.go](tests/integration/q06q07_test.go) 6 项真 PG 用例——`TestQ07ConcurrentFirstSubmitSameParams`（并发同键同参：CREATED+REPLAYED，任务/初始 Outbox 事件/受理审计各一份）、`TestQ07ConcurrentFirstSubmitConflictParams`（并发同键异参：CREATED+IDEMPOTENCY_CONFLICT 且仅一份任务）、`TestQ07ConcurrentFirstBatch`（并发同批次键：一份批次、组内任务各一份）、`TestQ06VerifyArtifactsRejectsMissingAndMismatch`（缺失制品 ARTIFACT_NOT_FOUND、长度不变内容不符 ARTIFACT_DIGEST_MISMATCH）、`TestQ06FirstActivationConcurrent`（空站点首次并行激活串行化、生效指针唯一、无 pending 残留）、`TestQ06SignedGrantDeviceAndExpiry`（错误主体 READ_GRANT_MISMATCH、过期 READ_GRANT_EXPIRED、伪签名 READ_GRANT_INVALID、合法授权读取成功）；既有发布/受理/迁移测试全量回归通过；全量 `go test ./...`（真 PG，167 个顶层 PASS）通过；`gofmt`、`go vet ./...`、`go build ./cmd/...` 通过。

## Q11 修复验证记录

2026-12-17 按代码质量评估队列修复 Q11（仿真断言可能掩盖 WMS 重复入账或错误合并）。[internal/simulator/wmsserver.go](internal/simulator/wmsserver.go) 回调接收端把业务接收唯一键与状态统计分开：去重改为以回调流水（ClientId+ReqId）为键（V2.13 契约去重约定，同流水重投保持一次入账），新增 `StatusCounts` 按任务+状态独立计数（同状态不同流水分别入账），`flow` 记录真实回调流水；[internal/simulator/scenario.go](internal/simulator/scenario.go) `callback_dedup` 场景同步修正为同流水重投一次入账 + 同状态不同流水分别入账。

验证结果：新增 `TestQ11CallbackDedupByFlow`（同流水重投 bookings=1/deduped=1、同状态不同流水分别入账、状态统计 T-1 两次 T-2 一次、同任务不同状态分别计数）；既有 `TestSimCallbackFailThenOK`/`TestSimCallbackDedup` 按新语义回归（回调失败 3/2/1、去重 2/1/3）与 `TestSimWMSCallbackClosedLoop` 真核心闭环全部通过；全量 `go test ./...`（真 PG）通过；`gofmt`、`go vet ./...`、`go build ./cmd/...` 通过。

## Q12 修复验证记录

2026-12-17 按代码质量评估队列修复 Q12（地图草稿浏览器往返可能改变交通数据）。[internal/api/ui_html.go](internal/api/ui_html.go) 地图编辑器前端：新增 `numOr` 保留显式 0 容量（节点 `waitingCapacity` 与冲突组 `capacity` 在收集/读取两侧不再被 `|| 1` 覆盖成 1，仅 undefined/null/空串取缺省 1），新增 `txt` 统一 HTML 文本转义（路网点/冲突组下拉选项用安全文本，防节点/组 ID 拼接 innerHTML 注入）。

验证结果：新增 `TestQ12EditorZeroCapacityAndSafeText`（断言收集/读取两侧 numOr 保留 0、页面无 `waitingCapacity || 1`/`capacity || 1` 旧逻辑、下拉选项 txt 转义）；既有 D16 管理路由与编辑器界面测试全部通过；全量 `go test ./...`（真 PG）通过；`gofmt`、`go vet ./...`、`go build ./cmd/...` 通过。

## Q08 修复验证记录

2026-12-17 按代码质量评估队列修复 Q08（调度容量计算仍停留在轮次快照及局部事务）。[internal/core/commit.go](internal/core/commit.go) 容量完整核算：`activeResourceCapacity` 现场未登记占用与已有预约共存时也计 1（不再只在预约合计为零时加算），同资源已有 OCCUPIED/UNKNOWN 预约时避免与物理实占重复计数；`CommitFirstSegment`/`CommitChargingReservation` 资源父行改用 `ON CONFLICT DO NOTHING` 幂等创建（Q08 首次资源并发只保留一行父行，败方得到干净的 VERSION/CAPACITY_CONFLICT 而非裸数据库错误），首次与既有资源统一走容量复核（含等待点），不再跳过首次登记的容量检查；`CommitCoordinator.Submit`/`SubmitCharging` 先占冲突键再占工作槽（同一热键等待不堵工作槽，工作槽仅覆盖实际 DB 提交段）。

验证结果：新增 [tests/integration/q08_test.go](tests/integration/q08_test.go) 2 项真 PG 用例——`TestQ08UnregisteredOccupancyWithReservations`（容量 2 资源预约+实占共存后第二放行 `CAPACITY_CONFLICT`）、`TestQ08FirstTimeResourceConcurrent`（无父行新资源两个并发放行恰一成功、败方干净版本/容量冲突、父行与有效预约各一份不超授）；既有 D14/D15 调度/交通/策略/充电用例全量回归通过；全量 `go test ./...`（真 PG）通过；`gofmt`、`go vet ./...`、`go build ./cmd/...` 通过。

锁表回收与热键压测补充：[internal/core/commit.go](internal/core/commit.go) `CommitCoordinator` 冲突键锁表由惰性创建改为引用计数 + 无等待回收（排队者先注册引用，释放后无持有者且无排队等待时删除条目，长期运行锁表有界）；新增 [internal/core/commit_test.go](internal/core/commit_test.go) 并发占放回归单测（多键与单热键高频竞争，锁表回收为空，`-race` 通过）；新增 `TestQ08HotKeyConcurrent`（12 任务经协调器争用容量 1 资源：记录 SQL 事务数（pg_stat_database 增量）与排队+提交时延分布，恰一成功、授权版本仅推进一次、有效预约恰一份且无裸数据库错误）；全量 `go test ./...`（真 PG）通过。

## Q10 修复验证记录

2026-12-17 按代码质量评估队列修复 Q10（业务持久化接口暴露 PostgreSQL 语义，收敛第一步）。[internal/store/db.go](internal/store/db.go) `ErrNoRows` 改为适配层独立哨兵（不再直接关联 pgx.ErrNoRows），新增 `ErrCommitUnknown` 提交结果未知哨兵，`Classify` 按适配层哨兵归类无行错误；[internal/store/postgres/postgres.go](internal/store/postgres/postgres.go) 新增 `rowWrapper` 把驱动无行错误转换为 `store.ErrNoRows`（连接池与事务、连接包装三条 QueryRow 路径），`txWrapper.Commit` 把连接类提交错误映射为 `ErrCommitUnknown`（序列化/死锁等可确认未提交的错误原样返回）；[internal/core/store.go](internal/core/store.go) `SubmitTask`/`SubmitBatch` 提交应答中断（ErrCommitUnknown）时重查确认——已提交则下一轮同参重放、未提交则重试受理；[internal/core/commit.go](internal/core/commit.go) `CommitFirstSegment` 提交应答中断时重查幂等预约返回 `AlreadyCommitted`。

验证结果：新增 [internal/store/postgres/postgres_test.go](internal/store/postgres/postgres_test.go) 单测（桩驱动）——`TestQ10ErrNoRowsDecoupled`（哨兵独立于 pgx、rowWrapper 转换无行错误与非无行错误透传、成功扫描 nil）、`TestQ10CommitUnknownMapping`（连接类提交错误映射 `ErrCommitUnknown`、序列化类原样返回、成功 nil）；`dbconfig_test.go` 错误类别转换按适配层哨兵回归；全量 `go test ./...`（真 PG，含受理/资源/续投/迁移共用契约）通过；`gofmt`、`go vet ./...`、`go build ./cmd/...` 通过。

仓储抽取补充（方言入引擎第一步）：新增 [internal/store/repository.go](internal/store/repository.go) 执行域领域仓储接口（`TaskAdmissionRow`/`DestinationBacklog` 行视图与受理幂等锁查、回传积压、资源/等待点容量、制品激活五类查询）与 [internal/store/postgres/repository.go](internal/store/postgres/repository.go) 实现（SQL 方言收口适配器，编译期接口断言）；[internal/core/store.go](internal/core/store.go)/[internal/core/activation.go](internal/core/activation.go)/[internal/core/audit.go](internal/core/audit.go)/[internal/core/commit.go](internal/core/commit.go)/[internal/core/handoff.go](internal/core/handoff.go) 相应移除原生 SQL 改经 `store.Repository` 调用（`NewStoreWithDB` 校验适配器实现仓储契约）；行为不变由既有受理幂等、容量核算、激活读取、Outbox 积压与交接用例覆盖，全量 `go test ./...`（真 PG，集成 + e2e）通过。

仓储抽取补充（方言入引擎第二步）：`store.Repository` 追加受理/回传写路径——`InsertTask`（任务+有序动作）、`InsertTaskDependency`（依赖列参与主键以空串写入，不能为 NULL）、`WriteTaskOutboxEvent`（状态回传事件与业务同事务）；postgres 适配器承载对应 SQL（`nullableString` 收口适配器侧）；[internal/core/store.go](internal/core/store.go)/[internal/core/worker_store.go](internal/core/worker_store.go) 的 `insertTask`/`insertDependencies`/`writeTaskEvent` 改为 Store 方法并委托仓储；受理幂等/批次/控制/Worker 集成用例回归通过。

## §4.1 可维护性与错误映射收尾

2026-12-17 按评估文档 §4.1 建议推进遗留项。**大函数拆分（保留事务所有权与锁序）**：[internal/core/scheduler.go](internal/core/scheduler.go) `BuildSnapshot` 按查询边界拆六个分段加载器（调度域/任务/车辆含交接与设备状态/图边与缺省资源/资源父行/预约实占充电桩归约），组装与冲突组索引留在主函数；[internal/core/workflow.go](internal/core/workflow.go) `CommitWorkflowStep` 提取提交前校验编码（`workflowCommitPayload` 纯函数）、检查点写入（`upsertWorkflowCheckpoint`）与命令意图写入（`insertWorkflowCommandIntent`）；新增 [internal/core/workflow_test.go](internal/core/workflow_test.go) 单测（校验拒绝与规范化 JSON 编码）。**错误映射业务化（减少 Unknown 返回网关）**：新增 [internal/core/errormap.go](internal/core/errormap.go) `wrapStoreErr` 服务层兜底把适配层错误类别映射为明确业务状态码与中文原因（NotFound/Unavailable/AlreadyExists/VersionConflict/ResultUnknown/兜底 Internal），业务错误原样透传；rcs-core 服务层 18 个 RPC 入口统一包装；[internal/store/db.go](internal/store/db.go) `Classify` 补充网络层错误（net.Error）归类存储不可用（不依赖驱动类型）；新增 [internal/core/errormap_test.go](internal/core/errormap_test.go) 类别映射单测与 `dbconfig_test.go` 网络错误用例。

验证结果：`BuildSnapshot`/`CommitWorkflowStep` 拆分后调度/交通/策略/充电/Lua/Worker 集成用例全量回归通过；错误映射后受理/控制/设备/Outbox/运维集成用例回归通过；`gofmt`、`go vet ./...`、`go build ./...` 与全量 `go test ./...`（真 PG，集成 + e2e）通过。

## 22 控制台处置与权限（Q9–Q12）

2026-12-19 落地 22 控制台处置与权限契约。**契约**：新增 [console.proto](../rcs-architecture/proto/rcs/v1/console.proto) 的 `ConsoleOps` 服务（预览/确认重投、回传与证据查询、异步导出与下载、派发门禁复核），经 `scripts/generate-proto.sh` 重新生成 `internal/gen/rcsv1`，未手改生成物。**核心**：[internal/core/console.go](internal/core/console.go) 实现站点/角色/动作码三层授权（读 wms/ops、写仅 wms，授权表不可读 fail-closed）、Q9 一次性确认令牌与 `operationId` 幂等重投（复用原 `ReqId/ReqTime/Payload`，只把 Outbox 置回 PENDING）、Q11 证据只读与导出受理、Q12 复核受理；[internal/core/console_store.go](internal/core/console_store.go)/[console_evidence_store.go](internal/core/console_evidence_store.go) 承载授权、幂等台账、令牌、分页证据与导出/复核存储；[internal/core/console_mask.go](internal/core/console_mask.go) 统一凭据省略、令牌引用与载具号脱敏；[internal/core/console_worker.go](internal/core/console_worker.go) 异步生成 JSONL/CSV 制品并执行六项只读门禁检查。**网关**：[internal/api/console.go](internal/api/console.go) 挂载 `/api/v1/sites/{siteId}/callback-events*`、`/evidence/*`、`/evidence-exports*`、`/dispatch-reevaluations*`，独立令牌集 `RCS_API_CONSOLE_TOKENS`（`token:siteId` 或 `token:siteId:principalName`；未配置主体时回退令牌哈希身份；未配置令牌 503 `CONSOLE_DISABLED`），运维/策略令牌 401，动作无授权 403，错误信封统一带 `requestId` 并保留 `X-Request-Id`，`retryAfterMs` 透传 `Retry-After`。**迁移**：[migrations/core/0022_console_ops.sql](migrations/core/0022_console_ops.sql) 新增 `console_grants`/`console_operations`/`console_confirmation_tokens`/`callback_resend_operations`/`evidence_exports`/`dispatch_reevaluations` 并为 Outbox 增补人工重投与最近投递结果列；先迁移后换二进制，回滚步骤见文件头。**D18 联动**：[internal/ha/state.go](internal/ha/state.go) 新增 `console.read/resend/export/reevaluate` 四类受控操作，`WRITE_PAUSED` 放行读/重投/导出、拒绝复核，`STANDBY`/`RECONCILING`/无租约拒绝全部控制台操作。Q12 `SATISFIED` 不改任务状态，`TASK_PAUSED` 复核通过后不自动恢复，调度器保持唯一派发决策；导出制品本期用 `bytea`（并发 2、20 万行上限），对象存储列为下版项。

验证结果：新增 [tests/integration/console_test.go](tests/integration/console_test.go) 真 PG 用例——Q9 幂等重放/异参 `IDEMPOTENCY_CONFLICT`/一次性令牌 `CONFIRMATION_STALE`、顺序冲突预览与确认拒绝、核心与 HTTP 双层无权限 403（运维令牌 401）、导出生成/下载与 `evidence.export`/`evidence.export.completed`/`evidence.export.download` 三段审计、Q12 受理后 `STILL_BLOCKED` 与终态拒绝、`WRITE_PAUSED` 下 Q9/Q11 可用而 Q12 `503 SITE_NOT_READY`；新增 [internal/core/console_test.go](internal/core/console_test.go) 脱敏/摘要/校验/门禁决策单测与 [internal/ha/console_ops_test.go](internal/ha/console_ops_test.go) 模式矩阵单测。`gofmt`、`go vet ./...`、`go test ./...`（真 PG 集成 + e2e + HA）、`go build ./...`、`scripts/check-generated.sh` 全部通过。

### 2026-12-19 端到端缺陷修复

针对端到端测试的 1 个 P0 与 3 个契约偏差修复：**导出并发上限**在 `CreateEvidenceExport` 事务内先取站点级 `pg_advisory_xact_lock(hashtext('rcs-console-export:'||siteId))`，把 `count(*)` 与 `INSERT` 放进同一临界区，第三个并发请求稳定返回 `429 BACKPRESSURE`。**禁止字段**检查改为在严格解码前递归遍历请求 JSON，`force/override/clearUnknown/markFree/skipEvidence/payload` 在顶层或任意嵌套层均返回 `400 PAYLOAD_OVERRIDE_FORBIDDEN`。**预览 ReqTime** 与回传工作者统一走 [internal/platform/wms_time.go](internal/platform/wms_time.go) 的 V2.13 格式（UTC、无时区后缀、最多 7 位小数秒），预览值即 WMS 实际收到值。**回归用例**新增 `TestConsoleExportConcurrencyLimit`（3 并发仅 2 受理、库内活跃导出恰 2）、嵌套 `target.force` 400 断言、预览 ReqTime 与实发格式一致断言。`gofmt`、`go vet ./...`、`go test ./...`（真 PG 集成 + e2e + HA）、`go build ./...`、`scripts/check-generated.sh` 全部通过。

### 2026-12-19 F3 证据白名单收口

证据详情与导出从“只过滤凭据键”升级为按已知结构递归白名单：[console_mask.go](internal/core/console_mask.go) 为 `CallbackEvent`/`TaskView`/`HandoverResult`/`Issue`/`VersionSet`/资源命令及三类导出记录定义 schema，未知嵌套字段（含数组元素内）直接丢弃；凭据字段始终省略、令牌引用 `****`、载具号前 2 后 2，契约字段不因白名单遗漏。新增真库用例 `TestConsoleEvidenceNestedWhitelist`（详情与 CALLBACK/COMMAND 导出 ndjson 均不出现 `unknownNested`/`deepUnknown`/数组内未知对象，同时保留 `taskId/state/reason/blockedByTaskIds/carrierNos` 掩码与命令 `orderId/orderUpdateId/actionId`）及纯函数白名单单测。`gofmt`、`go vet ./...`、`go test ./...`、`go build ./...`、`scripts/check-generated.sh` 全部通过。

### 2026-12-19 验收缺陷修复

按验收结论修复后端四项。**部署可用性**：新增 [scripts/seed-console-grants.sh](scripts/seed-console-grants.sh) 幂等授权初始化（`INSERT ... ON CONFLICT DO UPDATE`，默认授予 `callback.read/callback.resend/evidence.read/evidence.export/dispatch.reevaluation.read/dispatch.reevaluate` 六类动作码，可传自定义动作；不读取也不打印令牌），配套 [deploy/console-ops.env.example](deploy/console-ops.env.example) 与 [doc/22控制台上线授权.md](doc/22控制台上线授权.md)，说明 `RCS_API_CONSOLE_TOKENS` 配置格式、授权/回收 SQL、验证请求与上线顺序。**Q12 门禁**：[console_worker.go](internal/core/console_worker.go) 新增 `RESOURCE_OWNERSHIP`（任务活跃预约与任务/占用设备车辆一致性，缺失 `RESOURCE_OWNER_MISSING`、无法判定 `RESOURCE_OWNER_UNKNOWN`、不一致 `RESOURCE_OWNER_MISMATCH`）与 `HANDOVER_SEQUENCE`（除最后一步外各步最新交接必须 CONFIRMED，缺失 `HANDOVER_PRIOR_MISSING`、未确认 `HANDOVER_PRIOR_UNCONFIRMED`）；证据缺失一律归 `UNKNOWN` 并进入 `STILL_BLOCKED`，`checks[].reason` 给出原因码，不再误判 `SATISFIED`。**Q11 字段与完整性**：[console_evidence_store.go](internal/core/console_evidence_store.go) 交接查询 JOIN `tasks`，`confirmedLoadPointId` 取确认交接的真实 `to_point_id`、`carrierNosMasked` 取 `tasks.program->'carrierNos'` 并掩码；`maskedFields` 改为按实际发生的脱敏计算（仅交接含载具号时返回 `carrierNos`）；`DownloadEvidenceExport` 下发前重算 SHA-256，不符返回 `ARTIFACT_DIGEST_MISMATCH`；三个列表响应新增 `pageSize`/`hasMore`（`console.proto` 重新生成），HTTP 侧 `limit` 作为 `pageSize` 别名，并修复多读一条导致游标跳条的问题。**503 错误质量**：[internal/api/admin.go](internal/api/admin.go) 的 `writeErr` 对 503/DeadlineExceeded 统一补 `reason`（缺省 `DEPENDENCY_UNAVAILABLE`），`msg` 按 reason 映射为对外文案，不再透出内部 gRPC 地址与端口；`Internal`/`DataLoss` 亦改为通用文案并保留 `requestId`。新增真库用例 `TestConsoleReevaluationGateEvidence`（SATISFIED / `RESOURCE_OWNER_MISMATCH` / `HANDOVER_PRIOR_UNCONFIRMED`）、[internal/api/admin_err_test.go](internal/api/admin_err_test.go)（503 脱敏、`SITE_NOT_READY` 保留、`limit` 别名），并扩充 `TestConsoleOrderConflict`（分页）与 `TestConsoleExportAudit`（真实确认点/掩码载具号/`maskedFields`/篡改制品拒绝）。`gofmt`、`go vet ./...`、`go test ./...`、`go build ./...`、`scripts/check-generated.sh` 全部通过。

**HTTP 下载摘要预检顺序**：[internal/api/console.go](internal/api/console.go) 的 `consoleDownloadExport` 先预读流首块，核心的 `ARTIFACT_DIGEST_MISMATCH` 在写响应头前转成 `500` 错误信封（带 `reason` 与 `requestId`），只有摘要一致才写 `Content-Type`/`Content-Disposition` 并流式输出，不再出现“先 200 后空响应”。新增 HTTP 层用例 `TestConsoleDownloadHTTPDigestMismatch`（正常制品 200 有内容；篡改制品非 200 且 `reason=ARTIFACT_DIGEST_MISMATCH`、带 `requestId`）。

## CI 分层门禁验证记录

2026-12-22 在 `ci/layered-gates`（基线 `origin/master` `d6d3e9d`）落地分层门禁与合批回归。PR 快层本地等价命令实测（Go 与 npm 缓存预热后）：`gofmt -l` 1s、`build-web.sh` 6s、`check-generated.sh` 4s、`go vet ./...` 21s、`go build ./cmd/...` 10s、`go test ./internal/... ./tests/contract/...` 19s，合计 61s；CI 冷缓存时主要多出 Go 模块与 npm 依赖下载。全量层保持真实 PostgreSQL 17.12 集成 + 多进程 e2e，触发改为 `push` 到 `master`、`schedule`（UTC 18:30 / 北京 02:30）、`workflow_dispatch` 与 PR `full-ci` 标签，PR 默认不再付全量成本。

PostgreSQL 口径核对：`deploy/compose.dev.yaml`、`scripts/test-integration.sh`、`scripts/test-e2e.sh` 三处同为 17.12（后两者改为从 compose 读取镜像标签并断言 `17.12`，漂移即失败），本次核对未发现版本偏差。沙箱无 Docker 且未设置 `RCS_TEST_PG_URL` 时由 embedded-postgres 16.4 兜底，属环境限制，未据此改动测试逻辑；真 PG 17.12 由 CI 全量层与 `test-integration.sh` 覆盖。

`scripts/test-affected.sh` 已在副本仓库按 `internal/core/policy`、`internal/lua`、`tests/contract`、`internal/store`、工程外文档、无 Go 包目录等场景逐条验证：可归属包精确到最近 Go 包并补齐反向依赖，共享路径与推断失败均退回全量单测。

2026-12-22 合批后全量层去重（基线 `origin/master` `794e827`）：`构建与单元测试` 原用 `go test ./...`，`tests/integration` 在该步用 embedded-postgres 又跑一遍（CI 约 203s），紧接着 `依赖健康与集成门禁` 再用 compose（PostgreSQL 17.12 + redis + mosquitto）在真库上跑一遍（约 228s），同一套集成用例付两次成本。现将单元/契约范围收敛为工作流级 `UNIT_TEST_PKGS`（`./internal/... ./tests/contract/...`），快层 `fast` 与全量层该步骤共用同一份定义；该步骤命令改为 `go vet ./...`、`go test $UNIT_TEST_PKGS ./tests/ha/...`、`go build ./cmd/...`，即只额外挂 `tests/ha`（进程内 embedded-postgres，不依赖编排，保留原有覆盖）。`tests/integration` 与 `tests/e2e` 只由各自的 compose 门禁各跑一次；`go vet ./...` 仍覆盖这两个被排除的包，编译问题不漏检。本地等价实测（Go 依赖缓存预热、`go test -count=1`）：旧命令 `go vet ./... && go test ./... && go build ./cmd/...` 393s（其中 `tests/integration` 328.5s、`tests/e2e` 20.2s、`tests/ha` 36.7s），新命令 83s（`tests/ha` 33.4s），单次全量层减少约 310s；按 CI 实测口径（集成 203s）预计 master 合批反馈缩短约 3.5 分钟。
