# cargoLift（货物提升机）对调度的影响预研

- 状态：预研结论，**不含实现、不改代码**（本文件是唯一产物）
- 日期：2026-12-22
- 依据：[24 WCS 外设协议与 RCS 适配开发方案](../rcs-architecture/24WCS外设协议与RCS适配开发方案.md) §1/§2.3/§8/§11/§12（P-31–P-34、P-43）；[25 V1.2 范围基线与验收口径](../rcs-architecture/25V1.2范围基线与验收口径.md) V12-D1/D2/D3、§2.1 N15-7、§5.2、§7；[03 统一资源交通与地图](../rcs-architecture/03统一资源交通与地图.md) §2/§3/§4；[09 WMS 对接与 V2.13 映射](../rcs-architecture/09WMS对接架构与V2.13映射.md) §3
- 代码基线：`rcs-runtime` 现有实现（`internal/core`、`internal/periph`、`internal/simulator`、`migrations/core`）
- 结论口径：**软件已验收 / 站点已签收** 两段式，本文只给软件侧的调度影响分析

---

## 0. 结论摘要

1. **不需要新增"段类型"，但必须新增"无车持有"的资源维度。** 现有 segment 模型（`order_authorization`，`order_key=RO-<task>-<step>-sN`）的不变量是"一段 = 调度图一条有向边 + 绑定一台已分配任务的车辆 + 起点来自可信位姿"；货物提升机段是**平台持货、无车、无图边**，塞进该模型会直接破坏这三条不变量。正确做法是把跨层货物拆成**两条车辆腿（各自完整复用现有段模型）+ 一个跨任务的货物持有体（cargoTransfer）**。
2. **最大风险不在路径规划，而在任务边界。** 现模型是"1 任务 = 1 车 = 1 流程"（任务唯一键、`vehicles.assigned_task_id`、默认工作流单车辆入参），而 cargoLift 一段货要走两台车。这是改动面最大、最容易伤到 R04 订单真实性与 WMS 回传口径的一项。
3. **死锁风险集中在三处**：① 源车放货后出口通道未预授权，`moveTrigger=ON_EXIT` 的平台被物理卡住（"平台有货但不移动"）；② 平台货物由 cargoTransfer 持有、`wait_edges` 的阻塞者语义只有 task/vehicle，**这类阻塞在死锁检测里不可见**；③ 目标车未分配/未到位时，核心可能在等一个永远不会到的条件（订单编译要求可信起点位姿）。
4. **与 `lift` 的互斥有三种现场情形，代码不能自己猜**：井道独立/同层站台共享/同井道。现有"冲突组"只挡 `OCCUPIED/UNKNOWN`，**不挡 `RESERVED`**，因此冲突组只能表达"物理遮挡保护"，不能表达"容量互斥"；若确认共享，必须显式共用一个 capacity=1 的资源，而不是两个资源 ID 各记一套账。
5. **阻塞项明确**：地图/设备资源 ID 权威源（D-04）未定 → 平台/站台/井道资源 ID 与"设备 ID = 地图资源 ID"无法定稿（V2-B3 开工门禁）；`moveTrigger`、`allowedEnter` 语义、停层/门锁、楼层写入顺序、取货退出复位语义（profile 冻结）未签收 → `CARGO_MOVING`/`AT_TARGET`/`RELEASED` 的推进条件不能先写死（V12-R3）。

---

## 1. 跨层货物任务怎么拆

### 1.1 现有模型的三条硬约束（证据）

| 约束 | 事实 | 证据 |
| --- | --- | --- |
| 1 任务 = 1 外部任务键 | `tasks` 唯一键 `(site_id, source_id, external_task_id)`；WMS 一个 `Data.Id` → 一个 RCS 任务 | `migrations/core/0003_tasks.sql:26-27`；[09 §3](../rcs-architecture/09WMS对接架构与V2.13映射.md) |
| 1 任务 = 1 车 | 派发提交时原子写 `vehicles.assigned_task_id`；调度快照里已分配任务直接 `skip` | `internal/core/commit.go:404-412`；`internal/core/scheduler.go:755-757` |
| 1 任务 = 1 流程 + 单车辆入参 | 默认工作流把 `LOAD/UNLOAD` 映射为 `robot.load/robot.unload`，车辆取 `rcs.inputs.vehicleId` | `internal/core/worker.go:41-67` |
| 段 = 图边 + 绑定车辆 | 续段授权校验"车辆唯一分配仍属本任务"、资源父行容量、段末等待点；每段独立 `order_key` | `internal/core/order_segment.go:83-96`；`internal/core/order.go:59-102`；`migrations/core/0024/0026/0031` |
| 依赖粒度 = 任务终态 | `task_dependencies` 只表达"前驱任务终态后才就绪"，无中间阶段事件 | `internal/core/store.go:147-158`；`migrations/core/0003_tasks.sql:52-58` |
| 跨层连接不进调度图 | 地图投影对 `connections` 只登记两端调度域，**不产边、不产资源** | `internal/core/projection.go:430-434` |
| 跨层连接必须声明设施 | `CONNECTION_TYPE_CROSS_FLOOR` 缺 facility 即 blocking | `internal/maps/validate.go:203-206` |

### 1.2 三个候选方案与取舍

| 方案 | 做法 | 成本/风险 | 结论 |
| --- | --- | --- | --- |
| A. 两条车辆腿 + 跨任务 cargoTransfer | 源腿任务（取货→放到平台）、目标腿任务（从平台取货→送货），`cargoTransferId` 关联；两腿各自复用现有段/订单/许可模型；平台持有作为 cargoTransfer 的资源 | 需要解决"一个 `externalTaskId` 对应两条任务"的映射与 WMS 状态投影；取消/暂停要按聚合体传播 | **推荐**：段模型、订单编译、许可复核、序号幂等全部零改动 |
| B. 单任务 + 任务内换车阶段 | 一个任务内允许两台车先后推进 | 破坏"1 任务 1 车"三处不变量（`assigned_task_id`、调度快照、工作流入参），并要重做 R04 订单真实性（订单起点/授权段绑定车辆） | 不推荐：V1.1 的安全不变量是硬门禁 |
| C. 给 `order_authorization` 加"货物段"类型 | 段不绑车、不绑图边 | 直接推翻该表的三条不变量（车辆绑定、图边、起点位姿），且 `AdvanceOrderSegment`/`RecoverStalledSegment` 的段末推进语义无法复用 | 不推荐 |

**推荐落地形态（方案 A）**：
- 新增跨任务聚合体 `cargoTransfer`（`cargoTransferId` + `loadId` + 源/目标层 + 平台资源 + 两个 `handoverId` + 当前阶段）；
- 源腿任务在"放到平台并确认货物在位"后终态；目标腿任务以**平台资源可用**为运行期条件，而不是以源腿终态为任务依赖；
- **目标腿车辆必须提前分配**（否则无起点位姿无法编订单，见 `internal/core/order.go:179-193`），分配到目标层合法等待位；用 `task_dependencies` 表达"同批次前驱"只在需要严格串行的工况下使用——因为依赖粒度是终态，用它表达"货物已到目标层"会把目标车钉死到无法提前就位。
- `externalTaskId` 的处理二选一：(a) 派生键 + 映射行（改动最小）；(b) 新增聚合实体并由回传层投影为一个 WMS 任务（口径最干净，但动 D23/D24 的在途处置语义）。**建议先在 25 号补一条口径再定**（属范围变更，走 §8 变更控制）。

---

## 2. `moveTrigger` 与停层联锁：调度要等什么、可能死锁在哪

### 2.1 调度侧必须等到的证据（按 24 §8.3 阶段表细化）

| 阶段 | 调度侧必须同时成立的条件 | 不满足时的正确行为 |
| --- | --- | --- |
| `RESERVED` | 平台资源无活跃持有；两端工位可用；PLC 反馈新鲜（非 `UNKNOWN`） | 等待，不写任何寄存器 |
| `PUT_REQUESTED` → `PUT_ALLOWED` | `currentPlcFloor==源层`；`allowedEnter==TRUE` 且与本次请求周期关联（旧高电平不可复用）；`cargoPresent==FALSE`；**源层出口通道与出口等待点已授权** | 停在等待态，不重复写申请（24 §7.2 同口径："等待许可是可恢复状态，不能每次轮询重复写申请"） |
| `CARGO_LOADED` | 车端放货终态；`cargoPresent==TRUE`；同一 `loadId`；车尾清空后写 `B+2=4` 并读回 | 保持平台与货物持有，绝不因"源车已退出"判平台空闲 |
| `CARGO_MOVING` | **分叉点**：`ON_EXIT` → 等 `B+2=4` 回显 + 通道清空 + 允许运行，**核心不写 `move`**；`TARGET_WRITE` → 等 `B+2=4` 回显 + 通道清空，核心写 `B+3=目标层` 并读 `currentPlcFloor` 确认 | 两者都不能"都做"或"都不做"（双触发 / 永不动） |
| `AT_TARGET` | `currentPlcFloor==targetPlcFloor`（**读回为准，不得用写回显**）；`cargoPresent==TRUE`；目标层工位/等待位可用；目标车已分配并已授权到目标层入口 | 保持平台持有，不释放 |
| `GET_REQUESTED` | `allowedEnter==TRUE` 新鲜；`cargoPresent` 仍 `TRUE`；目标车授权有效 | 同上 |
| `CARGO_UNLOADED` | 车端取货终态；`cargoPresent==FALSE`；目标车持货；车尾退出后写 `4` | 交接结果未知但允许安全退出时，物料占用仍保持未知 |
| `RELEASED` | 平台无货 + 入口通道清空 + 无未决移动/请求 | 只按 profile 签收的复位语义写清零 |

### 2.2 死锁清单（调度侧）

| 编号 | 死锁形态 | 为什么现有机制拦不住 | 处置方向 |
| --- | --- | --- | --- |
| D1 | **出口未预授权**：`PUT_ALLOWED` 只校验入口，源车放完货后源层出口被别的任务占着；`ON_EXIT` 型 PLC 已在"退出后自动移送"上等待 → 平台有货不移动，目标层永远等不到 | `firstSegmentGrant` 只对**首段**做容量/冲突组/等待点校验（`internal/core/traffic.go:41-91`），设备内动作之后的退出通道不在授权集合里 | 把"源层出口段 + 出口等待点"并入 PUT 授权，与入口资源在同一提交事务内锁定 |
| D2 | **阻塞者不在等待图里**：目标腿等平台，平台由 `cargoTransferId` 持有、无车 → 边被丢弃，环不可见 | `wait_edges` 只有 `blocker_task_id/blocker_vehicle_id`；`ResolveDeadlocks` 只处理两者都非空的边（`internal/core/traffic.go:198-201`；表见 `migrations/core/0009_scheduling.sql:102-113`） | 等待图增加 cargoTransfer 维度；或对"平台持货"建显式持有边 |
| D3 | **平台容量 1 的两单互等**：先受理方在 `AT_TARGET` 等目标工位；后受理方持有源层工位与出口等待位，两单互不相让 | 同上（后受理方的阻塞者是 cargoTransfer），且 `Reserved` 状态不参与冲突组互斥 | 平台资源容量恒为 1 且由 cargoTransfer 持有；受理侧按"平台空 + 无未决 cargoTransfer"拒绝而非排队塞满工位 |
| D4 | **目标车长时间钉在等待位**：为拿到起点位姿提前分配，跨层一次数分钟，目标层等待位被"等货的车"占满 → 该层取货任务也推不动 | 分配只看"候选代价"，不看"目标层等待位被非推进性占用"的累积效应 | 分配代价加入跨层等待估计；等待位容量按"在推进"与"仅等货"区分占用时长 |
| D5 | **配置与现场不符**：`moveTrigger` 写反 → 平台永久停在 `CARGO_MOVING`（有货、楼层不变） | profile 未冻结前核心只能等，无法自证 | 属 profile 冻结项（V12-R3），只能以 `UNKNOWN` + 告警收敛，不能自动改触发方式 |
| D6 | **部分写入放大冻结范围**：`B+2` 写成功、楼层字失败 → 平台 `UNKNOWN`；若井道与电梯同冲突组，会连电梯一起冻结 | `UNKNOWN` 保护按冲突组扩散（`internal/core/traffic.go:51-62`） | 冻结范围按"最小可确认影响"收敛，井道/站台分组要能独立冻结（03 §4） |

---

## 3. 与 `lift`（机器人电梯）的互斥关系与建模

### 3.1 事实边界

- **协议与地址独立**：提升机通道 1–4、`B+2` 握手 / `B+3` 目标层 / `B+4` 入口层、复位 `0x0600+n`；电梯通道 1–5、`B+3` 门、`B+4` 目标层、复位 `0x0100+n`（24 §1、§8.1、25 §11.1 取舍理由 1）。
- **业务模型不同**：电梯 = 跨楼层**车辆通道**（轿厢容量 1、车辆进出）；提升机 = 跨楼层**货物交接资源**（平台持货、两端可为不同车）。
- **资源 ID 不得互换**（25 §11.1 "影响与落点"）。
- **代码现状**：调度只有一种资源形态——调度图边指向 `physical_resource_id`，容量默认 1；冲突组用于"保护态互斥"，**不参与容量仲裁**（`internal/core/projection.go:437-489`；`internal/core/traffic.go:51-77`）。

### 3.2 三种现场情形与建模

| 情形 | 是否共享容量 | 建模方式 | 注意 |
| --- | --- | --- | --- |
| M1 井道独立 + 站台独立（24 号默认假设） | 否 | 平台资源（cap=1）+ 每层 landing/buffer 资源，冲突组各自独立 | 本版最省事；但仍要在诊断里显式标注"两者无共享井道"，避免现场变更后静默失效 |
| M2 同层站台共享（同一缓冲位） | **是** | **必须共用一个 `resourceId`（容量=实际缓冲位数）**，两端设备都引用它 | 两个 ID 各记一套账会让同一块地同时被"电梯侧"和"提升机侧"各放行一次；这正是 D-04 要求"设备 ID 与地图资源 ID 一致"的原因（25 §2.1 N15-8、V12-R5） |
| M3 同井道（物理互斥） | **是（硬互斥）** | 新增"井道资源"（cap=1）作为两者运动的必经资源，被轿厢与平台共同预约；冲突组再把井道与两侧 landing 串成保护空间 | **只靠冲突组不够**：冲突组只挡 `OCCUPIED/UNKNOWN`，两台设备可以同时 `RESERVED` 同一井道。若现场确认电气联锁已互斥，也必须在 profile 声明共享井道 ID 并在诊断可见 |

### 3.3 建模总原则

- 容量账本唯一：一块物理空间只能有一个 `resourceId`，容量取物理实测值；
- 冲突组只表达"物理遮挡/保护态"，不表达"容量"；
- 平台、站台、井道三类资源的 ID 归属必须先定权威源（D-04），否则 M2/M3 无法定稿。

---

## 4. 调度侧需新增的字段与状态（只列清单）

### 4.1 任务 / 步骤

1. `cargoTransferId`（跨任务聚合键）；2. `cargoLiftDeviceId` + `profileRevision`（受理即冻结）；3. `platformResourceId` / `sourceLandingResourceId` / `targetLandingResourceId`（可选 `shaftResourceId`）；4. `loadId` + 货物相容性（`maxLoad`、适配条件）；5. `sourceFloorId` / `targetFloorId` 与 `sourcePlcFloor` / `targetPlcFloor`（地图层与 PLC 层码分离）；6. `moveTrigger`（`ON_EXIT`/`TARGET_WRITE`）；7. 两个 `handoverId`（源放、目标取，可选 `handoffId`）；8. 源/目标车辆的入口与**出口**通道资源集合。

### 4.2 资源 / 预约

9. 资源类型扩展：`CARGO_LIFT_PLATFORM` / `CARGO_LANDING` / `SHAFT`（条件性）；10. 预约持有者维度：`cargoTransferId`（无 `vehicle_id`）+ `custodianTaskId`（当前推进方）；11. 保护态 `CARGO_HELD`（货物在位期间不可超窗撤销、不可被新单覆盖）；12. 持有期语义与 `RevokeExpiredReservations` 的例外规则（现状会撤销 `RESERVED` 且 `window_end<now` 且无实占的预约，`internal/core/traffic.go:128-178`）；13. `device_occupancy`（`cargoPresent`）→ 预约状态的映射。

### 4.3 状态机（cargoTransfer）

14. `RESERVED` / `PUT_REQUESTED` / `PUT_ALLOWED` / `CARGO_LOADED` / `CARGO_MOVING` / `AT_TARGET` / `GET_REQUESTED` / `CARGO_UNLOADED` / `RELEASED` / `UNKNOWN` / `RECONCILING`，以及每条迁移绑定的"证据字段 + 授权版本"。

### 4.4 观测 / 诊断

15. `cargoPresent` 三态（`TRUE/FALSE/UNKNOWN`）；16. `allowedEnter` 三态 + 新鲜度 + 与请求周期的关联；17. `currentPlcFloor` / `targetPlcFloor` / `entryPlcFloor` 的"写值与回显"分离；18. 部分写入标记 + 原命令对账引用；19. 平台持货超时告警（按 profile `handoverTimeoutMs`）。

### 4.5 等待图 / 分配

20. `wait_edges` 阻塞者维度增加 `cargoTransferId`；21. 分配候选过滤：楼层可达、货物相容、目标层等待位余量；22. 分配代价项：跨层等待估计（平台队列 + 跨层运行 + 目标层可用性）。

### 4.6 WMS / 控制

23. 一个 `externalTaskId` ↔ N 子任务的映射（状态投影、取消/暂停传播、回传口径）。

---

## 5. 改动面与风险排序

排序依据：**安全不变量破坏面 × 不可逆性 × 依赖未决程度**。

| 序 | 改动面 | 涉及落点（证据） | 主要风险 | 等级 |
| --- | --- | --- | --- | --- |
| R1 | **任务边界拆分 + WMS 状态投影** | `tasks` 唯一键（`0003_tasks.sql:26-27`）、`vehicles.assigned_task_id`（`commit.go:404-412`）、工作流单车辆入参（`worker.go:41-67`）、订单起点前提（`order.go:179-193`）、取消/暂停/改派（A24/A25） | 拆错即回传口径与现场处置全乱；可能绕过 R04 订单真实性不变量 | **最高** |
| R2 | **资源/地图建模**（平台/站台/井道 + 冲突组 + 发布校验 + 投影） | `projection.go:430-434`（连接不产资源）、`addEdge` 资源派生（`projection.go:437-489`）、`validate.go:203-206`、`release.proto:106-125`（`FacilityType` 无 cargoLift） | 资源 ID 双源（D-04）；改图后占用对不上；平台被误当"可通行节点" | 高 |
| R3 | **核心设备阶段 + "无车持有"** | `resource_reservations` 持有维度（`0009_scheduling.sql:50-68`）、`RevokeExpiredReservations`（`traffic.go:128-178`）、`cleanupAuthAfterRelease`（`traffic.go:390-438`）、`device_occupancy` 映射 | 违反"超时不自动释放物理资源"底线（25 §5.1-2）：持货平台被当超窗预约撤掉 → 第二单放货（P-34 场景） | 高 |
| R4 | **交通管制与死锁** | `wait_edges` 阻塞者维度（`traffic.go:97-111`、`189-201`）、出口预授权与提交事务授权集合（`traffic.go:41-91`、`commit.go:340-412` 锁序） | 授权集合变大→事务时间/锁序变化；死锁检测误撤不该撤的预约；冲突组语义从"保护"扩到"容量"的边界不清 | 中高 |
| R5 | **分配策略与代价** | `policy/assignment.go`、`contract.AssignmentInput`、`scheduler.go:789-874` | 只影响时效与公平，不违反安全不变量；但会改变 V1.1 基准结果（A26/22 §5.2 复跑口径） | 中 |
| R6 | **路径规划** | `policy/route.go`、`policy/search.go` | 货物段不是图边，**基本不动**；仅需处理目标腿"起点在等待位/未分配"的订单编译分支 | 低 |
| R7 | **仿真与验收前置** | `internal/simulator/facilities.go:10-31`（仅 door/elevator/roller/charger）、`internal/periph/config.go:13-18`（仅 gate/lift/conveyor/charger） | 无 cargoLift 模拟设施与测试 PLC，P-32 的两车闭环跑不起来（D19 前置） | 中（阻塞验收） |

**排序结论**：先做 R7（无此则无可验证证据）→ R2（资源契约）→ R3（持有语义）→ R4（死锁与出口预授权）→ R1（任务边界，需先补 25 号口径）→ R5 → R6。R1 虽风险最高，但前置依赖最多、需要先有范围口径，因此不建议最先动手。

---

## 6. 验收锚点（P 编号）与可落 tests/integration 的项

| P 编号 | 断言要点（24 §11） | 可自动化落点 | 说明 |
| --- | --- | --- | --- |
| P-31 | 通道 1/4 读五字准确；`B+4` 源层、`B+3` 目标层分别写；**当前层 `B+1` 不写**；非法编号/写入零计数 | `internal/periph` 单测 + `tests/integration/periph_test.go`（沿用 gate/lift/conveyor/charger 既有模式） | 调度侧只保证"不越权"，写入正确性属驱动层 |
| **P-32** | 源车 A 放货、目标车 B 取货；货物位 `0→1→0`、`F1→F3`；`8→2→4` 与 `1→2→4` 顺序；**同一 `loadId` 跨层交接一次** | **`tests/integration` 新增端到端用例**（core+periph+simulator）；可参照 `q1_da_multihop_test.go`（续段）、`order_sequence_test.go`（序号幂等）、`al21_traffic_lost_test.go`（容量争用） | 这是调度侧的主锚点，需先补 R7 的模拟设施 |
| P-33 | 放货命令写成功但楼层字失败 → 局部写入 + `UNKNOWN`；保持原运输单；恢复后受权继续；**新单零写** | `tests/integration`；参照 `degraded_grant_idempotency_test.go`、`q0_t0_02_occupancy_resend_test.go` | 直接对应 R3 的"持有期不可撤" |
| P-34 | 平台已有货尝试新放货、目标取货层错误、取货失败、货物位与机器人载荷冲突 → 拒绝不安全控制；**错误动作与失效许可零写** | `tests/integration`；参照 `q1_authorization_immutable_test.go`、`q06q07_test.go` | 对应 D3/D6 的受理侧拒绝口径 |
| P-43 | 源放/跨层移动/目标取、两车、满/空/楼层、断线工况；PLC 命令顺序、自动移动触发、实际停层、各阶段释放条件 | **仅 A27 站点实物签收**，不可自动化 | 仿真通过只能登记"仿真验证完成" |
| P-01 | 五类 profile 通道边界；`lift→cargoLift` 显式迁移正确 | `tests/integration`（迁移/配置校验类，参照 `migrate_0027_upgrade_test.go`） | V12-R2 的同名风险由该断言兜底 |
| P-05 / P-06 / P-07 / P-35 | 状态新鲜度；同命令幂等/改参拒绝；未授权与旧代次零物理写；旧事件不推进当前命令 | 已有 `tests/integration` 覆盖，cargoLift 需按新动作类型补样本 | 属公共底座，不可 N/A（25 §5.2） |
| P-36 | 容量与配额（多 PLC、健康端点不阻塞） | `tests/integration` 容量类；参照 `b33_capacity_evidence_test.go` | 跨层等待对配额的影响需在本版观测 |

**现有用例覆盖不到、需要新增断言的两项**（对应 D1/D2）：
- 出口通道未预授权时 `PUT_ALLOWED` 必须不放行（"出口预授权"断言）；
- 平台由 cargoTransfer 持有时，等待图必须能表达该阻塞（"无车持有"断言）。

两者建议复用 P-32/P-34 扩展断言，**新增编号需走 25 号 §8 变更控制**。

---

## 7. 被 D-04 / profile 冻结阻塞的项

### 7.1 D-04（设备主数据权威源未定，V12-R5、V2-B3 开工门禁）

| 被阻塞项 | 影响 |
| --- | --- |
| 平台/站台/井道资源 ID 的权威源，以及"设备 ID = 地图资源 ID"一致性（25 §2.1 N15-8） | §3.2 的 M2（共享站台共用一个 resourceId）与 M3（井道资源）无法定稿；R2 只能出资源"契约"不能出 ID |
| D25 设备主数据版本化生效 | 在途 cargoTransfer 的 `profileRevision` 冻结与运行中切换语义无法确定 |
| 跨版本改图的受影响分析 | 平台持货期间的图切换、资源 ID 变更与对账规则无法写明 |

### 7.2 profile 冻结（24 §12 提升机行、V12-R3）

| 未冻结项 | 阻塞的调度判定 |
| --- | --- |
| `moveTrigger`（`ON_EXIT` / `TARGET_WRITE`） | `CARGO_MOVING` 是否由核心写 `cargoLift.move`——不冻结就无法实现该阶段推进，只能以 `UNKNOWN` 等待（D5） |
| `allowedEnter` 的语义（PLC 联锁 vs 可供调度判断的条件） | 能否把 `allowedEnter` 作为放行门槛；若只是 PLC 内部联锁，调度侧不得据此放行 |
| 停层/门锁/平台载荷与禁止进入条件 | `PUT_ALLOWED` 的前置校验集合与 P-34"不安全控制"的边界 |
| 楼层写入顺序（`B+2`/`B+4`/`B+3`） | `PUT_REQUESTED` 的原子性边界与 P-33 部分写入的对账口径 |
| 取货与退出复位语义（旧正常 release 只写 `4`） | `RELEASED` 的判定与清零时机 |

### 7.3 其他前置

- D05（交接）、D09（地图楼层契约）、D13（命令许可）未完成 → D12-P7 无法开工（24 §10）。
- 本版**明确不做载车模式**（25 §2.1 N15-7、§3 排除项）：平台不得作为"可通行节点"进入调度图，任何"车辆驶入平台"的路径建模都超出本版范围。
- `internal/simulator` 与 `internal/periph` 目前都没有 cargoLift 设施类型（`facilities.go:10-31`、`config.go:13-18`），P-32 闭环证据在补齐前不可产出。

---

## 8. 给团队助理的汇报要点

- **结论**：cargoLift 对调度的本体影响是"任务边界 + 无车持有"两件事；段模型、路径规划基本不动。不需要新增段类型。
- **关键证据**：段模型不变量（`order_segment.go:83-96`、`order.go:59-102`）；1 任务 1 车（`commit.go:404-412`、`scheduler.go:755-757`）；冲突组不挡 RESERVED（`traffic.go:51-77`）；跨层连接不产资源（`projection.go:430-434`）；等待图阻塞者仅 task/vehicle（`traffic.go:198-201`）。
- **改动面排序**：R7 仿真前置 → R2 资源契约 → R3 无车持有 → R4 死锁与出口预授权 → R1 任务边界 → R5 分配 → R6 路径。
- **遗留风险**：D-04 未关闭（资源 ID 无法定稿、V2-B3 未开工）与 profile 未冻结（`moveTrigger`/`allowedEnter`/停层语义）会同时卡住 R2 与 R3；D1/D2 两类死锁没有任何 P 编号覆盖。
- **下一步建议**：①在 25 号补"一个 WMS 任务对应两条车辆腿"的口径（走 §8 变更控制）；②为 D1/D2 申请验收锚点；③先落 R7 的模拟设施，让 P-32 具备可重复证据；④D-04 决议时把"平台/站台/井道资源 ID 归属"作为输入项一并拍板。
