# 09 WMS 对接架构与 V2.13 映射

[返回架构设计目录](README.md)

WMS 对接以 [中力 RCS 与外部系统对接协议 V2.13](00中力RCS与外部系统对接协议V2.13.md) 为准。`rcs-api` 负责 V2.13 的 HTTP POST、PascalCase 报文、认证、输入映射和回调。`rcs-core` 使用 lowerCamelCase 的 [内部 gRPC 契约](08服务间接口契约.md)，负责持久受理、任务状态、WMS 状态投影、控制条件及 Outbox。`rcs-map` 发布外部库位映射，机器人和外设继续通过各自适配服务接入。

## 1. 外部路由与内部调用

V2.13 文档版本对应 URL 中的 `v2.0`。下表路径均按原协议使用小写，方法均为 `POST`。

| 方向与路径 | 能力 | `rcs-api` 与 `rcs-core` 的处理 |
| --- | --- | --- |
| WMS → RCS `/ep/rcs/v2.0/task` | 必须，发布任务 | 将 `Data.Id` 映射为 `externalTaskId`，把 `Data.Tasks` 转成同一任务中的有序 `program.actions`。调用 `SubmitTask`，持久受理成功后返回 `IsSuccess: true`。 |
| WMS → RCS `/ep/rcs/v2.0/task/cancel` | 必须，仅取消 `wait` 任务 | 按外部 ID 定位目标，调用 `ControlTask(CANCEL, WAIT_ONLY)`。核心在事务内复核等待状态及授权，完成取消后才返回逻辑成功。 |
| WMS → RCS `/ep/rcs/v2.0/task/status` | 协议正文定义，纳入联调基线 | 调用 `GetTask`，使用核心持久化的 `wmsStatus` 生成状态、车辆、点位、层数和操作时间。 |
| WMS → RCS `/ep/rcs/v2.0/task/priority` | 可选，仅调整 `wait` 任务 | 调用 `ControlTask(CHANGE_PRIORITY, WAIT_ONLY)`，提交优先级或待放行条件。 |
| WMS → RCS `/ep/rcs/v2.0/task/clear` | 可选，受控启用 | 路由受站点权限控制。仅对已确认终态、无未决指令及资源占用的任务执行 `ARCHIVE`，移除活动视图并保留审计、幂等记录与对账证据。活动或状态未知的任务返回业务拒绝。 |
| RCS → WMS `/external/v2.0/task/status` | 必须，反馈状态 | `rcs-api` 领取 Outbox 状态事件，用事件内的 `wmsStatus` 生成 V2.13 报文。 |
| RCS → WMS `/external/v2.0/resource/ctrl` | 可选，库位资源控制 | 依据站点启用配置投递独立 `resourceControl` 事件，记录 WMS 业务确认。 |
| RCS → WMS 约定的订阅地址 | 可选，异常、心跳、任务信号 | 订阅地址、传输及报文格式与 WMS 单独约定。协议未给出固定路径和报文。 |

生产 WMS 以本表路由和 V2.13 报文联调。若存量站点有 `/ep/wms/v2.0/task` 转发路径，在该站点配置别名并映射到同一发布服务。`SubmitBatch`、暂停、恢复、交接列表属于内部任务能力，V2.13 发布接口调用一次 `SubmitTask`。

## 2. 报文、身份与幂等

| V2.13 字段 | 接入及映射 |
| --- | --- |
| `ClientId` | 由入口凭据及站点路由关联到 `siteId`、`sourceId`，请求声明的 `ClientId` 必须匹配登记。HTTP 身份、允许的源地址和回调目的地址由站点配置绑定。 |
| `ReqId` | 报文流水号，响应回显原值。任务发布以已认证站点和来源下的 `Data.Id` 幂等受理；取消、清除、调优先级以 `siteId + sourceId + 路由 + ReqId` 派生持久 `operationId`。同一报文的重试沿用 `ReqId`。 |
| `ReqTime` | 接收协议中的无时区 ISO 风格时间与样例中的空格分隔形式，保留有效的小数秒。无时区时用站点约定时区解析，内部统一 UTC。原始报文时间供审计。 |
| `Data` | 五条任务请求须提供对应 `Data`；网关校验 PascalCase 字段、类型、必填值和范围。归一化后比较实际业务字段 `Data.Id`、任务动作及约束，重复相同请求返回已有结果，同键异参返回业务冲突。 |
| `IsSuccess`、`ErrorCode`、`Message`、`Data` | V2.13 响应用其原有信封。成功样例用 `ErrorCode: 0`。协议未规定业务错误码表和 HTTP 状态映射，站点联调默认业务处理结果用 HTTP `200` 加 `IsSuccess`，入口鉴权和传输错误使用相应 HTTP 状态；非零错误码按站点联调结果映射成 `Int8`。 |

对外报文示例中的排版转义、缺少逗号和行尾注释由联调样例转成合法 JSON。发布时保存生效的规范化业务参数，日志按配置脱敏载具、车辆选择令牌及扩展字段。`Token` 是任务选择或车端动作参数，调用身份由站点接入凭据验证。

发布报文示例，`PICK-01` 和 `DROP-01` 是在该站点登记的 WMS 点位别名。

```json
{
  "ReqId": "REQ-017",
  "ClientId": "WMS-01",
  "ReqTime": "2026-12-15T16:00:00",
  "Data": {
    "Id": "TASK-017",
    "Priority": "normal",
    "Tasks": [
      {"Type": "load", "Station": "PICK-01", "Layer": 1},
      {"Type": "unload", "Station": "DROP-01", "Layer": 2}
    ]
  }
}
```

## 3. 有序动作、库位和状态投影

| V2.13 输入 | 内部模型与约束 |
| --- | --- |
| `Data.Id`、`Data.Tasks` | 一个 `Id` 对应一个 RCS 任务。`Tasks` 按原顺序生成步骤，步骤键由任务与稳定顺序派生。动作列表整体校验并原子受理，重复提交复用既有任务及步骤。 |
| `Type` | 映射 `wait`、`standby`、`load`、`unload`、`charge`、`scan`、`weight`、`modify_token`、`wait_count_down`。按站点任务流程和车型能力判断可执行。车端专用动作经能力矩阵和已发布动作配置验证。 |
| `Station`、`Layer` | `rcs-map` 按来源发布库位映射，以 `(sourceId, 外部 Station, Layer)` 解析唯一 `stationPointId`。`Layer` 是目标货位层，按协议采用 `1–255` 的有效编码并验证该点位实际层数。站点楼层、地图位置和资源 ID 来自发布版本，外部编码和层数保存在步骤快照中供回传。 |
| `Priority` | 映射 `high`、`normal`、`low`、`none` 到任务优先级类。`none` 保留 `wait` 状态并停在可分配队列之外，调整为可执行优先级且满足依赖后才参与调度。 |
| `VehicleId`、`MachineType`、任务级 `Token`、`CarrierNo` | `rcs-api` 按站点车辆登记将 WMS `VehicleId` 映射为内部 `requestedVehicleId`，核心校验车辆、车型、选择条件及载具约束。空车辆 ID 交由 RCS 选车；指定车辆故障则等待或按业务配置处置。多个载具按协议逗号分隔，保留载具型号与序号及原顺序。投影使用与 WMS 约定的车辆编码。 |
| 步骤级 `Token`、`IsSave`、`StationInfos`、`CarrierInfos` | 按车端扩展能力进行白名单和类型校验。只有现场发布的 `actionProfileId` 能接收对应扩展，校验结果进入 `validatedOptions` 或令牌引用。未约定扩展返回业务拒绝，避免将未知参数透传到设备。 |

核心在更新任务时保存 WMS 兼容投影，查询和回调使用同一投影。`wait` 的控制条件由核心事务检查与实际派发互锁；一旦进入车辆分配或授权阶段，V2.13 取消和改优先级即业务拒绝。

| V2.13 状态 | 投影规则 |
| --- | --- |
| `wait` | 已受理、等待依赖、待调度或 `none` 暂缓，尚未分配并且没有已生效的派发授权。 |
| `dispatch` | 已分配或正在派发，亦用于执行不属于取放货的步骤。已处于受影响步骤并等待现场反馈时可维持已发布的阶段。 |
| `load`、`unload` | 取货或放货步骤已开始，有与该命令匹配的可信执行回执；库存结果以约定的终态或确认交接为准。 |
| `finished`、`finished_manual` | 已确认完成。人工完成仅来自经授权的现场核对记录，记录货物与设备状态以及操作人。 |
| `failed`、`cancel` | 已确认失败或已完成取消，并保存交接及现场状态处理结果。 |
| 内部暂停、取消处理中、待对账 | 保持最近一次已确认的 V2.13 投影，内部状态仍记录在核心及运维视图。恢复对账以新确认的事实推进。 |

初始等待或未确认字段按站点约定采用协议样例中的 `null`，重点联调 `VehicleId`、`Station` 和查询 `Layer`。状态查询允许回传 `Layer`，状态反馈正文未列 `Layer` 但样例包含，启用前由双方确认是否发送。`OpTime` 使用核心记录的状态发生时间，重投期间保持原值。

## 4. 状态反馈与资源控制

1. `rcs-core` 在状态投影变化时，将该版本的 `wmsStatus` 快照与状态事件同事务写入 Outbox。`rcs-api` 依据快照生成 `Data.Id`、`Status`、`Station`、`VehicleId`、`OpTime` 并按已确认的兼容选项添加 `Layer`。对同一目的端和任务按投影版本顺序领取，失败的早期事件未处置时不越过其发送后续状态。
2. `rcs-api` 将事件的稳定标识映射成回调 `ReqId`，每次重投保持 `ReqId`、原 `ReqTime` 和业务快照。WMS 以 `ClientId + ReqId` 去重。HTTP 成功且响应 JSON 的 `IsSuccess` 为 `true` 才登记送达。`IsSuccess: false`、响应无法解析、HTTP 超时及其他失败按站点错误映射重试或转待处置，并保留原事件供对账。
3. 可选资源控制从已发布资源映射与经核实的交接事实或批准的业务流程产生。`rcs-core` 把 `resourceControl` 写入独立 Outbox 事件，同一目的端与外部资源 ID 的事件按生成顺序投递。网关构造 `Data.Operator`、`ResType`、`ResId`、`Params.Action`。库位 `ResId` 来自 `rcs-map` 的映射，使用站点确认的资源标识格式；`Action` 固定从 `free`、`occupied`、`lock`、`release` 中取值。
4. 协议明示的资源控制能力为库位 `location`。协议表提到 `station`，启用前与 WMS 验证。WMS 回执表示上游资源维护结果，现场占用以核心现场证据为准。要求先取得 WMS 库位锁定的流程须等待该资源控制事件确认，再由核心继续对应步骤。

```mermaid
sequenceDiagram
    participant W as WMS
    participant A as rcs-api
    participant C as rcs-core
    participant P as PostgreSQL
    W->>A: POST /ep/rcs/v2.0/task，传入 Id 和 Tasks
    A->>C: SubmitTask，传入有序动作和车辆约束
    C->>P: 原子写任务、流程与 Outbox
    C-->>A: 返回受理结果
    A-->>W: 返回 IsSuccess、ReqId、ErrorCode
    C->>P: 保存已确认状态和回调快照
    A->>C: ClaimEvents
    A->>W: POST /external/v2.0/task/status
    W-->>A: 返回 IsSuccess
    A->>C: RecordDelivery
```

## 5. 站点联调与验收

| 项目 | 应确认或验证的结果 |
| --- | --- |
| 路由和报文 | 五条任务路由均为 POST。用原协议大驼峰报文联调发布、取消、查询。确认 HTTP 状态、非零 `ErrorCode`、无时区时间、空字段及回调 `Layer` 行为。 |
| 多步及库位 | 使用 `load → wait → unload` 和多载具示例，验证只生成一条任务、按原顺序执行、外部 `Station + Layer` 指向正确地图点且回传保留外部标识。 |
| 并发变更 | 并行执行派发、取消及改优先级，确认 `WAIT_ONLY` 在核心原子执行。验证 `none` 暂缓、改回后重排，以及对在途或未知任务的 `/clear` 拒绝。 |
| 回调与切换 | 注入 `2xx + IsSuccess: false`、无效回执、网络超时及网关重启。验证同一事件复用 `ReqId`、保持任务状态次序、WMS 不重复入账，租约接管后可续投。 |
| 资源控制与订阅 | 按实际启用的 `location`、资源 ID 及动作测试可选回调。异常、心跳及任务信号的订阅格式和地址单独记录。 |

验收前登记站点、WMS `ClientId`、凭据、车辆与库位映射、时间格式、回调端点及数据去重保留期。`/clear`、`/priority`、资源控制与订阅均由站点配置启用。 [全量验收](06部署恢复监控与验收.md#4-容量与全量验收)
