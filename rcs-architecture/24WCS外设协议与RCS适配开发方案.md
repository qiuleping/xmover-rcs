# WCS 外设协议分析与 RCS 适配开发方案

版本 1.0 · 2026-12-22 · 面向 DeepSeek 的独立实施规格

## 1. 范围、分析依据与结论

本方案依据 `D:\workspace\src\wcs2.0\src\service\ResourceCtrl_20` 的实际工作区源码编制（所在仓库 HEAD `7b63e954e0e42b4c66b856e6a7e99ba51f561794`，包含本地工作区修改）。覆盖充电桩、电动门、机器人电梯、输送线和货物提升机的状态采集、设备控制、业务联锁、异常恢复及测试。本文已展开关键原始协议及实现规则，云端开发可以直接以本文和 RCS 仓库为输入。以下「源码行为」为静态走读所得，「RCS 实现」为本次设计要求，报文夹具为根据源码构造的合成数据，尚无实物抓包及现场签收记录。

RCS 自身承接 WCS 的执行控制功能，由 `rcs-periph` 使用 Go 直连现场设备，`rcs-core` 持有任务、业务阶段、资源授权及跨设备联锁。WMS 仍通过 `rcs-api` 和 RCS 对接。现场外设通信可经过厂商物理 PLC/网关，控制逻辑及业务状态在 RCS 内闭环。

| 设备 | WCS 类型 | 实际通信 | RCS 设备类型及驱动配置 `profileId` |
| --- | --- | --- | --- |
| 充电桩 | `charger` | 自定义 8 字节命令、17 字节状态，UDP 主动上报/TCP 轮询，CRC 高字节在前；另有虚拟桩 | `charger`，`charger.legacyUdp.v1`、`charger.legacyTcp.v1`、`charger.virtual.v1` |
| 电动门 | `eledoor` | Modbus TCP，通道 1–10；通道 0 为 RemoteIO 固定寄存器 | `gate`，`gate.legacyPlc.v1`、`gate.remoteIo.v1` |
| 机器人电梯 | `elevator` | Modbus TCP，5 字/通道，双侧门、当前层、目标层 | `elevator`，`elevator.legacyPlc.v1`；现有 RCS `lift` 类型及 `lift.request_floor` 兼容映射 |
| 输送线/滚筒线 | `drumline` | Modbus TCP，2 字/通道，请求取放、许可进入、进入、离开；另有项目专用 HTTP | `conveyor`，`conveyor.legacyPlc.v1`；独立扩展 HTTP 配置 |
| 货物提升机 | `lift` | Modbus TCP，5 字/通道，取放握手、货物在位、入口层、目标层 | `cargoLift`，`cargoLift.legacyPlc.v1` |

电梯运输机器人，提升机交接货物，分别建模为跨楼层车辆通道和跨楼层货物交接资源。WCS 的 `lift` 对应 RCS 新增 `cargoLift`，RCS 原有 `lift` 表示机器人电梯。迁移时必须按主数据类型来源和协议 profile 显式区分，保留原 `lift` 客户端契约，避免把同名旧值自动映射至货物提升机。

### 1.1 源码索引

以下路径均相对于 `ResourceCtrl_20/`，用于本地维护人员定位；云端开发所需协议内容见下文。

| 路径/函数 | 作用 |
| --- | --- |
| `ResourceCtrl_FastAPI/service/app.py`、`resource.py:128`、`ep-resourcectl-fastapi-py.json` | 资源控制入口、按类型/设备/动作选择函数链、默认激活配置 |
| `ResourceCtrl_FastAPI/service/modbus.py:10–211,267–875` | PLC 全局块、复位表、开关门、楼层及取放命令 |
| `ResourceCtrl_FastAPI/service/udp.py`、`tcp.py` | 充电启停帧及网络发送 |
| `ResourceCtrl_FastAPI/service/charger.py:10–24,172–338,431–1039,1268–1383` | 预约、启停、拆分释放及复位 |
| `ChargerStatus/service/charger.py:23–86`、`ChargerStatus/main.py:65–539,579–706` | CRC/状态解析、UDP 接收/TCP 查询、充电状态机 |
| `EledoorStatus/service/eledoor.py:244–350,403–590`、`EledoorStatus/main.py` | PLC/RemoteIO 读写、状态投影 |
| `ResourceCtrl_FastAPI/service/door.py:12–317,441–658` | 开、关、清零、复位、启停用 |
| `ElevatorStatus/service/elevator.py:261–353`、`ElevatorStatus/main.py` | 电梯 5 字解码及软件状态 |
| `ResourceCtrl_FastAPI/service/elevator.py:333–500,501–797,798–1279,1392–1463` | 预约排序、开关门、呼梯、运送、清零与复位 |
| `DrumlineStatus/service/drumeline.py:416–590`、`DrumlineStatus/main.py` | 输送线状态位解析、直接/缓存读 |
| `ResourceCtrl_FastAPI/service/drumline.py:383–955,1199–1599,1611–1930` | 取放、进入、离开、网关控制及 HTTP 扩展 |
| `LiftStatus/service/lift.py:271–359`、`LiftStatus/main.py` | 提升机状态、楼层、货物位及阶段 |
| `ResourceCtrl_FastAPI/service/lift.py:11–447,542–1134,1135–1373` | 低层控制、预约、取放、目标层、释放和复位 |
| `ModbusGateway/service/modbus.py:279–428`、`gateway.py:27–290`、`api.py` | 多设备地址注册、合并读取、持久连接、读写互斥、命令代理 |
| `ResourceStatus_FastAPI/service/{charger,eledoor,elevator,drumline,lift}.py` | 设备主数据写入、旧状态与配置结构 |

### 1.2 旧 WCS 调用链及实质

旧控制入口 `/ep/rcs/v2.0/resource/ctrl`、`/external/v2.0/resource/ctrl` 使用 `ResType`、`ResId`、`Operator`、`Params.Action`，按 `resource[type][id/default][action]` 执行函数链。回执含 `IsSuccess`、`ErrorCode`、`Message`、`ReqId`、`Data`。状态采集服务和控制服务以 Redis 缓存、设备锁及 Dapr 上报交流，旧 `User`、`Action`、`Status`、`DisableCmd`、`ResetCmd`、`Event` 混合管理软件预约、命令和设备状态。

示例为旧 WCS 的呼梯语义，供迁移人员理解原有输入：

```json
{"ResType":"elevator","ResId":"E01","Operator":"AGV-001","Params":{"Action":"call","TargetFloor":1,"DoorIndex":1}}
```

当前源码默认函数链的关键差异：充电启停调用 UDP；门开关直连（关门后清零）；输送线取放及进入/离开通过 `ModbusGateway`；电梯 `open/close/gofloor` 与提升机若干低层动作走名称为 `_for_testing` 的实现，虽然确实写 PLC，权限/联锁覆盖弱于生产调度。RCS 应抽取确定的寄存器语义，使用统一生产门禁和本地驱动，避免移植旧函数链中的隐式软件成功条件。

## 2. RCS 服务、接口及工程结构

```mermaid
flowchart LR
    WMS --> API[rcs-api]
    API --> CORE[rcs-core 任务/资源/交接]
    MAP[rcs-map] --> CORE
    LUA[rcs-lua] --> CORE
    CORE -->|带授权的 SendCommand| P[rcs-periph]
    P -->|CheckCommandPermit / DeviceEvents| CORE
    CORE --> ROBOT[rcs-vda5050]
    ROBOT --> AGV[机器人]
    P --> MODBUS[Modbus TCP 会话池]
    P --> CHARGE[充电桩 UDP/TCP]
    MODBUS --> DOOR[电动门]
    MODBUS --> ELEV[电梯]
    MODBUS --> CONV[输送线]
    MODBUS --> LIFT[提升机]
    P --> DIAG[有界遥测与诊断]
```

| 所属 | 开发职责 |
| --- | --- |
| `rcs-core` | 设备和地图资源授权、预约队列、任务步骤编排、控制许可、货物交接、充电配额、持续授权/冻结、在途原命令对账及业务告警 |
| `rcs-periph` | 设备连接和协议编解码、状态采集、设备通道串行执行、命令日志/去重与状态判定、结果上报和诊断、配置版本与设备会话 |
| `rcs-map` | 设备绑定资源、楼层号和门侧、等待位、驶入驶出路径、交接工位、桩停靠位及地图发布校验 |
| `rcs-vda5050` | 机器人进入、到位、载荷动作、离开与车尾清空等证据；各设备 PLC 联锁由外设适配层执行 |
| `rcs-api`、`rcs-lua` | 控制/监控入口、权限审计及经核心授权的业务脚本，复用既有设备命令契约 |

### 2.1 当前 RCS 差距和代码落点

现有 `rcs-runtime/internal/periph/config.go` 仅有 `DeviceConfig{ID,Kind}` 和四类模拟设备，`drivers.go` 中 `newDriver` 固定返回 `simDriver`，`Observation` 只有 `State/Fault/Completed/LastActivity`，`Send` 依靠模拟定时推进。`schemas.go` 已有 `gate.request_passage`、`lift.request_floor`、`conveyor.request_transfer`、`charger.start/stop`。`adapter.go` 接收命令、构造 `DeviceSnapshot` 和执行证据，生产应用需补齐核心许可、现场状态来源和在途恢复。这些是可复用入口。

建议在 `rcs-runtime/internal/periph/` 现有实现内逐步补充：

| 建议代码落点 | 交付内容 |
| --- | --- |
| `config.go`、`schemas.go` | 设备 profile、通道参数、楼层/点位映射、配置校验、现有及新增动作 Schema |
| `drivers.go`、`factory.go` | 复用 Driver 边界，按 profile 创建模拟、实际协议或虚拟桩驱动，补充 context、采集时间、关闭/重连能力；现有测试调用可用兼容入口 |
| `modbus/` | TCP MBAP 编解码、连接调度、FC03/06/16、设备块注册及合并轮询、测试 PLC |
| `charger/`、`gate/`、`elevator/`、`conveyor/`、`cargolift/` | 五类协议与设备控制阶段、状态解析及真实/模拟夹具，设备级行为测试 |
| `adapter.go`、现有 core 设备事件客户端 | `PeripheralAdapter` gRPC、许可、状态事件、会话、诊断、回执与可靠对账 |
| `internal/core/` 现有调度、资源和执行模块 | 资源授权和跨设备业务阶段，透过既有 repository/事务接口持久化，避免直接新增绑定某一种数据库的 SQL |
| `rcs-architecture/proto/rcs/v1/device.proto` | 兼容扩展类型化现场反馈和证据字段，生成代码由已有脚本更新 |

具体文件按当前仓库的已有结构复用。`rcs-periph` 中只保存协议运行上下文和命令投影，权威业务预约、资源和执行阶段属于核心。PLC 不认识核心 `commandId` 时，适配器只能保证自身命令去重及串行，现场执行证据仍需查询。所有新增或修改函数、测试函数以及关键分支提供中文注释，并更新 `rcs-runtime/doc/00代码描述.md`。

### 2.2 设备主数据和配置

全部 RCS JSON/Proto 字段使用 lowerCamelCase。历史 `Id/Name/Host/Port/Channel/SlaveId/Timeout/MapId/SiteId/SiteCode/Pose` 在一次性导入时转换，历史状态缓存中的 `Name` 与命令 `ResId` 可能是同一旧名称，迁移需生成明确的旧名称到 RCS `deviceId` 对照表。

```json
{
  "siteId": "site-01", "deviceId": "elev-01", "deviceType": "elevator",
  "name": "1号电梯", "enabled": true, "profileId": "elevator.legacyPlc.v1",
  "profileRevision": "1", "configRevision": "12",
  "endpoint": {"host": "192.0.2.10", "port": 502, "slaveId": 1, "channel": 1,
    "connectTimeoutMs": 3000, "ioTimeoutMs": 3000, "writeFunction": 6},
  "polling": {"intervalMs": 500, "staleAfterMs": 3000},
  "resourceId": "elevator-1", "mapBindings": [
    {"mapId": "map-F1", "floorId": "F1", "plcFloor": 1, "doorSide": "FRONT", "waitPointId": "E1-W1", "entryPointId": "E1-IN1", "exitPointId": "E1-OUT1"},
    {"mapId": "map-F3", "floorId": "F3", "plcFloor": 3, "doorSide": "REAR", "waitPointId": "E1-W3", "entryPointId": "E1-IN3", "exitPointId": "E1-OUT3"}
  ]
}
```

地址为文档测试地址。配置中只有确认存在的 profile 才能进入生产。所有通道和寄存器按协议边界校验，`siteId + deviceId` 唯一，同一物理端点同一寄存器块只允许一个控制权。地图发布校验站点、资源、楼层和车辆可达性。配置更新与在途会话绑定，运行过程中冻结下发时的 profile/配置版本。修改地址、楼层映射、门侧及控制握手时排空已知业务，未知业务先对账再切换。模拟驱动只能在明确启用的测试环境使用。

| 类型 | 专有配置 |
| --- | --- |
| 充电桩 | `chargingType`（`TOUCH`/`VIRTUAL`）、`transport`（`udp`/`tcp`）、设备端地址/端口、UDP 监听本地地址/端口、允许的上报来源端点、`allowedVehicleIds`、`allowedVehicleTypes`、`reserveTimeoutMs`（历史 300 秒）、`dockPointId`、`powerGroupId`、`handAutoPolarity`（现场冻结） |
| 门 | `channel` 0 或 1–10、`passageResourceId`、`roadId`/`controlId` 的新地图资源映射、`waitClosed`（历史 `IsWaitClosed` 默认 true）、门侧等待位、关门策略、经签收的人员/障碍保护反馈能力 |
| 电梯 | `channel` 1–5、轿厢及源/目标层井口资源、`plcFloor` 到 `floorId` 映射、门侧 `FRONT/REAR`（旧 `DoorIndex` 1/2）、每层地图进出点、运行/开关门超时及控制许可 |
| 输送线 | `channel` 1–15、站点 `stationPointId`、取放方向、手交点和安全退出点、对接载荷/货物识别、必要传感器能力，厂商 HTTP 配置（若启用） |
| 提升机 | `channel` 1–4、源/目标层 `mapBindings`、对应装卸站点和缓冲位、`maxLoad`/货物适配条件、货物在位信号、出入通道资源、交接超时 |

旧配置转换规则：`ChargingType=0/1` 分别转换成 `TOUCH/VIRTUAL`；`Robot` 转换为具体车辆白名单，`RobotType` 转换为车型白名单，最终由核心同时验证启用的筛选条件。`ReserveTime`、`Timeout` 原单位为秒，导入乘以 1000 得到毫秒。PLC 端口、从站和通信超时旧读取默认分别为 502、1、3 秒。门 `Channel=0` 选择 RemoteIO，其他类型 0 均拒绝。配置给出的 `Pose` 需转换为 RCS 的地图坐标及方向；旧 `SiteCode` 保留为外部映射，权限隔离使用 RCS `siteId`。

充电设备配置示例（UDP 来源端口仅在现场确认为固定端口时配置，本例为仿真值）：

```json
{
  "siteId":"site-01","deviceId":"charge-01","deviceType":"charger",
  "profileId":"charger.legacyUdp.v1","profileRevision":"1","enabled":true,
  "endpoint":{"host":"192.0.2.20","port":8091,"ioTimeoutMs":3000},
  "udpListen":{"host":"0.0.0.0","port":8092,"allowedSources":[{"host":"192.0.2.20","port":8091}]},
  "chargingType":"TOUCH","resourceId":"charger-position-01","dockPointId":"DOCK-01",
  "allowedVehicleTypes":["FORK"],"allowedVehicleIds":["AGV-001"],
  "powerGroupId":"power-01","reserveTimeoutMs":300000,"staleAfterMs":15000
}
```

设备连接参数不随任务入参传递。主数据采用 D25 的权威与版本化生效方案；凭据通过现有密钥配置传入，诊断和日志做脱敏。

### 2.3 统一命令接口与执行证据

继续使用 `PeripheralAdapter.SendCommand/QueryExecution/GetCapabilities/GetDeviceState/ReportTelemetry/QueryDiagnostics` 和 core `CheckCommandPermit`、`ReportControlEvent`、`ReportDeviceState`。命令必须携带 `context.siteId`、现有站点代次和身份、`target.deviceId/sessionGeneration`、`commandId/attemptNo/taskId/stepId`、`deviceControlVersion`、`deviceProfileRevision`、`authorizations[]`、`expiresAt`、`peripheralAction`。其中 `ResourceAuthorization` 包含 `reservationId/resourceId/authorizationVersion`。示例给出动作部分，其他字段沿用现有 SendCommandRequest：

```json
{
  "commandId": "cmd-E01-0001", "attemptNo": 1, "taskId": "T100", "stepId": "S2",
  "peripheralAction": {"actionType":"elevator.call", "parameterSchemaId":"rcs.elevator.call.v1",
    "parameters":{"vehicleId":"AGV-001","handoffId":"H100","targetFloorId":"F1","doorSide":"FRONT"}}
}
```

| 设备 | 现有动作及兼容入参 | 扩展动作及主要入参（Schema ID = `rcs.` + 动作名 + `.v1`，沿用现有 `schemas.go` 命名） |
| --- | --- | --- |
| 门 | `gate.request_passage(vehicleId,passageResourceId)` | `gate.open`、`gate.close`、`gate.clear`（`vehicleId, passageResourceId, handoffId`） |
| 电梯 | `lift.request_floor(targetFloorId,handoffId)` | `elevator.call`、`elevator.move`（`vehicleId,handoffId,targetFloorId,doorSide`），`elevator.open`、`elevator.close`（同会话层和门侧），`elevator.clear`、`elevator.release`（`vehicleId,handoffId`） |
| 输送线 | `conveyor.request_transfer(handoverId,loadId,stationPointId,direction)`，保留 `LOAD/UNLOAD` 现有取值并在核心明确车辆取放映射 | `conveyor.request_pickup`、`conveyor.request_dropoff`、`conveyor.entering`、`conveyor.leaving`、`conveyor.clear`（`handoverId,loadId,stationPointId,vehicleId`）；`conveyor.stop_move` 同参数且需要签收握手支持 |
| 充电桩 | `charger.start/stop(vehicleId,sessionId)` | `charger.stop_only`、`charger.release`（`vehicleId,sessionId`），内部调度预约由核心完成 |
| 提升机 | 新增 | `cargoLift.request_pickup`、`cargoLift.request_dropoff`、`cargoLift.entering`、`cargoLift.leaving`（`cargoTransferId,handoverId,loadId,vehicleId,sourceFloorId,targetFloorId`）；`cargoLift.move`（`cargoTransferId,loadId,sourceFloorId,targetFloorId`） |
| 公共维护 | 现有运维权限/接管流程 | 按设备能力发布 `*.reset`、`*.enable`、`*.disable`，核心通过维护授权送出；enable/disable 是软件准入，实际 PLC 命令由对应 profile 定义 |

以下为其余四类设备典型动作，放在 `SendCommandRequest.peripheralAction` 中。针对不同目标设备和阶段由核心分别生成独立的 `commandId`，同一握手的 `handoffId`、`handoverId`、`sessionId` 或 `cargoTransferId` 保持关联。兼容 `gate.request_passage` 和 `lift.request_floor` 的旧入参时，从已授权任务上下文解析车辆、楼层和门侧，按相同的设备阶段实现；缺少必要上下文则拒绝实际下发。

```json
[
  {"actionType":"charger.start","parameterSchemaId":"rcs.charger.start.v1","parameters":{"vehicleId":"AGV-001","sessionId":"CHG-100"}},
  {"actionType":"gate.request_passage","parameterSchemaId":"rcs.gate.request_passage.v1","parameters":{"vehicleId":"AGV-001","passageResourceId":"PASS-01"}},
  {"actionType":"conveyor.request_transfer","parameterSchemaId":"rcs.conveyor.request_transfer.v1","parameters":{"handoverId":"HO-100","loadId":"L100","stationPointId":"LINE-P1","direction":"LOAD"}},
  {"actionType":"cargoLift.request_dropoff","parameterSchemaId":"rcs.cargoLift.request_dropoff.v1","parameters":{"cargoTransferId":"CT-100","handoverId":"HO-SRC-100","loadId":"L100","vehicleId":"AGV-001","sourceFloorId":"F1","targetFloorId":"F3"}},
  {"actionType":"cargoLift.request_pickup","parameterSchemaId":"rcs.cargoLift.request_pickup.v1","parameters":{"cargoTransferId":"CT-100","handoverId":"HO-DST-100","loadId":"L100","vehicleId":"AGV-002","sourceFloorId":"F1","targetFloorId":"F3"}}
]
```

提升机同一运输单的 `sourceFloorId`/`targetFloorId` 固定为货物运输的起点和终点，`request_dropoff` 的入口楼层取 `sourceFloorId`，`request_pickup` 的入口楼层取 `targetFloorId`。两个不同 `handoverId` 跟踪源放、目标取交接，统一归属 `cargoTransferId`。独立的 `cargoLift.move` 入参必含 `cargoTransferId`、`loadId`、源/目标层及当前授权，若没有随货机器人则允许省略 `vehicleId`。禁止用源、目标车辆之间的软件接管来隐式释放平台资源。

RCS 现有 `DeviceSnapshot` 含 `session`、`snapshotSeq`、`observedAt`、`mode`、`resourceObservations`、`faults` 等。建议新增 `PeripheralObservation` 消息，通过 `DeviceSnapshot` 的未占用字段号附加 `peripheral`，包括 `deviceType/profileRevision/quality/observedAt/lastSuccessAt/validUntil/feedback`（五种类型的 `oneof`），保留既有字段编号及语义。类型化反馈中的布尔量采用 optional 或 UNKNOWN/TRUE/FALSE 三态，未知不能默认解释为 false。`ResourceObservation` 仍表达真实占用或未知，来源标识如 `plc-elev-01`、`vehicle-001`，授权版本仅在能关联当前会话时设置。

下列 JSON 为扩展后归一化视图示例（非既有 RPC 的完整请求）：

```json
{
  "deviceId":"gate-01","siteId":"site-01","profileRevision":"1",
  "sessionGeneration":8,"snapshotSeq":519,"observedAt":"2026-12-22T01:00:01Z",
  "quality":"FRESH","health":"ONLINE","enabled":true,
  "feedback":{"door":{"openLimit":true,"closeLimit":false,"openCommand":true,"closeCommand":false}},
  "resourceObservations":[{"resourceId":"passage-01","occupancy":"OCCUPANCY_UNKNOWN","sensorOrSourceId":"gate-01"}]
}
```

门开到位仅证明门的位置，通道占用仍依赖车辆和现场传感器证据。输送线/电梯只有命令回显时，同样不能生成清空结果。`GetCapabilities` 必须区分软件命令去重、现场原生去重/查询与可判定传感器能力。`ProtocolCommandRef.peripheralRequestId` 为稳定的 RCS 命令关联 ID，原始 PLC 通道及写入步骤保存在协议运行记录中。

| 层次 | 证据 | 正确处理 |
| --- | --- | --- |
| 入参/授权拒绝 | 无网络写 | `REJECTED_BEFORE_SEND`，明确原因并留审计 |
| 已发送、PLC 回显或 UDP sendto 成功 | 发送或传输受理 | `ATTEMPTED`；可证明设备接收时 `EXECUTION_ACCEPTED`，后续状态确认动作 |
| 设备正在执行 | 当前命令对应新鲜反馈 | `EXECUTION_RUNNING` |
| 设备行为达到具体目标 | 真实到位/许可/充电等当前命令证据 | `EXECUTION_SUCCEEDED`；核心仍按业务阶段及占用判断下一步 |
| 断网、超时、重启、部分写入 | 是否执行未知 | `RESULT_UNKNOWN` 或 `EXECUTION_UNKNOWN`，保护原授权，查询原命令；明确无发送/无执行证据才使用 `EXECUTION_CONFIRMED_NOT_EXECUTED` |
| 设备故障 | 实际故障位及可信时间 | 按已证实的执行结果上报，业务隔离，避免将故障直接等价于占用清除 |

### 2.4 命令幂等、许可和重启恢复

1. 核心在事务内记录任务阶段、资源授权、命令内容和 Outbox，固定 `commandId` 及请求摘要。外设按 `(siteId,deviceId,sessionGeneration,commandId)` 去重，命令跨重连仍通过持久关联原记录或核心对账恢复，不能因会话代次变化自动重放。相同 ID 不同参数拒绝。
2. 发送前由核心验证 `CheckCommandPermit`，检查服务身份、站点代次、生产许可、设备控制版本、授权及截止时间。获取物理通道执行权后在实际写入前复查，复合命令每个有副作用的步骤同样复查。适配器不能仅依赖 RPC 入口角色。旧主隔离、许可撤销和接管后的新写计数为 0。
3. 录入计划写入序列并持久化可对账的尝试记录，单设备通道只有一条未决物理动作。多条寄存器写不能用整体成功掩盖局部成功。每一小步记录 `stepIndex/address/function/value/sentAt/response/evidenceSeq`，超时先查询新鲜寄存器和现场反馈。`charger.start` 等长期业务的 RUNNING 状态与已完成的启充物理动作分别记录，允许同一已授权充电会话执行 STOP，不能因充电业务仍在运行阻塞停充。现有模拟驱动 `charger.start` 保持 RUNNING 的行为在兼容入口继续识别，现场启动阶段由新鲜 `charging=true` 确认，整个充电会话由核心推进。
4. 读状态独立运行，不持有长期数据库事务等待设备。动作直到取得相应阶段反馈才批准下一动作。超时不自动释放物理资源。确实未发送或设备拒绝且可证明无副作用时允许原命令重新尝试；其余先执行对账及经授权处置。
5. 停用使设备不接受新任务，当前步骤持续受保护；故障、断线或重启进入隔离/对账状态。重新连接建立新设备会话并采集完整状态，核心根据原任务、授权、命令和车辆/货物状态恢复；无法证明旧动作停止的通道禁止新动作。
6. 现场安全回路、门锁、急停、超载、防夹及设备本体保护继续由设备控制器负责。RCS 按已确认的信号执行调度级联锁，未暴露的信号作为能力缺口登记。复位、清零和维修动作必须经维护权限、现场条件及影响范围核验。

## 3. PLC Modbus TCP 公共协议

### 3.1 编码、寻址与请求校验

WCS `modbus_tk` 直接控制使用 FC03 读保持寄存器、FC06 写单字、FC16 写多字。`ModbusGateway` 的 `write_single` 实际调用 `pymodbus.write_registers`，即 FC16 单字写。RCS 支持配置 `writeFunction=6/16`，以设备现场兼容性确定；RemoteIO 两字同时写固定 FC16。地址是代码传给协议库的 0 基寄存器地址，十六进制原值直接使用，不能加 1 或 40001。数据字高字节在前。Modbus TCP 帧含 MBAP（2 字节 transactionId、2 字节 protocolId=0、2 字节长度、1 字节 unitId）及 PDU，读取准确长度并核对 transactionId、unitId、功能码、字节数、回显/异常。Modbus TCP 无充电桩协议的 CRC 尾部。

| PLC 设备 | 有效通道 `n` | 块起始地址 `B` | 读取字数 | 命令寄存器 | 单通道复位写地址 0x0000 |
| --- | --- | --- | --- | --- | --- |
| 电梯 | 1–5 | `0x01 + 5*(n-1)`（01,06,0B,10,15） | 5 | B+3 门，B+4 目标层 | `0x0100+n` |
| 电动门 | 1–10 | `0x1A + 2*(n-1)`（1A–2C） | 2 | B+1 | `0x0200+n` |
| 输送线 | 1–15 | `0x3B + 2*(n-1)`（3B–57） | 2 | B+1 | `0x0400+n` |
| 提升机 | 1–4 | `0x6D + 5*(n-1)`（6D,72,77,7C） | 5 | B+2 握手，B+3 目标层，B+4 入口层 | `0x0600+n` |
| 门 RemoteIO | 0 | 状态 0x3000，输出 0x3008 | 各 2 | 0x3008 两字 | 清输出 `[0,0]`，其物理复位能力需确认 |

源代码还提供全局写 `0x0000=0xFFFF` 以及输送线特殊写 0x0002、特殊读 0x0003（各通道共用该地址，且与电梯块重叠）。RCS 普通设备动作只允许当前 profile 白名单寄存器和明确的单通道复位。特殊协议和全局复位需独立维护配置、明确 PLC 地址占用并单独签收。

### 3.2 连接池、状态轮询与规模化

WCS 网关按 `(host,port,slave)` 维持连接，写优先的读写互斥、重连退避 1/2/4/5 秒，以及 `modbus:raw:{host}` 缓存。RCS 复用这个原理，按 `(siteId,transport,host,port,slaveId)` 隔离逻辑连接，同一 TCP 端点受物理连接预算限制。不同站点不得通过相同 PLC 地址隐式共享控制权。取消 WCS 依赖后，直接在 `rcs-periph` 构建：

- 每个 PLC 会话一个串行请求调度器，合并相邻已配置设备块，单次 FC03 读取不超过 125 字且不得跨越对方未授权地址。设备分阶段反馈优先读取，新写入优先于普通轮询，轮询设最大等待，避免写入饥饿导致的反馈失联。
- Modbus 不同连接可并行，单连接不交叉读写；共用全局复位字的操作在端点层串行。命令队列、状态采集队列及诊断队列分别限额，队列满返回明确背压。
- 以实际成功读/合法上报时间更新 `lastSuccessAt` 和单调 `snapshotSeq`，同一缓存只对应该站点和物理从站。失效、缺字、解析错误、过期数据保持未知。重连时首先全量读，不能用上次状态的缓存时间作为新状态时间。
- 高频状态变化优先上报控制事件，重复遥测可合并，设备告警/动作结果/占用变化需可靠传输。状态保持在内存，按业务需要批量或事件持久化，避免每个采样写数据库。
- 默认开发参数建议：状态轮询 500 ms，等待动作时 250–500 ms，普通空闲可 1 s，通信超时 3 s，状态有效期 3 s；充电主动上报依据实测周期，历史失联判断 15 s 可作为兼容起点。现场根据 PLC 能力与联锁周期调整，各动作另有物理完成超时。以上为设计初值，验收需验证其适用性。

容量算例（配置假设）：若 100 台 PLC 每台 10 个设备、每秒一次合并轮询，每次可覆盖两段连续地址，则约 200 次读取/s。若单次请求平均 20 ms，单 PLC 两次读取只使用约 40 ms/s，100 台 PLC 总消耗约 4 个并发请求当量，命令和异常需留余量。以单 PLC 的 P95 请求耗时和最大读取间隔为实际容量依据，端点并发、有界队列和超时上限在仿真压测中确定。若 PLC 不允许长块读取，按配置拆段，重新核算。共享同一 PLC 的多个逻辑设备不得各开一个无界轮询线程。

### 3.3 可直接实现的 Modbus 报文夹具

下表为合成 TCP 请求与响应，示例 unitId=1。FC06 响应回显请求，回显确认写入受理，状态到位另读 FC03。表中十六进制均为实际字节。

| 操作 | 请求 | 响应或预期 |
| --- | --- | --- |
| 门1读状态和命令 | `00 01 00 00 00 06 01 03 00 1A 00 02` | `00 01 00 00 00 07 01 03 04 00 04 00 01`，开到位、开命令 |
| 门1开门 FC06 | `00 02 00 00 00 06 01 06 00 1B 00 01` | 原样回显；后续开到位 |
| 门1关门 FC06 | `00 03 00 00 00 06 01 06 00 1B 00 02` | 原样回显；后续关到位 |
| RemoteIO 写开门 | `00 04 00 00 00 0B 01 10 30 08 00 02 04 00 01 00 00` | `00 04 00 00 00 06 01 10 30 08 00 02` |
| 电梯1读 5 字 | `00 05 00 00 00 06 01 03 00 01 00 05` | `00 05 00 00 00 0D 01 03 0A 00 24 00 01 00 00 00 01 00 01`，前门开、后门关、当前层/目标层 1 |
| 电梯1写目标层3 | `00 06 00 00 00 06 01 06 00 05 00 03` | 原样回显；目标层 3 需真实到层确认 |
| 输送线1取货 FC16 | `00 07 00 00 00 09 01 10 00 3C 00 01 02 00 01` | `00 07 00 00 00 06 01 10 00 3C 00 01` |
| 输送线1读许可 | `00 08 00 00 00 06 01 03 00 3B 00 02` | `00 08 00 00 00 07 01 03 04 00 02 00 01`，允许进入、申请取货回显 |
| 提升机1读取 | `00 09 00 00 00 06 01 03 00 6D 00 05` | `00 09 00 00 00 0D 01 03 0A 00 06 00 03 00 01 00 03 00 03`，有货且允许进入，当前层 3 |
| 提升机1写放货 | `00 0A 00 00 00 06 01 06 00 6F 00 08` | 原样回显 |
| PLC 异常反馈 | `00 0B 00 00 00 06 01 03 00 1A 00 02` | `00 0B 00 00 00 03 01 83 02`，异常码 02，采集失败 |

## 4. 充电桩适配

### 4.1 通信及真实状态模型

UDP 模式旧 WCS 监听 `server.host/port`，主动接收桩的状态报文，状态按来源 IP 归属；控制端对配置的 `Host/Port` 发送启停命令。TCP 模式对每台桩连接后发查询帧，读回复，旧循环间隔约 0.5 s。WCS 代码还提供 TCP 启停方法，但默认配置选择 UDP 启停。RCS 由每台设备 profile 统一决定状态和控制传输方式，兼容现场确认的上报源地址/端口。TCP 处理拆包和粘包，按 17 字节状态帧完整读取；实际控制回复长度/是否存在回显留待厂商确认，不能将任意 TCP 返回认定为动作完成。UDP 使用接收数据报边界，按已配置来源白名单匹配单桩，来源不唯一时拒绝配置。

查询命令和启停命令均为 8 字节。CRC 计算从 `0xFFFF` 开始，逐字节异或，每字节循环 8 次，如最低位为 1 右移后异或 `0xA001`，否则右移。WCS 使用 `struct.pack('!H', crc)`，故 CRC 数值的高字节先发送。禁止直接沿用标准 Modbus TCP 或默认低字节 CRC 库构造此帧。

| 动作 | 地址/功能/参数 | 完整帧（已按算法计算） |
| --- | --- | --- |
| 查询状态 | 01 01 0001 000C | `01 01 00 01 00 0C CF 6D` |
| 启动充电 | 01 05 0004 0001 | `01 05 00 04 00 01 CB 4D` |
| 停止充电 | 01 05 0004 0000 | `01 05 00 04 00 00 0B 8C` |

状态报文严格 17 字节，CRC 覆盖索引 0–14。旧解析器接受功能字节 0x01 或 0x03。索引 2、5–14 的含义未由源码定义，保留原值用于诊断，不擅自解释成电流、电压或长度；fixture 索引 2 使用 0x0C。收到过短、过长、CRC 不符、地址/功能错误报文直接丢弃，不更新时间。

| 字节索引 | 位/值 | 旧字段 | RCS 归一化字段 |
| --- | --- | --- | --- |
| 0 | 0x01 | 设备地址 | `protocolAddress` |
| 1 | 0x01/0x03 | 状态功能码 | `functionCode` |
| 3 | bit0 / 0x01 | ErrorStatus | `fault` |
| 3 | bit1 / 0x02 | ChargingStatus | `charging` |
| 3 | bit2 / 0x04 | DoneStatus | `chargeDone` |
| 3 | bit3 / 0x08 | HandAutoStatus | `handAutoRaw`，手自动极性现场冻结 |
| 3 | bit4 / 0x10 | RobotOnPlace | `robotOnPlace` |
| 4 | bit0 / 0x01 | ElescopFault | `actuatorFault` |
| 4 | bit1 / 0x02 | ElescopStretch | `actuatorStretching` |
| 4 | bit2 / 0x04 | ElescopRetraction | `actuatorRetracting` |
| 4 | bit3 / 0x08 | ElescopCharging | `actuatorCharging`（原始杆状态） |
| 4 | bit4 / 0x10 | ElescopOnZero | `actuatorHome` |
| 15–16 | CRC 高/低 | CRC | `crc` |

`ChargerStatus/main.py` 的状态优先级为设备/杆故障 > ChargingStatus > DoneStatus > ONLINE。软件缓存状态还包括 `reserve/start/finished/disable/offline` 等。RCS 分别管理通信健康、设备反馈、预约及充电业务状态。

| 合成状态帧 | 预期解码 |
| --- | --- |
| `01 01 0C 10 10 00 00 00 00 00 00 00 00 00 00 8D 05` | 机器人在位、未充电、杆回零 |
| `01 01 0C 12 0A 00 00 00 00 00 00 00 00 00 00 52 89` | 在位、充电中、杆伸出方向/充电状态，非回零 |
| `01 03 0C 14 10 00 00 00 00 00 00 00 00 00 00 80 F7` | 在位、充电完成、未充电、杆回零 |
| `01 01 0C 11 01 00 00 00 00 00 00 00 00 00 00 72 A8` | 在位、设备故障及杆故障 |

### 4.2 预约、启动、结束与离桩逻辑

旧 `search_charger_for_reserve` 先查已有同车预约，再筛选允许车辆、未禁用、无其他持有者和可预约的状态。`reserve` 先做 `check_cache_for_allow_assign`。`start` 检查 `Robot` 白名单、owner、状态、`RobotOnPlace`，20 次按秒等待。实体桩 `start` 写启充帧，虚拟桩仅置软件启动状态。`stop` 最多 5 次等待，`_stop_settled` 判断 `ChargingStatus=0 && (虚拟桩 || ElescopOnZero)`；旧超时分支仍置 `StopChargingCmd/ReleaseCmd`，并返回成功。`stop_only` 允许拆分停充，`release_only` 只设置 `ReleaseCmd`，由状态服务清 `User`。`reset` 对实体桩尝试发停止帧，虚拟桩改软件标记。RCS 保留拆分动作和 owner 约束，补足停止及离桩证据后才能释放桩位。

```mermaid
flowchart TD
    A[选桩/功率配额/预约] --> B[授权到桩并停靠]
    B --> C{机器人在位且反馈有效}
    C -->|是| D[发 START 并等待 charging=1]
    D --> E[充电中/监控 SOC]
    E -->|达到目标或安全停止| F[发 STOP]
    F --> G{charging=0 且实体杆回零}
    G -->|是| H[授权机器人离桩]
    H --> I{车尾清空且实体桩无车在位}
    I -->|是| J[释放桩位/配额/会话]
    C -->|超时/故障| X[等待或隔离并对账]
    D -->|反馈不明| X
    G -->|超时/故障| X
    I -->|未知| X
```

| 阶段 | 进入及推进判据 |
| --- | --- |
| `RESERVED` | 核心依据 SOC、车种、可达位置、桩能力和功率配额选定，持有桩和会话。重复请求返回同一预约。预约过期仅在已确认车辆未进入、无启充命令在途时取消 |
| `DOCKING` | 核心发车到充电停靠点，车辆结果和桩 `robotOnPlace` 一致，确认身份；桩在位位本身不能识别具体机器人 |
| `STARTING` | 同一授权会话、真实就位、模式允许、健康且无冲突。发送 8 字节 START 后以之后的真实 `charging=true` 为开始成功证据 |
| `CHARGING` | 充电位持续有效，记录开始时间、SOC 和充电完成位；达到目标、车辆/桩异常或上层停止需求后按许可进入停充 |
| `STOPPING` | STOP 后等待新鲜 `charging=false && actuatorHome=true`（实体桩），虚拟桩使用车端充电终态。`chargeDone` 或收到 STOP 回执单独均不足以允许车辆运动 |
| `STOPPED`、`UNDOCKING` | 可以拆分停止与释放，停充成功后允许车辆退出；桩位及资源在车尾离开以前持续保护 |
| `RELEASED` | 实体桩 `robotOnPlace=false`、停充且杆回零、车辆离开证据一致后释放资源；虚拟桩使用车端及位姿/交通证据 |
| `UNKNOWN/FAULTED` | 保持原桩会话及资源，记录故障和未决命令，可安全执行经核心重新许可的停充/现场接管，确认后继续原会话 |

虚拟桩 (`ChargingType=1`) 原代码在无真实帧时置 ONLINE、RobotOnPlace=1。RCS 虚拟桩 profile 表示由车辆/其他经配置的控制链路承担充电动作，使用对应的车端状态证据，不凭虚拟标志产生实体杆回零、真实在位或充电成功。人工/自动位极性和车端充电动作、充电结束时杆行为属于现场确认项。充电端的无符号状态位提供报告证据，实际硬件保护继续生效。

## 5. 电动门适配

### 5.1 PLC 通道和 RemoteIO

| 地址 | 位/写入值 | 旧字段或行为 | RCS 字段或控制 |
| --- | --- | --- | --- |
| B | 0x01 | Status=error | `fault=true` |
| B | 0x04 | OpenStatus | `openLimit` |
| B | 0x08 | CloseStatus | `closeLimit` |
| B+1 | 0x01 | OpenCmd | `openCommand`，写 1 开门 |
| B+1 | 0x02 | CloseCmd | `closeCommand`，写 2 关门 |
| B+1 | 0x00 | empty | 清控制命令 |
| 0x0000 | 0x0200+n | reset | 单门复位维护动作 |

通道 0 的 RemoteIO 使用 FC03 读 `0x3000,2`（开到位、关到位），读 `0x3008,2`（开输出、关输出），FC16 写 `0x3008`。开门 `[1,0]`，关门 `[0,1]`，清零 `[0,0]`。旧 RemoteIO 复位实为清输出，状态没有 PLC fault 位，RCS 应将该故障能力标为不可观测。输出与限位分别读取，两次采样的时间差超过允许窗口则不组合为可推进反馈。

| 通道1测试字 `B,B+1` | 预期 |
| --- | --- |
| `0008,0000` | 关门已到位，命令清零 |
| `0000,0001` | 开门请求已写，尚未到位 |
| `0004,0001` | 开门到位 |
| `000C,0002` | 开/关到位同时有效，反馈矛盾，隔离 |
| `0005,0001` | 故障优先，不能放车进入 |

### 5.2 通行、关闭及复位逻辑

旧开关门控制校验在线、故障、禁用、`User`，写设备前更新 owner 和 Action，依据缓存 `OpenStatus/CloseStatus` 返回；`IsWaitClosed=false` 时关门发送即返回成功；默认关门函数链追加 `empty`，复位链等待 2 秒。RCS 将这些拆分为可确认的步骤。

```mermaid
stateDiagram-v2
    [*] --> Available
    Available --> Opening: 授权/写开门
    Opening --> Passable: 开到位且反馈健康
    Passable --> Occupied: 车辆进入通道
    Occupied --> Closing: 所有授权车辆尾部清空
    Closing --> Clearing: 关门到位/确认清零时机
    Clearing --> Available: 读回清零及现场安全
    Opening --> Unknown: 超时/故障
    Occupied --> Unknown: 失联/占用冲突
    Closing --> Unknown: 超时/矛盾
    Unknown --> Available: 复核原命令及占用
```

1. 核心给 `gate` 与通道相邻冲突资源加授权，车辆在门前等待点。通道中已存在未知车辆时拒绝新授权。
2. 驱动写开门，收到新鲜开到位且关到位为 false、无故障才上报可通行。门必须在整个车体通过期间维持可通行条件，是否保持开命令由现场 profile 冻结，既有 PLC 默认在关门动作才改命令。
3. 核心结合机器人进出位置、尾部占用和经签收的障碍/保护反馈确认已清空，发送关门；没有车辆清空证据时不自动关门。`waitClosed=false` 可用于异步接受关门请求，仍等待物理闭合和清输出后认定关门阶段完成。
4. 取得后续关到位证据后按签收的清零时机写 0（RemoteIO `[0,0]`），读回。若清零会使控制器动作提前停止，必须采用明确的现场握手时机。释放包含关闭条件的门资源时检查关闭和通道清空；通道是否可提前释放由地图资源模型定义且仍受物理证据约束。
5. 复位时仅当前授权维护操作员发单门复位值或清输出，重新读状态与通道占用。门卡住、故障、开关同时到位、遥测失联时保持门区占用保护并告警，机器人不得依据旧开到位信号进入。

**D12-P4 门动作、阶段证据与故障码。**

| 动作 | 参数 | 物理写入 | 完成证据 |
| --- | --- | --- | --- |
| `gate.request_passage` | `vehicleId`、`passageResourceId` | B+1=1 或 RemoteIO `[1,0]` | 新鲜开到位且关到位 false、无故障；通道持有给申请车辆，第二辆车拒绝 |
| `gate.open` | `passageResourceId` | 同上 | 同上；不占用通道 |
| `gate.close` | `passageResourceId`、`channelClear=true`、`waitClosed`（默认 true） | B+1=2 或 `[0,1]` | 关到位后按 profile 写 0 并读回；`waitClosed=false` 只异步受理，不提前成功 |
| `gate.hold_open` | `passageResourceId` | B+1=1 或 `[1,0]` | 开到位后保持常开；持有/常开期间开到位丢失即隔离 |
| `gate.hold_close` | `passageResourceId`、`channelClear=true` | B+1=2 或 `[0,1]` | 关到位并清零；常闭期间拒绝开门 |
| `gate.reset` | `maintenanceAuthorizationId` | 通道 1–10 `0x0000=0x0200+n`；RemoteIO `0x3008=[0,0]` | 仅核心维护授权且通道清空时写，写后读回状态 |

阶段按 `AVAILABLE → OPENING → PASSABLE/OCCUPIED → CLOSING → CLEARING → AVAILABLE` 推进，超时、故障位、限位矛盾或失联进入 `UNKNOWN` 并保持原会话占用，禁止据旧信号放行。故障码：`GATE_FAULT_BIT`（B bit0）、`GATE_LIMIT_CONTRADICTION`（开关限位同时为 1）、`GATE_OPEN_TIMEOUT`、`GATE_CLOSE_TIMEOUT`、`GATE_CLEAR_TIMEOUT`、`GATE_FEEDBACK_STALE`、`GATE_FEEDBACK_INVALID`。RemoteIO 状态没有 PLC 故障位，故障能力标记为不可观测，不得虚构 `fault=true`。默认读取口径只合并同类别且无缝相邻的块（`modbus.PlanReads`），PLC 门块与 RemoteIO 分开读取，不跨类别合并。

## 6. 机器人电梯适配

### 6.1 电梯寄存器与控制动作

每台 5 个连续字。以通道 1 为例 B=0x0001，状态依次为 01–05。

| 地址 | 位/值 | 字段或命令 |
| --- | --- | --- |
| B | bit0/0x01 | 故障 `fault` |
| B | bit2/0x04 | `frontOpenLimit`（FrontOpenStatus） |
| B | bit3/0x08 | `frontCloseLimit` |
| B | bit4/0x10 | `rearOpenLimit` |
| B | bit5/0x20 | `rearCloseLimit` |
| B+1 | 16 位整数 | PLC 当前楼层 `currentPlcFloor`，按地图楼层表解析；代码有 `write_current_floor`，生产 profile 只读此观测字 |
| B+2 | 未解析 | `rawReservedWord`，保留诊断 |
| B+3 | 0x01/0x02/0x04/0x08 | 前开/前关/后开/后关控制字及回显；0 清门命令 |
| B+4 | 16 位整数 | 目标楼层 `targetPlcFloor`；写 >0 的经标定楼层号，0 清目标 |
| 0x0000 | 0x0100+n | 针对当前电梯复位 |

`DoorIndex=1` 为 FRONT，2 为 REAR。楼层号与地图标识通过配置绑定（如 `F3→3`），地下层、跳层等编号由项目确认，不能直接从字符串转整数。旧 `ElevatorStatus` 只解码故障/门到位、当前层、目标层和命令回显，未解析轿厢占用、运动、门锁、平层、超载等信号。运动与进出梯的额外安全条件须用设备控制器/厂商扩展信号或经确认的 PLC 语义和机器人证据补足；若只能观测楼层数字而不能确认停层开门条件，生产自动进出梯保持禁用。

源码中 `ModbusGateway.DEVICE_REGISTRY['elevator']` 仍有通用 get/put/entry/exit 的 `cmd_offset=1`，对应当前楼层字，这不是 `ResourceCtrl_FastAPI/service/modbus.py` 的电梯门控制协议。此错位须设置专门回归，确保所有电梯生产控制仅写 B+3/B+4 或维护复位字。

### 6.2 旧业务流程和 RCS 规则

旧 `reserve` 在缓存维护 `CallList`(`GUID,Method,CallTime,UpdateTime`)，同一申请更新心跳，30 秒未更新的 robot 请求过期，非机器人申请优先、各组按首次时间排序。选择后设置 `User`。`call(TargetFloor,DoorIndex)` 若已在请求楼层，写目标及对应门开；否则清打开命令后写目标楼层。`move` 在异层时清开门命令、写对应闭门命令后写目标层；到层的分支发送开门。`clear_cmd` 验证 owner 后清门和目标，`release` 也清门/目标并推进软件状态。旧流程多次依据缓存中的状态返回，机器人尾部与轿厢占用需由 RCS 补充。

RCS 的预约由核心资源账本统一管理，申请包括车辆、实际源/目标地图、源/目标门侧、轿厢资源和目标出口保护。同一电梯默认容量 1，额外容量必须有明确设备和调度验证。人工使用状态或优先申请经接管/预约队列协调，已经入梯的车辆不被等待请求抢占；等待请求允许过期，当前轿厢授权保持至真实释放条件。

```mermaid
sequenceDiagram
    participant C as rcs-core
    participant P as rcs-periph
    participant E as 电梯PLC
    participant R as 机器人
    C->>C: 预约轿厢/源层等待位/出口条件
    C->>P: call 源层及门侧
    P->>E: 清开门请求(如需)/写目标源层
    E-->>P: 当前层及就绪条件
    P->>E: 写源侧开门
    E-->>P: 对应门到位
    P-->>C: 源层可进入证据
    C->>R: 授权驶入轿厢
    R-->>C: 入梯到位/尾部清空源层通道
    C->>P: close 源侧门
    E-->>P: 关到位及运行条件
    C->>P: move 目标层
    P->>E: 写目标层
    E-->>P: 目标层及就绪条件
    C->>P: open 目标侧门
    E-->>P: 对应门到位
    C->>R: 切换地图并授权出梯
    R-->>C: 出梯/车尾清空轿厢
    C->>P: close/clear/release
    P-->>C: 门状态及清零确认
    C->>C: 释放轿厢和层通道资源
```

### 6.3 分步控制实现

| 步骤 | Modbus 写入和完成条件 |
| --- | --- |
| `CALLING` | 如果当前层为源层，避免无意义运行，确保该层就绪后开启对应门；跨层呼梯时按 profile 清门请求，确认需关闭的门以及电梯可移动，写 B+4=源层，等待真实源层到达和停层许可。若门未关，等待或按许可发关门，不能提前写运行目标。 |
| `SOURCE_OPENING` | B+3=1（FRONT）或 4（REAR），源侧开到位、关位 false、当前层仍为源层。后侧互锁按现场配置；不同时无授权打开两侧。 |
| `BOARDING` | 核心通过机器人订单授权、车端位置和地图轿厢范围确认整车驶入，源层通道车尾清空。轮询仍监控开门和故障。 |
| `SOURCE_CLOSING` | B+3=2 或 8，等待所需门关闭反馈、门锁与设备允许运行条件，确保车辆和货物在轿厢内达到安全位置。 |
| `MOVING` | B+4=目标层，当前楼层反馈可经过中间层，只有目标层及停层条件满足才成功；目标寄存器回显本身不足以判定到层。 |
| `TARGET_OPENING` | 核心确认目标出口路径有保护，按目标侧写 B+3=1 或 4 并等待到位、目标层停层条件。 |
| `EXITING` | 机器人跨地图切换以楼层及地图版本、定位成功为前提，按目标层授权退出，确认车尾清空轿厢及门区。 |
| `RELEASING` | 关闭所需门、确认现场安全后 B+3=0、B+4=0，按 profile 读回清目标条件。仅当轿厢占用已清、无遗留请求才释放。 |

同一轿厢跨多地图、多层过程中始终保持同一 `handoffId` 与授权连续性。出口阻塞时车辆在有安全条件的轿厢/已授权等待位停留，核心保持轿厢持有，等待出口；故障或电梯失联时禁止推进地图切换和新车入梯。复位只在授权维护及轿厢安全条件满足时写全局复位字。所有手动呼梯控制也必须经过核心资源授权。

**D12-P5 电梯动作、阶段证据与故障码。** 设施 `kind` 正式名为 `elevator`，`lift` 仅作兼容别名（同一套动作与守卫，永不承接 `cargoLift.*`）。

| 动作 | 参数 | 物理写入 | 完成证据 |
| --- | --- | --- | --- |
| `elevator.call` | `vehicleId`、`handoffId`、`sourceFloorId`、`doorSide` | 跨层先写 B+4=源层（要求前后门在安全位）；到源层后写 B+3=1 或 4 | 当前层 B+1 等于源层且对应门开到位；轿厢持有给申请车辆 |
| `elevator.boarded` | `vehicleId`、`handoffId` | 无 | 源侧门仍开到位，登记整车在轿厢内 |
| `elevator.close` | `handoffId`、`doorSide`、`doorClear=true` | B+3=2 或 8，关到位后 B+3=0 | 对应门关到位、门命令读回 0；源侧关门后进入选层 |
| `elevator.move` | `vehicleId`、`handoffId`、`targetFloorId`、`doorSide` | B+4=目标层 | 当前层 B+1 到达目标层且前后门仍在安全位；B+4 回显本身不构成到层 |
| `elevator.open` | `handoffId`、`doorSide`、`exitClear=true`、`targetMapReady=true` | B+3=1 或 4 | 目标侧门开到位且当前层仍为目标层；出口堵塞/目标地图未准备时零写并停止下阶段授权 |
| `elevator.exited` | `vehicleId`、`handoffId`、`tailClear=true` | 无 | 目标侧门开到位且车尾清空，进入关门阶段 |
| `elevator.clear` | `handoffId`、`doorClear=true` | B+3=0、B+4=0 | 门命令与目标层都读回 0 且门在安全位 |
| `elevator.release` | `vehicleId`、`handoffId` | 无 | 仅当前会话持有者可释放；旧 handoffId/非持有车辆一律拒绝 |
| `elevator.reset` | `maintenanceAuthorizationId` | `0x0000=0x0100+n` | 仅核心维护授权且轿厢无占用时写，写后读回 |

阶段按 `AVAILABLE → CALLING → BOARDING → SELECTING → MOVING → ARRIVED → OPENING → EXITING → CLOSING → RELEASED → AVAILABLE` 推进，全程同一 `handoffId` 持有轿厢；超时、故障位、门位矛盾（同侧开关同时到位或前后门同时开）、失联进入 `UNKNOWN` 并保持轿厢持有，禁止据旧信号生成可进入/可出梯证据。故障码：`ELEVATOR_FAULT_BIT`、`ELEVATOR_DOOR_CONTRADICTION`、`ELEVATOR_CALL_TIMEOUT`、`ELEVATOR_DOOR_OPEN_TIMEOUT`、`ELEVATOR_DOOR_CLOSE_TIMEOUT`、`ELEVATOR_MOVE_TIMEOUT`、`ELEVATOR_CLEAR_TIMEOUT`、`ELEVATOR_FEEDBACK_STALE`、`ELEVATOR_FEEDBACK_INVALID`、`ELEVATOR_FEEDBACK_LOST`、`ELEVATOR_ARRIVAL_UNCONFIRMED`、`ELEVATOR_EXIT_BLOCKED`、`ELEVATOR_QUEUE_EXPIRED`、`ELEVATOR_RESET_UNKNOWN`。生产动作只写 B+3/B+4 或维护复位字，B+1 当前层与 B+2 保留字只读（`modbus.Block.CheckCommandWrite` 兜底拒绝）。跨层呼梯与选层都要求前后门在关门安全位，门锁只以限位为代理证据；排队请求只在驱动内有界记录（默认 30s 过期），绝不抢占当前持有者、不代发写入，预约排他仍由核心资源账本负责。楼层标识必须经 profile 标定表映射为 PLC 楼层号，未标定楼层（含地下层）拒绝且零写。

## 7. 输送线（滚筒线）适配

### 7.1 PLC 接口与握手字

每通道两个字，通道1为 0x003B、0x003C。旧默认 get/put 先通过网关申请，再执行进入命令；直接驱动亦实现相同写值。`DrumlineStatus` 实际只识别故障、允许进入及四个命令回显位。

| 地址 | 位/值 | 功能 |
| --- | --- | --- |
| B | 0x01 | 设备故障 `fault` |
| B | 0x02 | 允许进入 `allowedEnter` |
| B+1 | 0x01 | 申请取货 `requestPickup`（AGV 从输送线取货） |
| B+1 | 0x08 | 申请放货 `requestDropoff`（AGV 向输送线放货） |
| B+1 | 0x02 | `entering`，AGV 正在进入/进入阶段 |
| B+1 | 0x04 | `leaved`，AGV 已离开 |
| B+1 | 0x10 | `stopMoveCommand`（WCS 底层支持，当前状态解析不明确完成信号；不是设备急停） |
| B+1 | 0x00 | `clear`，清握手命令 |
| 0x0000 | 0x0400+n | 单通道复位（源代码网关复位表有占位项，部分状态侧表无占位，使用明确公式） |

该基础协议没有已解析的货物在位、货物 ID、滚筒运动/停机或交接完成传感器。`IsAllowedEnter` 表示 PLC 许可进入，`Entering/Leaved` 来自 RCS 写的命令回显。RCS 需要机器人实际取放动作反馈、货物身份与交接事务，按现场配置联合物料传感器或设备侧补充能力。仅有设备回显而缺少约定的货物交接证据时，货物状态保持未知并进入对账。

### 7.2 双向交接实现

```mermaid
flowchart TD
    A[核心预约工位及交接号] --> B{AGV 操作方向}
    B -->|取货| C[写 0001]
    B -->|放货| D[写 0008]
    C --> E{新鲜允许进入/工位条件}
    D --> E
    E -->|满足| F[写 0002 并授权车辆进入]
    F --> G[机器人取放货/设备侧交接]
    G --> H{车辆与货物交接证据一致}
    H -->|是| I[授权退出/车尾清空]
    I --> J[写 0004 并按握手清零]
    J --> K[提交交接结果/释放工位]
    E -->|超时或故障| X[隔离/保持授权/对账]
    H -->|未知或矛盾| X
```

取货和放货内部语义按 AGV 视角确定。现有 `internal/lua/runtime_test.go` 把 `pickup` 与 `direction="LOAD"` 对应，补偿使用 `UNLOAD`，因此兼容映射采用 `LOAD → AGV 取货 → 0x01`、`UNLOAD → AGV 放货 → 0x08`。新增明确动作 `request_pickup/dropoff`，固化方向测试。旧调用只有交接号和工位等参数时，核心从冻结的交接上下文补齐车辆身份及当前授权。

| 阶段 | 条件和操作 |
| --- | --- |
| `RESERVED` | 保留工位、接驳通道及交接号 `handoverId`/`loadId`，核对对应货源或目标缓冲位；同一通道持有者唯一 |
| `REQUESTED` | 按方向写 1/8，执行尝试单独记录。写回执成功后继续等待新鲜 `allowedEnter`，旧高电平必须依据已签收的清零/握手周期关联当前请求 |
| `ENTRY_ALLOWED` | permission + 无故障 + 当前授权，写 2 之后由核心授权车辆驶入，保持工位通道保护 |
| `TRANSFERRING` | 车端执行取放动作，设备实际动作由 PLC 自有逻辑控制。根据机器人动作终态、载荷以及设备声明的传感器核对同一货物、交接号及方向 |
| `EXITING` | 确认交接步骤允许离开，机器人尾部清空后写 4，禁止凭回显直接确认离开。如果交接结果未知但允许安全退出，工位物料占用仍保持未知 |
| `RELEASED` | 等待现场确认的退出/清零条件，写 0 并读回（清零时机由 PLC 签收确定，WCS 默认正常 release 仅写 exit、reset 后 clear）。核心可靠提交对应货物阶段，清除通道及工位中已证实可释放的资源 |

旧网关控制中某些 get/put/release 在写入前修改 `User/Action`，部分低层动作允许不检查 owner；RCS 所有有副作用动作必须绑定持有者和对应交接步骤。等待许可是可恢复状态，不能在每次轮询重复重新写申请。重启或 PLC 阶段丢失时按同一 `handoverId` 查真实载荷并对账。

**D12-P6 输送线动作、阶段证据与故障码。**

输送线通道 1–15，块 `0x3B+2*(n-1)`（3B–57）两字：`B` 状态、`B+1` 握手命令；单通道复位 `0x0000=0x0400+n`（通道 1 → `0x0401`、通道 15 → `0x040F`）。"启停/正反转"在本协议里不是独立寄存器：**启动**是写申请/驶入握手，**停止**是清零握手（仅驶入前允许），**方向**由取货 `0x01` 与放货 `0x08` 表达（`LOAD`=AGV 取货=正转，`UNLOAD`=AGV 放货=反转）。

| 动作 | 参数 | 物理写入 | 完成证据 |
| --- | --- | --- | --- |
| `conveyor.request_transfer` | `handoverId`、`loadId`、`stationPointId`、`direction`（`LOAD`/`UNLOAD`）、`vehicleId` | `B+1=0x01`（取货）或 `0x08`（放货） | 新鲜 `allowedEnter=true`（旧高电平必须先观察到低电平）且无故障/堵塞；工位持有给该 `vehicleId` |
| `conveyor.enter` | `handoverId`、`stationPointId`、`vehicleId` | `B+1=0x02` | 握手回显 `0x02` 确认进入；超时进 `UNKNOWN` |
| `conveyor.leave` | 同上 + `loadId`、`transferSucceeded=true`、`tailClear=true` | `B+1=0x04` | 车端交接成功、货物身份一致、车尾清空；扩展 profile 另有到位位；回显 `0x04` 连续两次新鲜样本才算停稳 |
| `conveyor.release` | `handoverId`、`stationPointId`、`vehicleId`、`tailClear=true` | 按 profile：`ClearOnRelease=true` 写 `B+1=0x00` 并读回；`false` 只读回 | 停稳后清零读回 `0x00`（`false` profile 要求设备自清或维护复位后再释放） |
| `conveyor.stop` | `stationPointId`、`vehicleId` | `B+1=0x00` | 仅 `REQUESTED`（未驶入）且由持有者发起；已驶入或第三方一律零写 |
| `conveyor.reset` | `maintenanceAuthorizationId` | `0x0000=0x0400+n`，随后 `B+1=0x00` | 仅核心角色 + 维护授权 + 工位清空；写后读回状态，读回失败报 `CONVEYOR_RESET_UNKNOWN` |

阶段按 `AVAILABLE → REQUESTED → STARTING → RUNNING → ARRIVED → SETTLED → RELEASED` 推进：`REQUESTED` 是申请已写等许可，`STARTING` 是驶入已写等回显，`RUNNING` 是取放进行中，`ARRIVED` 是车端交接成功且货物身份一致（扩展 profile 另需到位位），`SETTLED` 是退出回显连续新鲜稳定且无堵塞，`RELEASED` 是清零读回成功。超时、故障位、堵塞、回显矛盾、货物身份/货位状态矛盾与失联进入 `UNKNOWN`，工位持有与货物状态一律保留，禁止据旧信号推进，也不自动释放。

- **扩展位默认不可观测**：§7.1 的基础协议只冻结 `fault`、`allowedEnter` 与四个握手回显位。到位（`B bit2`）、堵塞（`B bit3`）、货位有货（`B bit4`）属于"按现场配置联合物料传感器或设备侧补充能力"，只有 `conveyor.extendedPlc.v1` 这类现场签收 profile 才参与判定；基础 profile 下对应能力标记不可观测，不得据回显虚构货物状态（P-42 现场签收）。
- **回显不是独立证据**：`entering/leaved` 是 RCS 自己写入的回显。未下发 `0x02/0x04` 却读到该回显、或回显与本次方向/阶段不一致，一律按 `CONVEYOR_ECHO_CONTRADICTION` 隔离；`0x10`（WCS 底层停止位）不在普通 profile 白名单内，只做只读识别。
- **停止边界**：驶入后直接写 `0x00` 会中断设备动作，必须走 `leave → release`；第三方的 `stop/leave` 与无车尾清空证据的退出均为零写。
- 故障码：`CONVEYOR_FAULT_BIT`、`CONVEYOR_JAM`、`CONVEYOR_ECHO_CONTRADICTION`、`CONVEYOR_CARGO_CONTRADICTION`、`CONVEYOR_PERMISSION_TIMEOUT`、`CONVEYOR_ENTER_TIMEOUT`、`CONVEYOR_TRANSFER_TIMEOUT`、`CONVEYOR_ARRIVE_TIMEOUT`、`CONVEYOR_CLEAR_TIMEOUT`、`CONVEYOR_FEEDBACK_STALE`、`CONVEYOR_FEEDBACK_INVALID`、`CONVEYOR_RESET_UNKNOWN`。默认读取口径只合并同类别且无缝相邻的块（`modbus.PlanReads`）。

### 7.3 项目专用 HTTP 接口扩展

同目录存在通用 `drumline.get_api_for_ctrl/put_api_for_ctrl/release_api_for_ctrl`，会向配置 URL 发送旧资源控制 JSON，根据 HTTP 200 与 `IsSuccess` 判断返回。例如 `get` 使用 `{"Operator":"AGV-001","ResType":"location","ResId":"LINE-01","Params":{"Action":"get","TaskId":"T100"}}`。另有厂商/项目函数，默认 PLC 函数链没有普遍启用这些函数。云端先实现已确定的 PLC 驱动，以下 HTTP 协议以独立 `profileId` 扩展，按项目确认其是否属于实际外设控制，明确状态来源后启用。

| 源码 | 可确认的接口语义 | 实施要求 |
| --- | --- | --- |
| `surui.py` | POST `/fromWms/agvCanIn`，`{"portCode":"P1","barCode":"","applyType":0}`，get=0、put=1；POST `/fromWms/agvLeave`，`leaveType` put=0、get=1。旧判断 `returnStatus` 为假表示成功。 | 明确 HTTP 结果与实际允许进入/离开反馈，测试取放方向和真假极性 |
| `fzcld_http.py` | POST `/wheelset-back/api/external/v2.0/applyIsCanUnloadSsj`，`{"taskId":"T1"}`；另有 `/task/reqSsjIn`，`{"Data":{"Id":"T1"}}`，业务判断 `status==200` | 任务 ID 必须随交接上下文持久关联，获取完整厂商协议和实际反馈后启用 |
| `rtd_http.py` | 项目任务/工位接口，使用登录返回的 `tokenInfo.tokenName/tokenValue` 及 App 认证配置 | 凭据从配置注入；实现前冻结实际 URL、完整业务报文和对账查询能力 |
| `hik_http.py`、`ruipu.py` | 通行类项目接口，瑞浦关门向 `ServerUrl` POST `{"Request":"close"}` 并检查 `success==true` | 归入对应门或项目设备的 profile，HTTP 受理和实物到位分开确认 |

这些扩展只有控制调用源码，完整设备状态采集资料尚不充分。需要项目现场补充协议、状态查询/回调样本和错误语义。第一批有确定协议的五类主要驱动可独立开发。

## 8. 货物提升机适配

### 8.1 物理信号与寄存器

提升机与机器人电梯地址和功能独立。提升机按工位货物放入、跨层运送、另侧机器人取出建模，核心维护货物交接关联 `cargoTransferId`，两端可以由不同机器人执行。若项目设备实际设计允许机器人进入提升平台，需单独签收载人/载车模式及平台占用信号，本 profile 的 `IsFull` 表示货物在位。

| 地址 | 位/值 | 原字段与归一化 |
| --- | --- | --- |
| B | 0x01 | 故障 `fault` |
| B | 0x02 | `IsAllowedEnter → allowedEnter` |
| B | 0x04 | `IsFull → cargoPresent`（货物在位） |
| B+1 | 楼层数值 | `CurrentFloor → currentPlcFloor` 状态反馈 |
| B+2 | 0x01/0x02/0x04/0x08 | 申请取货/正在进入/已离开/申请放货的命令字及回显 |
| B+3 | 楼层数值 | `GoFloor → targetPlcFloor`，目标层命令 |
| B+4 | 楼层数值 | `EntryFloor → entryPlcFloor`，入口/作业层命令。旧函数名 `write_current_floor` 实际写此字 |
| 0x0000 | `0x0600+n` | 单通道复位 |

通道1地址 `0x6D–0x71`，通道4 `0x7C–0x80`。和电梯一样，PLC 当前层 B+1 只读。旧代码没有解析明确运行、平层、门锁、超载信号，允许进入位及楼层信号的实际 PLC 联锁语义需现场确认。位 `cargoPresent` 是货物在位而非货物 ID，必须与当前运输单、机器人载荷、交接记录关联。

### 8.2 WCS 取放顺序与阶段分析

旧 `reserve` 在 `ReserveList[Operator]` 保存 `CurrentFloor/TargetFloor/Timestamp`，取最早预约；`put` 检查不同持有者、`Stage=get`、`LastPutUser`，写 B+2=8、B+4=源层、B+3=目标层，等待允许进入后提交 `User/Action/Stage=put/LastPutUser`；`get` 检查预约、已建立的 Stage 以及上次目标层与本次取货层一致，写 B+2=1、B+4=作业层，等待允许进入后提交 `Stage=get` 并清 `LastPutUser`。两者实际写入发生在软件状态提交之前，旧缓存未允许进入时仍可能已写 PLC。

旧 `entering` 写 B+2=2；`leaved`/`release` 写 B+2=4，release 删除调用者最早预约，取货后的 `Stage` 清空，放货之后保留货物阶段。`gofloor` 测试入口和生产函数存在，生产函数取 `ReserveGoFloor` 写 B+3。默认 `applyenterpickup/applyenterrelease/entering/leaved/gofloor` 配置名称带 `_for_testing`，RCS 按生产授权后的明确阶段映射寄存器，禁止由通用测试动作直接操作设备。

### 8.3 RCS 跨层货物运输状态机

```mermaid
flowchart TD
    A[预约货物提升机及两层工位] --> B[源层放货请求 0008 + 入口楼层 + 目标楼层]
    B --> C{当前源层/允许进入/平台可放}
    C -->|是| D[0002/源层车进入并放货]
    D --> E{货物在位/交接确认/车辆退出}
    E -->|是| F[0004/保留提升机货物占用]
    F --> G[通过 PLC 联锁运往目标层]
    G --> H{目标层到位/有货/目标取货授权}
    H -->|是| I[目标侧申请取货 0001 + 入口楼层]
    I --> J[许可后 0002/目标车取货]
    J --> K{货物不在位/目标车持货且离开}
    K -->|是| L[0004/握手结束/释放提升机]
    C -->|异常| X[保持原授权和货物位置/对账]
    E -->|异常| X
    H -->|异常| X
    K -->|异常| X
```

| 阶段 | 条件、动作与持有规则 |
| --- | --- |
| `RESERVED` | 按 `cargoTransferId+loadId` 创建一次运输单，绑定源/目标工位、两楼层、货物相容性、平台空且无未决货物。源车与目标车分别获得阶段授权，但平台资源始终由同一运输单持有 |
| `PUT_REQUESTED` | 使用 PLC 已确认顺序 B+2=8、B+4=源层、B+3=目标层。必须确认当前 PLC 握手联锁保证这一顺序不会在人员/车体未清空前运动；设备若要求楼层先写、命令最后触发，则以独立现场 profile 配置及签收后的顺序执行。每步前复查许可并记录局部执行 |
| `PUT_ALLOWED` | 等待源层就绪、新鲜 `allowedEnter=true`、货物位为 false；写 B+2=2，再允许源车进入并放货 |
| `CARGO_LOADED` | 机器人放货终态及平台 `cargoPresent=true` 一致，交接确认货物到提升机。源车退出且车尾清空后写 B+2=4。只释放源车的已确认清空资源，提升机及货物记录继续持有 |
| `CARGO_MOVING` | 部分 PLC 可能在放货退出握手后按照预设目标自动运送，部分需独立 `move` 写 B+3=目标层。明确 profile `moveTrigger=ON_EXIT/TARGET_WRITE`，避免重复触发。由现场 PLC 联锁确认允许运行、所有相关进入通道清空后推进 |
| `AT_TARGET` | 读取 `currentPlcFloor` 等于目标、停层条件、货物在位，目标层工位可用；目标侧车辆依据运输单预约取货 |
| `GET_REQUESTED` | 写 B+2=1 和 B+4=目标层（旧 get 写它的作业当前层），等待新鲜 `allowedEnter=true`、货物仍在位，写 2 后授权目标车取货 |
| `CARGO_UNLOADED` | 机器人取货成功、平台 `cargoPresent=false` 与目标货物身份一致，确认目标车持货，车尾退出后写 4，完成 PLC 确认的退出握手 |
| `RELEASED` | 核心提交货物所在位置和交接最终结果，确认平台无货、进入通道清空、无未决移动/请求后释放提升机整体授权。PLC 命令清零行为在 profile 签收，旧正常 release 只写 4 |

同一源层放货失败，重试须确认平台未装货且仍属于原运输单，避免第二次送入。目标层取货失败时平台仍持有该货物，禁止另一运输单放货；可按原货物任务重新授权经确认可接货的车辆。源层退出后禁止将 `User` 清空理解为提升机空闲，平台货物跨层期间一直持有。楼层不符、货物位前后矛盾、许可过期、PLC 失联或部分寄存器写入时向核心发布 UNKNOWN，保留运输单、货物位置和授权，待重新读取、现场确认或按原命令恢复。

## 9. 已识别源码风险及 RCS 回归要求

| 编号 | 代码证据与风险 | RCS 必须实现的保护 |
| --- | --- | --- |
| R-P01 | `charger.py:431–521,613–753` 中 UDP 方法局部直接用返回 `(ok,message)` 的 tuple 做真假判断，失败 tuple 在 Python 仍为真；停充超时 fallback 可返回成功 | Go 检查明确错误及发送结果，物理完成基于新状态，停充超时保持授权，避免车辆带杆离开 |
| R-P02 | `ChargerStatus/service/charger.py` 先访问 `data[0/1]` 再 unpack，短帧可异常；TCP `recv` 一次、复用已关闭 socket 等边界 | 严格长度/CRC/来源校验，TCP 完整读、有效重连，测试拆帧/错误帧/断线 |
| R-P03 | 旧状态按 Host 或 `modbus:raw:{host}` 聚合，不能区分同地址多端口/从站，缓存缺少可信时间时可能继续使用 | 设备物理身份完整隔离，校验采集时间和配置版本，失效缓存不进入许可/结果判定 |
| R-P04 | `door.py:92,199` 和多个输送/提升动作使用发令前缓存判定到位/允许进入；部分 handler 先写 owner 再控制或先控制再写 owner | 核心先授权并固定命令，适配器分步骤记录，按新鲜反馈和握手关联推进；无证据时对账 |
| R-P05 | `ModbusGateway/service/modbus.py:279–350` 中电梯通用命令 offset=1 对应当前层字，与实际门指令 B+3 不一致 | 独立电梯 profile，只允许门/目标层寄存器和维护复位，地址与动作全覆盖测试 |
| R-P06 | 旧客户端多处 `channel > len(map)` 的校验没有覆盖等于数组长度；状态侧输送/电梯等复位表的占位差异易越界 | 严格校验业务通道范围，按明确公式及表测试首末和非法通道，任何非法值写计数为 0 |
| R-P07 | 电梯 `_for_testing` 默认路由、提升机 `_for_testing` 开放低层动作，旧 owner/禁用/授权检查不一致 | 所有有副作用动作走核心许可、设备阶段、owner、生产代次控制；测试跨车、跨站点、已过期授权 |
| R-P08 | 提升机 `put/get` 多次独立写入，随后根据缓存许可才提交 Stage，失败时可能有实际 PLC 变化；release 软件清理阶段不等于平台空 | 原命令持久化、小步写入、部分失败查询及货物占用持续保护 |
| R-P09 | 多处控制客户端构造只传 Host/Port，状态客户端可读取配置 SlaveId，存在读写不同从站风险 | 读写统一使用已冻结的 endpoint，单元测试 unitId=非1 和多从站隔离 |
| R-P10 | `drumeline.py` 的允许进入和命令位无货物真实反馈；电梯只见楼层和门位，门位无人员/车辆占用；虚拟桩可伪造在位 | 维持真实反馈和业务状态独立，完整联锁所需证据缺失时冻结；现场签收约定传感器和设备控制逻辑 |
| R-P11 | 旧全局复位可能影响所有通道，清命令/软件 Release 可能与机械状态不同步 | 正常控制禁全局复位，复位只在审批维护范围及安全条件下执行，复位后重新观测与对账 |
| R-P12 | 旧网关根据写返回/缓存判断请求成功，部分低层命令采用即时重试，设备没有原生请求 ID | 同命令单通道串行，持久尝试记录；若网络返回不明先查询，再依据可证明幂等或现场结果决定重新发送 |

### 9.1 统一错误和诊断映射

复用 RCS `Issue` 及错误处理入口。下表为建议的设施原因码，若仓库已有同义公共错误码直接复用，原厂错误码及原始状态字单独记录。错误须包含 `siteId/deviceId/commandId/profileRevision`、实际阶段、时间及是否存在未知副作用，控制台按原因展示。

| 场景 | RCS 原因码 | 处置与结果 |
| --- | --- | --- |
| 参数、设备类型或通道非法 | `INVALID_REQUEST` / `DEVICE_NOT_CONFIGURED` | 拒绝发送，不改物理状态 |
| 非持有者、旧代次或维护权限不符 | `COMMAND_NOT_PERMITTED` | 写计数 0，审计 |
| 设备禁用、被占用 | `DEVICE_DISABLED` / `RESOURCE_BUSY` | 新动作拒绝或等待，保持已有资源 |
| 设备反馈尚未到位 | `DEVICE_NOT_READY` | 当前动作处于 waiting/running，按反馈继续，超时进入对账 |
| 通信失败、状态过期、状态矛盾 | `DEVICE_OFFLINE` / `STATE_STALE` / `STATE_CONFLICT` | 不放行，保持未知占用、告警 |
| 设备故障位有效 | `DEVICE_FAULT` | 冻结受影响步骤，记录原始故障位 |
| 发送结果/复合写入结果不明 | `DEVICE_RESULT_UNKNOWN` | 查询原命令并保护授权 |
| 现场协议或证据能力不完整 | `DEVICE_CAPABILITY_MISSING` | 生产控制禁用，允许诊断 |

旧充电错误 `Code=100010` 表示机器人未到位、100011/100012 表示启停发送失败、100013 表示等待完全停充，100027 表示机器人不可使用该桩，100028 表示被其他机器人占用。这些是旧 handler 的业务错误语义，迁移时保留诊断关联；其他设备的旧 `ERROR_100xx` 常量在各自类中定义，不能假设相同后缀等于相同设备错误。

## 10. 开发工作包与交付边界

外设属于基础执行功能，按照当前 RCS 需求基线归入 V1.2 现场基础完善、D12/D13/D20 等任务，不扩展高级算法研发范围。可先交付驱动、独立仿真及所有软件联锁测试，再按已冻结设备资料完成现场签收。D12 具体拆分如下：

| 工作包 | 依赖 | 开发内容 | 验收用例 |
| --- | --- | --- | --- |
| D12-P1 公共设施契约、配置、状态 | D01/D07、D13 命令许可和数据契约 | 五类类型及旧 lift 迁移，Schema、状态/能力、可靠命令及现场/模拟工厂 | P-01–P-08、P-35–P-37 |
| D12-P2 Modbus 共享传输 | P1 | FC03/06/16、字节和地址校验、连接池、限流、状态新鲜度、测试 PLC | P-01–P-08、P-36–P-38 |
| D12-P3 充电桩 | P1 | UDP/TCP 编解码、虚拟桩、启停和回零反馈、现场能力 | P-09–P-15 |
| D12-P4 电动门 | P2 | 通道门和 RemoteIO、通行、开关、清零/复位 | P-16–P-21 |
| D12-P5 电梯 | P2、D09 地图楼层契约 | 双门、呼梯/关门/目标层/开门/释放、跨楼层 | P-22–P-26 |
| D12-P6 输送线 | P2、D05/D13 交接 | 双向取放握手、货物结果/退出、必要 HTTP profile 配置 | P-27–P-30 |
| D12-P7 提升机 | P2、D05/D09/D13 | 双车跨层货物运输，入口/目标地址和阶段、货物连续持有 | P-31–P-34 |
| D13/D14/D25 联动 | P1–P7 | 核心许可与事件对账、地图与交通资源、主数据、充电及交接、接管保护 | P-06–P-08、P-22–P-37 |
| D19 自动化综合验证 | P1–P7 | 五类模拟设备协议、集成回归、容量和异常注入 | P-01–P-38 |
| D20 实物签收 | D19、实际设备协议和地图 | 每个已用 profile 的线缆/网络/反馈/控制/联锁/多车/重启验收 | P-39–P-43 及对应自动化用例 |

开发顺序先公共能力和传输，再实现设备 profile。五类驱动之间可独立完成编解码与仿真，跨设备调度集成依赖核心许可、交接及地图资源。配置和控制台复用 `rcs-api` 的设备管理与诊断入口。

## 11. 可执行测试规格

以下用例均需从真实的驱动或 gRPC/核心入口执行，不通过直接写模拟领域状态伪造行为。传输测试使用独立 TCP/UDP 模拟服务（仅回环地址、随机测试端口）、源码规则构造的帧和可控事件时钟。断网、超时、断电、异常帧和重启由模拟 PLC/桩/机器人注入。仿真记录发送次数、地址、值、前后状态、资源持有、交接证据和告警。

| ID | 前置及操作输入 | 必须断言的结果 |
| --- | --- | --- |
| P-01 | 五类 profile 配置、检查通道边界（门0/1/10、电梯1/5、线1/15、提升1/4），非法 -1、0（除 RemoteIO）或上界+1 | 地址与§3 完全一致；非法配置拒绝启用、零网络写；原 RCS lift 与旧 WCS lift 显式迁移正确 |
| P-02 | 回环 PLC 收发 §3.3 全部帧、非1 unitId、FC06/FC16 单字、RemoteIO FC16 | 发送字节完全相同，读取解析准确，响应校验通过 |
| P-03 | 注入错误 transactionId、unitId、长度、异常码 83 02、多/少寄存器 | 明确错误且不刷新采集成功时间、不判动作成功、连接可安全恢复 |
| P-04 | 两设备同 host 不同 port/slave，各回不同状态，再组合共享端点的不同通道 | 状态不串、写目标正确，同一 PLC 请求串行 |
| P-05 | 注入空缓存、3 s 过期采样、旧会话及倒序采样 | FRESH 不成立，保持先前物理保护；迟到消息不推进当前命令 |
| P-06 | 授权合法请求重复 10 次；同 commandId 改参数；新 commandId 争抢相同通道 | 同请求仅一个物理动作、改参数拒绝、争抢安全排队/拒绝 |
| P-07 | 旧站点代次、非核心身份、越站点、过期许可、维修接管；请求在队列中等到许可失效 | 实际 PLC 写入及 UDP/TCP 控制计数均为 0，核心记录拒绝 |
| P-08 | PLC 执行写后丢回包，适配器重启；另测确实未发送 | 前者 Unknown 并按原 commandId 读回对账，禁止新命令覆盖；后者确认未执行方可重试 |
| P-09 | 充电命令编解码及 §4 四个状态帧 | 启停/查询字节和 CRC 高/低顺序匹配，全部状态位准确 |
| P-10 | UDP 16/18字节、错CRC、错地址/功能、未知来源；TCP 17 字节分3次返回及连接断开再恢复 | 坏帧均不刷新状态；合法拆帧准确重组；来源隔离及恢复后全量快照 |
| P-11 | 两车申请同桩，同车重复预约；白名单外车辆、禁用桩、功率配额不足、未到位 | 预约唯一，合法重复幂等；非法申请和未到位阶段零启充物理写 |
| P-12 | 在位帧→发 START→充电帧→结束帧→STOP→回零帧→机器人退出/桩无在位 | 完整业务链，实际充电位确认开始，停充后才能移动，尾部清空后释放 |
| P-13 | STOP 回包成功但 charging=1，或 charging=0 但杆未回零；超时5秒/更长 | 保持 STOPPING/UNKNOWN、禁止离桩及转配，不因回执/重试次数自动释放 |
| P-14 | 实体桩充电中断电，虚拟桩只有软件启动标志且无车端充电反馈 | 失联告警及原资源保留；虚拟桩无证据不得成功；恢复后对账 |
| P-15 | wrong owner 发 stop/release，合法 stop_only 后未离桩即 release，故障下复位 | wrong owner 零写；保持桩位与电源保护；复位需维护授权并读回 |
| P-16 | 门通道1/10 的 §5 状态，发送 open/close/clear 单字 | 地址/位正确，开关到位与命令回显独立 |
| P-17 | RemoteIO 0 通道打开、关闭、清零、分别读两组字 | FC16 两字恰好为 [1,0]/[0,1]/[0,0]，反馈能力区分，无虚构故障位 |
| P-18 | 开回执成功但限位未到；开关限位同时1或故障位1 | 不放行机器人，状态 waiting 或隔离，产生告警 |
| P-19 | 两车争门，车尾未清空、门区失联或新障碍反馈；然后清空 | 原会话持有、零违规关门；清空并得到许可后才关门 |
| P-20 | `waitClosed=false`，关门响应后限位仍未到；之后限位和清零返回 | 可受理异步动作，设备阶段不会提前成功；最后确认关门并释放适用资源 |
| P-21 | 门复位通道10、RemoteIO reset；非维护角色、门区占用 | 维护合法时写 0x0000=0x020A 或 0x3008=[0,0]；未授权零写，未清空占用保护 |
| P-22 | 电梯通道1/5 读 5 字、门命令1/2/4/8、目标层1/3、清零 | B+3 与 B+4 写准确；当前层 B+1 不被生产动作写；故障等位准确 |
| P-23 | 电梯初在F2，源F1前门、目标F3后门；机器人进出证据依次到达 | 源层请求、前开、入梯、前关、目标层、后开、出梯、清命令顺序；全程持有轿厢 |
| P-24 | 正在关门但机器人未到安全位、目标层寄存器回显3而当前层1、前后门反馈冲突 | 不允许运行或出梯；不会将目标值回显当作停层 |
| P-25 | 两车排队，第一辆在轿厢时断网/人工接管；注入 30 秒等待预约过期及重复旧会话 | 等待请求可过期，当前轿厢不被抢占，旧会话无释放权；恢复对账 |
| P-26 | 目标出口堵塞、目标地图版本未准备、目标侧门无证明 | 停止下阶段授权，保留轿厢与必要出口保护；有证据后恢复 |
| P-27 | 输送线1执行取货、15 执行放货；允许进入位随后变化 | 字顺序 1→2→4 与 8→2→4 正确；复位为 0x0401/0x040F；清零按 profile |
| P-28 | 许可未返回/旧许可仍为高，尝试重复同请求；车辆提前驶入请求 | 不发新物理申请或驶入，直到可靠当前许可关联；超时保持原命令 |
| P-29 | 车端取放成功但货物身份/传感器矛盾，或车端未成功却回显 2/4 | 交接不提交成功，工位仍保护，产生待对账记录 |
| P-30 | 第三方离开/停止移动命令，合法退出且车尾清空；若启用 surui 则回放取放 JSON | 第三方零写，正确退出后允许4；HTTP 方向与 `returnStatus` 极性准确，有反馈条件才成功 |
| P-31 | 提升机通道1/4 读五字；放货源1目标3、目标3取货；B+4/B+3 分别写 | 读取 `IsFull` 准确，入口和目标字准确，当前层 B+1 不写，非法编号/写入零计数 |
| P-32 | 源车 A 放货，目标车 B 取货；平台货物位 0→1→0，F1→F3 | 放货8→进入2→退出4，提升机载货资源持续持有，目标取货1→进入2→退出4；同一 loadId 跨层交接一次 |
| P-33 | 放货命令写成功但后续楼层字失败；恢复后重复原命令/换新运输单 | 记录部分写入且进入 Unknown，保持原运输单，读取后受权继续；新单零写 |
| P-34 | 平台已有货尝试新放货、目标取货层错误、取货失败或货物位与机器人载荷冲突 | 拒绝不安全控制/空载释放，保留平台货物及交接；错误动作和失效许可零写 |
| P-35 | 通过 `PeripheralAdapter` 与 `DeviceEvents` 完成五种设备动作；注入旧序号/旧授权事件、重复回执 | 核心只按当前命令和现场证据推进，授权不受旧事件影响，重复事件只有一次提交 |
| P-36 | 至少 100 个仿真 PLC、1000 个逻辑设备；每端点模拟 20 ms 响应、少量 PLC 失联；持续轮询并下发合法命令 | 连接有界，故障端点不阻塞健康端点，健康控制响应 P95 目标 <250 ms（测试假设，不含物理等待）、采集间隔低于有效期；输出 P95/P99 和写入计数 |
| P-37 | 大量普通遥测/诊断查询、控制事件及告警同时到达；故障恢复和配置切换发生在在途动作 | 控制队列有独立配额，事件可靠；版本未排空不能切换，重启原命令对账；无逐条遥测并发 SQL |
| P-38 | 对电梯和其它通道注入全局复位、特殊地址、越权 raw-write 及协议异常；共享 PLC 上复位一个合法通道 | 普通功能禁止任意地址写/全局复位，合法单复位写精确、其它通道授权和状态保留 |
| P-39 | 实体桩触点/伸缩杆、UDP/TCP、实际正常充电、停充、掉线和恢复（现场批准的安全工况） | 抓包与启停帧、位含义一致，回零和实际离桩条件核验；虚拟方式若使用则核验车端证据 |
| P-40 | 实物电动门两类已部署 profile，正常通行、门未到位、车尾/障碍未清空、关门/清零及维护复位 | 确认限位和安全保护信号、清零时机、等待配置，调度和 PLC 联锁均有效 |
| P-41 | 电梯各楼层/门侧，源层呼梯入梯、目标层移动出梯、目标出口堵塞/接管、故障恢复 | 运行/停层和门协议条件齐全，楼层/地图映射准确，轿厢授权连续，无提前开门/放行 |
| P-42 | 输送线双向交接、实际允入和货物检测、失败/退出与清零，若启用 HTTP 则逐项补报文 | PLC/HTTP 许可、进入/退出关联及真实货物确认，交接和状态与实际一致 |
| P-43 | 提升机源放/跨层移动/目标取、两个不同车辆、满/空/楼层及断线工况 | 核验 PLC 命令顺序、自动移动触发、货物位、实际停层、各阶段释放条件，跨层货物关联不丢失 |

自动化使用 Go 表驱动单元测试、TCP/UDP 真实 socket 仿真、core/periph gRPC 集成测试及业务 E2E。需按研发 skill 的 Go 规范在本机 WSL Ubuntu 18.04 执行，云上亦以 RCS 仓库构建入口为准：

```bash
cd rcs-runtime
gofmt -l ./internal/periph
go vet ./...
go test ./internal/periph/... -count=1
go test ./internal/periph/... -race -count=1
go test ./... -count=1
go build ./cmd/...
```

新增涉及核心/契约的测试同时执行相应包的竞态、集成和现有 E2E。每个任务记录用例 ID、测试命令、运行输出、代码和制品版本；实物签收另提供设备型号、PLC/固件版本、profile 修订、必要抓包及状态/位置证据。仿真通过只能登记仿真验证完成，实际现场签收按项目证据推进。

## 12. 现场能力冻结清单与交付判据

| 设备 | 需现场提供的配置或能力 |
| --- | --- |
| 充电桩 | 实际 IP/端口/UDP 来源与接收端、状态推送间隔、TCP 控制应答格式、手自动位极性、杆到位与回零的实际动作含义、虚拟桩车端业务协议 |
| 电动门 | PLC 版本与通道、RemoteIO 读写支持、开关门命令保持及清零时机、关门等待策略、防夹/障碍/人员保护回路的调度证据来源 |
| 电梯 | 楼层码、门侧、当前层的实际含义及停层/允许运行信号、门锁和占用能力、命令清零与停层语义，源/出口等待位及地图 |
| 输送线 | 允入位复位/请求周期、货物存在和传输完成信号、退出/清零握手、车体与工位占用，必要 HTTP 项目的完整状态接口 |
| 提升机 | 楼层/货物在位反馈、平台载荷规格和禁止进入条件、放货指令及楼层写入顺序、自动移动触发条件、停层/门锁信号、取货及退出复位语义 |

五类设备驱动、配置、状态接口、核心授权与任务阶段、异常对账、告警和仿真测试全部实现，且 P-01–P-38 适用项通过后，可完成软件开发验收。生产启用按实际部署的 profile 完成 P-39–P-43 及该项目使用工况的签收；存在未确认物理联锁或能力缺口的设备保持生产控制禁用，配置及诊断界面可明确展示原因。本文可直接作为 DeepSeek 打开 D12-P1 至 P7 开发任务、编写 Go 代码、模拟器、测试用例和提交验收证据的输入。
