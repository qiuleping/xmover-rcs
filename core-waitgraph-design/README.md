# core 两处最小改动设计（V1.2）

- 状态：**设计稿，未实现**（本目录只出方案、DDL 草案与回归口径，不改 `rcs-runtime` 任何代码）
- 日期：2026-12-22
- 代码基线：`master` @ `7445586`（V1.1 交付后）
- 范围来源：[25 V1.2 范围基线 §8-6/§8-7](../rcs-architecture/25V1.2范围基线与验收口径.md)（`cargoTransfer` 持有维度、P-44/P-45）
- 证据来源：`internal/core/traffic.go`、`internal/core/commit.go`、`internal/core/scheduler.go`、`internal/core/policy/traffic.go`、`migrations/core/0009_scheduling.sql`

## 结论（两条）

### 1. 等待图扩展：不建独立表，加“类型化持有者维度”

- `wait_edges` 现有 `waiter_task_id/waiter_vehicle_id/blocker_task_id/blocker_vehicle_id` 两维无法表达 `cargoTransfer`。推荐**同一张表加类型化维度**：
  - `waiter_kind/waiter_ref_id`、`blocker_kind/blocker_ref_id`（`TASK | CARGO_TRANSFER`）+ 两侧 `custodian_task_id`；
  - 保留旧 task/vehicle 列作为 `TASK` 维度的兼容投影，**不改列、不改语义**；存量行一次性回填。
- `ResolveDeadlocks` 改为**异构节点图**（节点键 `T:<taskId>` / `C:<cargoTransferId>`），`detectCycles` 算法不动。
- `CARGO_HELD` 不做成预约状态，而是预约上的**保护标记**（`hold_state='CARGO_HELD'` + `cargo_transfer_id`），避免推翻 `strongestState` 与所有状态 SQL 谓词。
- 处置规则：只撤 `state='RESERVED'` **且** `hold_state<>'CARGO_HELD'` 且未超窗的预约；环内含 `CARGO_HELD` 时**不撤持货**，改为冻结相关域 + 告警 + 拒绝新受理（P-45 ③）。
- 开关：`RCS_WAITGRAPH_CARGO_MODE=off|observe|enforce`，**默认 off**。

### 2. 容量互斥：容量仍归 `resource_authorizations`，冲突组保持“保护”语义

- **不把冲突组扩成容量组**。冲突组是多版本、多方向、可含非竞争资源的“物理遮挡”关系；用它计容量会同时造成漏算与误封，且与 `resource_authorizations.capacity_unit` 双重计账，直接改变 V1.1 行为。
- 共享站台/井道必须落成**一个共享资源**（唯一 `resourceId`，容量=物理位数），由调度图边声明 `mutex_resource_ids`（额外容量互斥资源）；段授权同时预约“自身资源 + 共享资源”，提交事务沿用现有 `grants` 循环与固定锁序。
- `resource_authorizations` 仍是唯一容量账本：共享资源单独一行，`capacity_unit` 取物理容量；设备侧资源各自保留自己的容量（通常 1），**同一授权只计一次**不变量不破。
- 启用范围：`cargoLift` 平台、与 `lift` 共享的站台/落货位、井道、电梯轿厢、输送线缓冲位等**设施级排他空间**；普通路段/路口不启用。
- 开关：`RCS_CAPACITY_MUTEX_MODE=off|observe|enforce`，**默认 off**；且绑定为空时天然零变化。

## 为什么能证明“不改 V1.1 既有行为”

| 层面 | 证明方式 |
| --- | --- |
| 结构 | 新增列全部带默认值/可空；新行为由“`kind<>TASK` 的行”或“非空 `mutex_resource_ids`”触发；默认数据下 SQL 与分支走原路径 |
| 开关 | `off` 时 `ResolveDeadlocks`/`BuildSnapshot` 使用原查询与原分支；开关读取点只有 `Store` 配置与 `BuildSnapshot` |
| 回归 | `TestWaitDeadlock`、`TestWorkerMaintenanceResolvesDeadlock`、`TestWorkerMaintenanceRevokesExpired`、`TestOccupancyOverWindow`、`TestQ1ExpiredGrantDoesNotReleaseOccupiedResource`、`TestCrossDomainElevatorContention`、`TestB33T1/T2`、`TestAL2103…`、`TestQ08*`、`TestReleaseProjection*`、迁移用例；另跑 A26/22 §5.2 基准复跑 |
| 反例约束 | 明确禁止：全局改 `ON CONFLICT DO NOTHING`、给冲突组加 `RESERVED` 判断、把 `CARGO_HELD` 做成新 state、改 `RecordWaitEdge` 既有签名、在 commit 新增冲突组检查 |

## 实现顺序建议（安全优先，每步可独立回退）

| 序 | 内容 | 为什么排这里 | 默认状态 |
| --- | --- | --- | --- |
| 1 | 迁移 0032：等待图类型化维度 + `CARGO_HELD` 标记；撤销/清理谓词加保护例外 | 先把“绝不撤持货”这条安全底线落地，且完全默认关闭 | off |
| 2 | `ResolveDeadlocks` 异构图 + 持货保护处置 + 审计字段 | 让环可见、处置可审计；用种子行即可验证 P-45 ②③，不等 cargoTransfer 状态机 | off/observe |
| 3 | 等待边写入链路：`Holder`→`TrafficError/Wait`→`scheduler` 记录→释放清除；控制台读取适配 | 让 P-45 ①④ 有真实数据来源 | observe |
| 4 | 迁移 0033：边级 `mutex_resource_ids` + 快照/策略/提交/续段多资源预约 | 与 P-44 的“授权集合扩容”共用提交侧原语，先落这一层 | off |
| 5 | 发布投影与校验：map 文档声明、ID 一致性校验、诊断展示；转 enforce | D-04 定案后才能填真实 ID，但校验与 dry-run 可先做 | observe |
| 6 | `cargoTransfer` 聚合体与状态机（R3） | 被 D-04（平台/站台/井道资源 ID）与 profile 冻结卡住，不在本设计实现范围 | — |

## 产物清单

- [01 等待图扩展设计](01-等待图扩展设计.md)
- [02 容量互斥设计](02-容量互斥设计.md)
- [03 回归、开关与验收矩阵](03-回归开关与验收矩阵.md)
- [0032 DDL 草案](ddl/0032_wait_edges_holder_dimension.draft.sql)
- [0033 DDL 草案](ddl/0033_scheduling_graph_mutex_resources.draft.sql)
