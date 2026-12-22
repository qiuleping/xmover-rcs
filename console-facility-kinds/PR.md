# feat(console): 设施投影支持 elevator/cargoLift，并带出平台持货态

## 背景

控制台设施清单按 `action_type` 前缀推导 kind，原先只识别
`gate.% / lift.% / conveyor.% / charger.%`。新增的 `elevator.*` 与 `cargoLift.*`
动作在运营台完全不可见；同时货物提升机的平台持货（无车持有）没有投影出口，
设施视图只显示占用为空/空闲。

本 PR 只改只读投影：不引入写路径，不改 `wait_edges` 与预约表结构。

## 改动

### 1. kind 推导统一到 periph 口径

- `internal/periph/config.go`
  - 新增 `FacilityKindFromAction(actionType)`：基于既有 `canonicalKind` 取前缀，
    `lift`/`elevator` → `ELEVATOR`，`cargoLift` → `CARGO_LIFT`，
    `gate`/`conveyor`/`charger` 保持原类别；未知前缀返回 `ok=false`。
  - 新增 `FacilityKindPrefixes(kind)`：给出某个运营台 kind 对应的动作前缀集合
    （ELEVATOR 同时含 `lift`/`elevator`），供只读筛选下推，避免 SQL 与 Go 各写一份映射。
- `internal/core/console_read_store.go`
  - 设施 CTE 的资源集合、最近动作 LATERAL、未决动作查询全部补
    `elevator.%` 与 `cargoLift.%`。
  - kind 不再由 SQL CASE 输出，改由 Go `facilityKindOf` 按 periph 口径推导；
    未知前缀一律回落 `RESOURCE`。
  - kind 筛选下推到 `last_action_type` 前缀（前缀集合来自 periph）；
    `RESOURCE` 保持“非充电桩设施”的旧语义，`UNKNOWN` 保持空集。
- `internal/core/console_read.go`
  - 接受 `ELEVATOR`、`CARGO_LIFT`；`LIFT` 作为兼容筛选别名归一为 `ELEVATOR`，
    输出不出现两个电梯类。

### 2. 提升机平台持货可见

- `rcs-architecture/proto/rcs/v1/console.proto`（只增只读字段）
  - `FacilityView.holdState = 16`：`''`/`CARGO_HELD`。
  - `FacilityView.holdVehicleId = 17`：持货车辆；`CARGO_HELD` 下为空即无车持有。
  - `FacilityView.holdCargoTransferId = 18`：持货运输单，平台持货的可追溯身份。
  - `kind` 与未决动作注释同步新前缀。
- `internal/core/console_read_store.go`
  - 新增只读 LATERAL：从 `rcs_core.resource_reservations` 读取有效窗口内、
    未释放的预约，优先 `hold_state='CARGO_HELD'`、其次无车预约；
    `hold_state`/`vehicle_id`/`cargo_transfer_id` 直接投影，不写回。
- `internal/gen/rcsv1` 与 `scripts/rcs-v1.pb` 由 `scripts/generate-proto.sh` 重新生成。

### 3. 控制台前端同步

- `web/console/static/assets/pages/fleet.js`
  - kind 筛选：`LIFT` 替换为 `ELEVATOR`，新增 `CARGO_LIFT`。
  - kind 徽标色调补 `ELEVATOR`/`CARGO_LIFT`。
  - 设施列表“占用 / 持有”列与详情抽屉展示持有态：
    `CARGO_HELD` + 无车 → “平台持有（无车）”；有车 → “持货 · 车辆 X”。
  - 未决动作说明补新前缀。

## 验证

环境：Go 1.27.5；PostgreSQL 由测试用 embedded-postgres 启动；
protoc 25.1 + protoc-gen-go v1.34.2 + protoc-gen-go-grpc 1.6.1。

```
gofmt -w <改动文件>
go vet ./internal/core/ ./internal/periph/ ./internal/api/
go build ./...
go test ./internal/...          # 全部 ok
go test ./tests/contract/       # ok
go test ./tests/integration/ -run 'TestConsole' -count=1 -timeout 20m
                                 # ok（36.5s，含新增用例）
scripts/check-generated.sh      # 生成检查通过 + 前端产物两次构建哈希一致
```

新增/更新用例：

- `internal/periph/periph_test.go::TestFacilityKindFromAction`
  - `gate.`/`lift.`/`elevator.`/`cargoLift.`/`conveyor.`/`charger.` 前缀映射；
  - `unknown.open`、`cargo_lift.move`、无前缀、空串均不误判。
- `internal/core/console_test.go::TestFacilityKindOf`
  - 三种电梯/提升机前缀映射到 `ELEVATOR`/`ELEVATOR`/`CARGO_LIFT`；
  - 未知前缀回落 `RESOURCE`，充电桩主数据优先。
- `tests/integration/console_read_e2e_test.go::TestConsoleReadFacilityKindsAndCargoHold`
  - `lift.`/`elevator.`/`cargoLift.`/未知前缀四类资源的 kind 断言；
  - `hold_state='CARGO_HELD'`、`vehicle_id IS NULL`、`cargo_transfer_id='CT-1'`
    在设施视图原样可见；
  - `kind=LIFT` 归一为 `ELEVATOR` 返回 2 条，`kind=CARGO_LIFT` 只返回提升机。
- 既有 `TestConsoleReadFacilitiesResourcesWaitingGraph` 的 `LIFT` 断言更新为 `ELEVATOR`。

## 数据与契约说明

- 只读：本 PR 在 `console_read_store.go` 中只增加 `SELECT`，没有 `INSERT/UPDATE/DELETE`。
- 未改 `wait_edges`、`resource_reservations` 表结构；持有态读取 0032 迁移已有的
  `hold_state` / `cargo_transfer_id` / `vehicle_id`。
- `console.proto` 只新增只读字段与注释，不新增 RPC。
- 生成物由脚本重建，`check-generated.sh` 通过。由于本机 protoc-gen-go 使用的
  Go 注释格式较新，`console.pb.go` 等生成文件包含格式性空行差异，属工具链输出，
  非手改。

## Head

```
3d82cfaa6c829ae80d8339e3065f2ca478a88a11
```

分支：`trae/agent-b15f30b2bc97d80d`（基于 master `838605a`）
Bundle：`console-facility-kinds.bundle`（`git bundle verify` 需要 master `838605a`）
