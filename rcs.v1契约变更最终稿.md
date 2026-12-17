# rcs.v1 契约变更最终稿（已冻结，可直接照改）

- 基线：提交 `17295ad`
- 冻结依据：[契约冻结决策清单.md](契约冻结决策清单.md)（Q1–Q16 于 2026-12-17 全部按推荐答案通过）
- 上游设计：[契约变更方案-地图编辑器与VDA5050网关.md](契约变更方案-地图编辑器与VDA5050网关.md)
- 变更文件：`rcs-architecture/proto/rcs/v1/release.proto`、`device.proto`、`common.proto`
- 状态：**契约已冻结，待实现**。本文不改实际 proto、不生成代码、不改业务代码、不提交 Git
- 照改规则：只追加字段/消息/方法；不删除、不改号、不复用编号；所有新字段名为 lowerCamelCase；`optional` 仅用于“未声明 ≠ 零值”的字段

---

## 1. 冻结决策索引

| 编号 | 冻结结论 | 契约落点 |
| --- | --- | --- |
| Q1 | permit 维持 `DeviceEvents` 单一归属，不加镜像 RPC | `core.proto:28` 不变；`CheckCommandPermitRequest.protocolRef = 6` |
| Q2 | 核心分配序号并持久化，适配器只校验 | `RobotOrder.startSequence = 5`；`ProtocolCommandRef.lastSequenceId = 6` |
| Q3 | 释放边界为绝对序号上界（含），续单锚点不重复释放 | `RobotOrder.releasedThroughSequence = 6` + 规则 R2 |
| Q4 | 业务阶段为订单级，取+放拆单 | `RobotOrder.businessPhase = 7`；`RouteNode` 不加阶段字段 |
| Q5 | 本期 4 个转向约束值，9 号预留给 `minTurnRadiusM` | `MapNode.turnConstraint = 8`；`MapNode` 9 号不声明 |
| Q6 | 几何固定 4 点三次贝塞尔，含首末端点 | `MapEdge.geometryPoints = 11` + 规则 R6 |
| Q7 | 左右宽度相对 `from→to`，未声明=未知 | `MapEdge.leftWidthM/rightWidthM = 12/13` |
| Q8 | 显式限速 > 车型能力 > roadClass；`nominalTravelMs` 只估计 | `MapEdge.speedLimitMps = 14`；`MapRegion.speedLimitMps = 4` |
| Q9 | 设施方向相对设施，跨层成对声明 | `FacilityBinding.direction = 3` + 规则 R4 |
| Q10 | 容量放连接级，缺省 1 | `MapConnection.capacity = 15` |
| Q11 | 场景放文档内，跨图按 `sceneId` 聚合校验 | `MapDocument.scenes = 12` |
| Q12 | 导入候选持久化，TTL 30 分钟 | `ImportPreview.importId = 1`、`expiresAt = 11`；`ApplyImportRequest.importId = 5` |
| Q13 | 导入 client-streaming，首帧 header | `PreviewImport(stream ImportUploadChunk)` |
| Q14 | 只导出草稿文档，首帧 manifest | `ExportDraft → stream DraftExportChunk` |
| Q15 | 本期落地清单格式版本，新编译器写 `v2` | `ReleaseManifest.formatVersion = 3` |
| Q16 | `rcs-map` 单版本切换，旧版本禁止回写 | 部署规则，无 proto 字段 |

---

## 2. `common.proto`

仅扩展 `Issue`，`RequestContext.dispatchEpoch`（3 号）**不动**。

```proto
message Issue {
  enum Severity {
    SEVERITY_UNSPECIFIED = 0; // 未声明：由 ValidationReport.passed 兜底（passed=false 视为 BLOCKING）
    SEVERITY_INFO = 1;
    SEVERITY_WARNING = 2;
    SEVERITY_BLOCKING = 3;
  }
  string code = 1;
  string subject = 2;   // 保留：旧调用方的自由文本对象描述
  string message = 3;
  Severity severity = 4;
  string documentId = 5;
  string objectId = 6;
  string fieldPath = 7;
}
```

兼容说明：新增字段在设备拒绝、`ErrorDetail.issues` 等旧场景为空，不改变既有解析；旧调用方忽略即可。

---

## 3. `release.proto`

新增导入：`import "google/protobuf/timestamp.proto";`（`Timestamp` 用于 `validatedAt/expiresAt/generatedAt/createdAt`）。既有 `struct.proto`、`common.proto` 导入不变。

### 3.1 `MapRelease` 服务（完整签名）

```proto
service MapRelease {
  // 现有 8 个方法：名字、编号语义均不变
  rpc CreateDraft(CreateDraftRequest) returns (DraftView);
  rpc GetDraft(GetDraftRequest) returns (DraftView);
  rpc GetDraftDocument(GetDraftDocumentRequest) returns (DraftDocument);
  rpc UpdateDraftDocument(UpdateDraftDocumentRequest) returns (DraftView);
  rpc ValidateDraft(ValidateDraftRequest) returns (ValidationReport);
  rpc RequestRelease(RequestReleaseRequest) returns (ReleaseView);
  rpc GetRelease(GetReleaseRequest) returns (ReleaseView);
  rpc FetchReleaseArtifact(FetchReleaseArtifactRequest) returns (stream ArtifactChunk);

  // 本期新增 7 个
  rpc ApplyDraftChanges(ApplyDraftChangesRequest) returns (DraftView);
  rpc PreviewRoute(PreviewRouteRequest) returns (PreviewRouteReply);
  rpc PreviewImport(stream ImportUploadChunk) returns (ImportPreview);
  rpc ApplyImport(ApplyImportRequest) returns (DraftView);
  rpc ExportDraft(ExportDraftRequest) returns (stream DraftExportChunk);
  rpc GetDraftDiff(GetDraftDiffRequest) returns (DraftDiffReply);
  rpc ListReleases(ListReleasesRequest) returns (ListReleasesReply);
}
```

### 3.2 地图模型（完整声明）

```proto
message MapPoint {
  double xM = 1;
  double yM = 2;
}

message MapNode {
  enum NodePurpose {
    NODE_PURPOSE_UNSPECIFIED = 0;
    NODE_PURPOSE_WAYPOINT = 1;
    NODE_PURPOSE_PASS_THROUGH = 2; // 要求 waitingCapacity=0
    NODE_PURPOSE_WAITING = 3;
    NODE_PURPOSE_STATION = 4;
    NODE_PURPOSE_STORAGE = 5;
    NODE_PURPOSE_CHARGING = 6;
    NODE_PURPOSE_DOCKING = 7;
    NODE_PURPOSE_RAIL_ENTRY = 8;
  }
  enum TurnConstraint {
    TURN_CONSTRAINT_UNSPECIFIED = 0;
    TURN_CONSTRAINT_FREE = 1;
    TURN_CONSTRAINT_NO_IN_PLACE_TURN = 2;
    TURN_CONSTRAINT_EXIT_HEADING_ONLY = 3;
    TURN_CONSTRAINT_REVERSE_ENTRY_REQUIRED = 4;
  }

  string nodeId = 1;
  Pose pose = 2;
  uint32 waitingCapacity = 3;
  string stationPointId = 4;
  repeated string allowedActions = 5;    // 保留，不删除
  NodePurpose purpose = 6;
  repeated double allowedHeadingRad = 7; // 空=不限；弧度
  TurnConstraint turnConstraint = 8;
  // 9 号预留给后续 optional double minTurnRadiusM，本期不声明
}

message MapEdge {
  enum RoadClass {
    ROAD_CLASS_UNSPECIFIED = 0;
    MAIN = 1;
    BRANCH = 2;
  }
  enum TravelDirection {
    TRAVEL_DIRECTION_UNSPECIFIED = 0;  // 未声明：按车型能力与几何推导，旧图按正向
    TRAVEL_DIRECTION_FORWARD_ONLY = 1; // 车头朝 toNodeId
    TRAVEL_DIRECTION_REVERSE_ONLY = 2; // 倒车通过（车头朝 fromNodeId）
    TRAVEL_DIRECTION_BOTH = 3;
  }

  string edgeId = 1;
  string fromNodeId = 2;
  string toNodeId = 3;
  RoadClass roadClass = 4;
  double lengthM = 5;
  uint32 nominalTravelMs = 6;            // 仅估计回退，不参与通行判定
  repeated string allowedVehicleTypes = 7;
  repeated string conflictGroupIds = 8;
  optional double maxLoadKg = 9;
  string segmentId = 10;                 // 正反向共享；空=无共享
  repeated MapPoint geometryPoints = 11; // 固定 4 点 P0..P3（含首末端点），from→to；空=直线
  optional double leftWidthM = 12;       // 沿 from→to 左侧；未声明=未知，不按 0
  optional double rightWidthM = 13;      // 沿 from→to 右侧；未声明=未知，不按 0
  optional double speedLimitMps = 14;    // 米/秒；缺省按车型与 roadClass
  TravelDirection travelDirection = 15;
}

message FacilityBinding {
  enum FacilityType {
    FACILITY_TYPE_UNSPECIFIED = 0;
    FACILITY_TYPE_GATE = 1;
    FACILITY_TYPE_ELEVATOR = 2;
    FACILITY_TYPE_CONVEYOR = 3;
    FACILITY_TYPE_TRANSFER = 4;
    FACILITY_TYPE_OTHER = 5;
  }
  enum Direction {
    DIRECTION_UNSPECIFIED = 0;
    DIRECTION_INBOUND = 1;  // 相对设施：车辆进入设施
    DIRECTION_OUTBOUND = 2; // 相对设施：车辆驶出设施
    DIRECTION_THROUGH = 3;  // 穿越（门/共享通道）
  }
  string facilityId = 1;
  FacilityType type = 2;
  Direction direction = 3;
  string facilityConfigId = 4; // 引用 04 已登记的设施能力配置
}

message VehicleTypeLimit {
  string vehicleTypeId = 1;
  optional double maxLoadKg = 2;
  optional double maxWidthM = 3;
  optional double maxLengthM = 4;
  optional double maxHeightM = 5;
  repeated string requiredCapabilityIds = 6;
}

message MapConnection {
  enum ConnectionType {
    CONNECTION_TYPE_UNSPECIFIED = 0;
    CONNECTION_TYPE_SAME_FLOOR = 1;
    CONNECTION_TYPE_CROSS_FLOOR = 2;
    CONNECTION_TYPE_CROSS_DOMAIN = 3;
    CONNECTION_TYPE_FACILITY_PASSAGE = 4;
  }

  string connectionId = 1;
  string fromMapId = 2;
  string fromNodeId = 3;
  string toMapId = 4;
  string toNodeId = 5;
  string fromDomainId = 6;
  string toDomainId = 7;
  repeated string physicalResourceIds = 8;
  repeated string allowedVehicleTypes = 9;
  ConnectionType connectionType = 10;
  string fromDockNodeId = 11;               // 源图落点，属于 fromMapId
  string toDockNodeId = 12;                 // 目标图落点，属于 toMapId
  FacilityBinding facility = 13;
  repeated VehicleTypeLimit vehicleTypeLimits = 14;
  optional uint32 capacity = 15;            // 未声明=1；0=禁止通行
}

message MapRegion {
  enum RegionKind {
    REGION_KIND_UNSPECIFIED = 0;
    REGION_KIND_DISPLAY = 1;
    REGION_KIND_SPEED_LIMIT = 2;
    REGION_KIND_NO_ENTRY = 3;
    REGION_KIND_STORAGE = 4;
    REGION_KIND_RAIL_ENTRY = 5;
  }
  string regionId = 1;
  RegionKind kind = 2;
  repeated MapPoint polygon = 3;
  optional double speedLimitMps = 4;
  repeated string allowedVehicleTypes = 5;
  string displayLabel = 6;
}

message MapNodeRef {
  string mapId = 1;
  string nodeId = 2;
}

message MapScene {
  string sceneId = 1;
  string displayName = 2;
  repeated string mapIds = 3;
  repeated MapNodeRef entryPoints = 4;
  repeated string allowedVehicleTypes = 5;
  // 不引入 workflowId/WorkflowRef（用户已确认暂缓）
}

message MapDocument {
  string mapId = 1;
  string floorId = 2;
  string areaId = 3;
  string domainId = 4;
  string frameId = 5;
  repeated MapNode nodes = 6;
  repeated MapEdge edges = 7;
  repeated ConflictGroup conflictGroups = 8;
  repeated MapConnection connections = 9;
  repeated ExternalStationBinding externalStations = 10;
  repeated MapRegion regions = 11;
  repeated MapScene scenes = 12;
}
```

### 3.3 草稿写入与路线预览

```proto
message DraftDocumentChange {
  string documentId = 1; // 权威值；putDocument.documentId 必须为空或相同
  oneof change {
    DraftDocument putDocument = 2;
    bool remove = 3; // true=删除（追加墓碑）
  }
}

message ApplyDraftChangesRequest {
  RequestContext context = 1;
  BusinessActor actor = 2;
  string operationId = 3;          // 站点内幂等键
  string draftId = 4;
  uint64 expectedDraftRevision = 5;
  repeated DraftDocumentChange changes = 6; // 空=422；documentId 重复=422
}

enum RoutePreviewMode {
  ROUTE_PREVIEW_MODE_UNSPECIFIED = 0; // 显式非法：422 INVALID_REQUEST
  ROUTE_PREVIEW_MODE_TOPOLOGY = 1;
  ROUTE_PREVIEW_MODE_TRAVERSABLE = 2;
}

message RouteLoad {
  optional double massKg = 1;
  optional double lengthM = 2;
  optional double widthM = 3;
  optional double heightM = 4;
}

message RouteSegment {
  enum Kind {
    KIND_UNSPECIFIED = 0;
    KIND_EDGE = 1;
    KIND_CONNECTION = 2;
  }
  Kind kind = 1;
  string mapId = 2;                 // 平面段所属图；连接段为 fromMapId
  string toMapId = 3;               // 仅连接段
  string objectId = 4;              // edgeId 或 connectionId
  string fromNodeId = 5;
  string toNodeId = 6;
  double distanceM = 7;             // 仅平面距离；连接段为 0
  uint64 estimatedTravelMs = 8;
  repeated string physicalResourceIds = 9;
}

message PreviewRouteRequest {
  RequestContext context = 1;
  BusinessActor actor = 2;
  string draftId = 3;
  uint64 draftRevision = 4;
  string sceneId = 5;               // 空=不做场景约束
  RoutePreviewMode mode = 6;
  MapNodeRef from = 7;
  MapNodeRef to = 8;
  string vehicleTypeId = 9;
  optional double headingRad = 10;  // 缺省取 from.pose.headingRad；都没有返回待补条件
  RouteLoad load = 11;              // 缺省按空载
}

message PreviewRouteReply {
  string draftId = 1;
  uint64 draftRevision = 2;
  string sceneId = 3;
  bool reachable = 4;               // 试算成功但不可达=false，RPC 仍 OK
  repeated RouteSegment segments = 5;
  double distanceM = 6;
  uint64 estimatedTravelMs = 7;
  repeated Issue issues = 8;
}
```

### 3.4 导入预览与提交

```proto
enum ImportFormat {
  IMPORT_FORMAT_UNSPECIFIED = 0;
  IMPORT_FORMAT_SIMULATOR_GEOMETRY = 1;
  IMPORT_FORMAT_MAP_EDITOR_EXPORT = 2;
  IMPORT_FORMAT_RCS_MAP_PACKAGE = 3;
  IMPORT_FORMAT_WAREHOUSE_LAYOUT_RESULT = 4;
}

message ImportUploadHeader {
  RequestContext context = 1;
  BusinessActor actor = 2;
  string draftId = 3;
  uint64 draftRevision = 4;
  ImportFormat format = 5;
  string formatVersion = 6;   // 空=按 format 默认
  string sourceRef = 7;       // 布局结果填 requestId
  uint64 totalSizeBytes = 8;  // 0=未知
  bytes sha256 = 9;           // 空=服务端计算；非空必须匹配
}

message ImportUploadChunk {
  oneof content {
    ImportUploadHeader header = 1; // 必须首帧且仅一次
    bytes data = 2;
  }
}

message ImportIdMapping {
  string sourceId = 1;
  string targetId = 2;
  string targetMapId = 3;
  MapObjectKind kind = 4; // NODE/EDGE/REGION/CONNECTION/EXTERNAL_STATION
}

message ImportDocument {
  string documentId = 1;
  string sourceMapId = 2;
  string suggestedTargetMapId = 3;
  bool suggestedCreateNewMap = 4;
  uint32 nodeCount = 5;
  uint32 edgeCount = 6;
  uint32 regionCount = 7;
  uint32 connectionCount = 8;
  bytes sha256 = 9;
  repeated string unmappedFields = 10;
}

message ImportPendingItem {
  string code = 1;
  string objectId = 2;
  string fieldPath = 3;
  string message = 4;
}

message ImportPreview {
  string importId = 1;       // 服务端签发，绑定站点/草稿/修订/摘要
  string draftId = 2;
  uint64 draftRevision = 3;
  ImportFormat format = 4;
  string formatVersion = 5;
  bytes sourceSha256 = 6;
  repeated ImportDocument documents = 7;
  repeated ImportIdMapping idMappings = 8;
  repeated Issue issues = 9;
  repeated ImportPendingItem pendingItems = 10;
  google.protobuf.Timestamp expiresAt = 11; // 过期后须重新预览
}

message ImportDocumentDecision {
  string documentId = 1;
  string targetMapId = 2;
  bool createNewMap = 3;
}

message ApplyImportRequest {
  RequestContext context = 1;
  BusinessActor actor = 2;
  string operationId = 3;
  string draftId = 4;
  string importId = 5;
  uint64 expectedDraftRevision = 6;
  repeated ImportIdMapping confirmedMappings = 7;
  repeated ImportDocumentDecision decisions = 8; // 空=按预览建议
}
```

### 3.5 导出、差异、发布列表

```proto
message ExportDraftRequest {
  RequestContext context = 1;
  BusinessActor actor = 2;
  string draftId = 3;
  uint64 draftRevision = 4;
  string formatVersion = 5; // 空=服务端默认
}

message DraftExportManifest {
  string draftId = 1;
  uint64 draftRevision = 2;
  string formatVersion = 3;
  repeated ArtifactRef artifacts = 4; // artifactId=documentId
  bytes bundleSha256 = 5;
  uint64 bundleSizeBytes = 6;
  google.protobuf.Timestamp generatedAt = 7;
}

message DraftExportChunk {
  oneof content {
    DraftExportManifest manifest = 1; // 必须首帧
    ArtifactChunk data = 2;           // 复用既有块结构
  }
}

enum MapObjectKind {
  MAP_OBJECT_KIND_UNSPECIFIED = 0;
  MAP_OBJECT_KIND_NODE = 1;
  MAP_OBJECT_KIND_EDGE = 2;
  MAP_OBJECT_KIND_REGION = 3;
  MAP_OBJECT_KIND_CONNECTION = 4;
  MAP_OBJECT_KIND_EXTERNAL_STATION = 5;
  MAP_OBJECT_KIND_CONFLICT_GROUP = 6;
  MAP_OBJECT_KIND_DOCUMENT = 7;
}

enum DiffChange {
  DIFF_CHANGE_UNSPECIFIED = 0;
  DIFF_CHANGE_ADDED = 1;
  DIFF_CHANGE_REMOVED = 2;
  DIFF_CHANGE_MODIFIED = 3;
}

message ObjectDiff {
  string documentId = 1;
  MapObjectKind kind = 2;
  string objectId = 3;
  DiffChange change = 4;
  repeated string fieldPaths = 5;
}

message ReferenceImpact {
  string objectId = 1;
  string referenceKind = 2;
  string referencedId = 3;
  string referencedMapId = 4;
}

message GetDraftDiffRequest {
  RequestContext context = 1;
  BusinessActor actor = 2;
  string draftId = 3;
  uint64 draftRevision = 4;
  string baseReleaseId = 5; // 空=当前激活版本
  uint32 pageSize = 6;
  string pageToken = 7;
}

message DraftDiffReply {
  string draftId = 1;
  uint64 draftRevision = 2;
  string baseReleaseId = 3;
  repeated ObjectDiff objects = 4;
  repeated ReferenceImpact referenceImpacts = 5;
  repeated string affectedDomains = 6;
  repeated string physicalResourceIds = 7;
  repeated Issue issues = 8;
  string nextPageToken = 9;
}

message ListReleasesRequest {
  RequestContext context = 1;
  BusinessActor actor = 2;
  uint32 pageSize = 3;
  string pageToken = 4;                 // 不透明游标，createdAt 倒序
  optional ReleaseView.State state = 5; // 空=全部
}

message ReleaseSummary {
  string activationId = 1;
  string releaseId = 2;
  ReleaseView.State state = 3;
  google.protobuf.Timestamp createdAt = 4;
  string requestedBy = 5;
  string baseReleaseId = 6;
  repeated Issue issues = 7;
}

message ListReleasesReply {
  repeated ReleaseSummary releases = 1;
  string nextPageToken = 2;
}
```

### 3.6 校验报告与发布清单

```proto
message ValidationReport {
  string draftId = 1;
  uint64 draftRevision = 2;
  bool passed = 3;
  repeated Issue issues = 4;
  string compilerVersion = 5;             // 空=未声明
  google.protobuf.Timestamp validatedAt = 6;
}

message ReleaseManifest {
  VersionSet versions = 1;
  repeated ArtifactRef artifacts = 2;
  string formatVersion = 3; // 空=v1（legacy protojson）；新编译器写 v2
}
```

---

## 4. `device.proto`

`RobotAdapter`、`PeripheralAdapter` 两个服务**方法不变**；`DeviceEvents.CheckCommandPermit` 已存在（`core.proto:28`），不新增镜像 RPC。

### 4.1 订单类型化字段

```proto
enum BusinessPhase {
  BUSINESS_PHASE_UNSPECIFIED = 0; // 未声明：适配器按动作推导
  BUSINESS_PHASE_TRAVEL = 1;
  BUSINESS_PHASE_PICK = 2;
  BUSINESS_PHASE_DROP = 3;
  BUSINESS_PHASE_CHARGE = 4;
  BUSINESS_PHASE_PARK = 5;
  BUSINESS_PHASE_RAIL_ENTRY = 6;
}

message RouteNode {
  string nodeId = 1;
  Pose pose = 2;
  repeated DeviceAction actions = 3; // 点动作；actionId 必填且全单唯一
}

message RouteEdge {
  enum TravelDirection {
    TRAVEL_DIRECTION_UNSPECIFIED = 0; // 未声明：按正向
    TRAVEL_DIRECTION_FORWARD = 1;
    TRAVEL_DIRECTION_REVERSE = 2;
  }
  string edgeId = 1;
  string startNodeId = 2;
  string endNodeId = 3;
  repeated DeviceAction actions = 4; // 边动作；actionId 必填且全单唯一
  TravelDirection travelDirection = 5;
}

message RobotOrder {
  string robotOrderKey = 1;
  uint32 updateIndex = 2;
  repeated RouteNode nodes = 3;
  repeated RouteEdge edges = 4;
  optional uint32 startSequence = 5;           // nodes[0] 序号；缺省=旧推导
  optional uint32 releasedThroughSequence = 6; // 释放上界（含）；缺省=旧行为
  BusinessPhase businessPhase = 7;             // 订单级，一单一个阶段
}
```

### 4.2 动作、协议引用与能力

```proto
message DeviceAction {
  enum BlockingType {
    BLOCKING_TYPE_UNSPECIFIED = 0; // 按协议版本/动作模板决定
    BLOCKING_TYPE_NONE = 1;
    BLOCKING_TYPE_SOFT = 2;
    BLOCKING_TYPE_HARD = 3;
  }
  string actionType = 1;
  string parameterSchemaId = 2;
  google.protobuf.Struct parameters = 3; // 对象/数组保持 JSON 类型，禁止二次字符串化
  string relatedCommandId = 4;
  string actionId = 5;                   // 点边动作必填；即时动作空=沿用 commandId
  BlockingType blockingType = 6;
}

message ProtocolCommandRef {
  string protocolVersion = 1;
  string orderId = 2;
  optional uint32 orderUpdateId = 3;
  string actionId = 4;
  string peripheralRequestId = 5;
  optional uint32 lastSequenceId = 6; // 本订单最后已发出序号，核心持久化
}

message DeviceCapabilities {
  string deviceId = 1;
  string profileRevision = 2;
  string protocolVersion = 3;
  repeated SupportedAction actions = 4;
  repeated string mapRevisions = 5;
  bool supportsTypedOrder = 6; // false=只接受基础订单
}
```

### 4.3 发令许可

```proto
// 文件：core.proto（已存在，方法名与签名不变；消息定义共用 device.proto 的声明）
service DeviceEvents {
  // ... 现有其他方法
  rpc CheckCommandPermit(CheckCommandPermitRequest) returns (CheckCommandPermitReply);
}

message CheckCommandPermitRequest {
  RequestContext context = 1;
  DeviceSession target = 2;
  string commandId = 3;
  uint32 attemptNo = 4;
  uint64 deviceControlVersion = 5;
  ProtocolCommandRef protocolRef = 6; // 计划外发的协议引用；nil=跳过比对
}

message CheckCommandPermitReply {
  google.protobuf.Timestamp permittedUntil = 1; // 语义不变
}
```

### 4.4 `SendCommand` 携带方式

`SendCommandRequest` 的 oneof 编号 11–14 **不变**（契约测试已断言）：

```proto
message SendCommandRequest {
  // ... 1–10 不变
  oneof payload {
    RobotOrder robotOrder = 11;   // 点边动作/释放边界/起始序号/业务阶段都在这里
    DeviceAction robotAction = 12;
    DeviceAction peripheralAction = 13;
    PrepareRobotMap prepareRobotMap = 14;
  }
}
```

线协议映射：

| RCS 字段 | VDA 2.1.0 | VDA 3.0.1 | XMover EP 2.0.0 |
| --- | --- | --- | --- |
| `nodes/edges[].actions[]` | `order.nodes[].actions[]`、`edges[].actions[]` | 同左（边不带 start/endNodeId） | 节点动作或根 `actions[]`，按车型模板 |
| `startSequence` + 交错 +2 | `sequenceId` | `sequenceId`（边按序号关联相邻节点） | `sequenceId` |
| `releasedThroughSequence` | `released` | `released` | `released` |
| `travelDirection=REVERSE` | 车型动作/参数表达 | 同左 | 已签收模板（如 `epzl-forkControl`） |
| `businessPhase` | 适配器内部 | 适配器内部 | 根级 `orderType/taskId/taskNodeId/endnode` |

---

## 5. RPC 与 HTTP 映射

| gRPC 全名 | 流式 | HTTP（`/api/v1/sites/{siteId}`） | 结果语义 |
| --- | --- | --- | --- |
| `/rcs.v1.MapRelease/ApplyDraftChanges` | 无 | `PATCH /map-drafts/{draftId}/documents` | 全成或全败，返回新 `DraftView` |
| `/rcs.v1.MapRelease/PreviewRoute` | 无 | `POST /map-drafts/{draftId}/route-preview` | 不可达=OK+`reachable=false`；非法引用 422 |
| `/rcs.v1.MapRelease/PreviewImport` | 客户端流 | `POST /map-drafts/{draftId}/imports/preview`（multipart 转发） | 返回候选与 `importId` |
| `/rcs.v1.MapRelease/ApplyImport` | 无 | `POST /map-drafts/{draftId}/imports/{importId}/apply` | 复用批量事务；过期 422 |
| `/rcs.v1.MapRelease/ExportDraft` | 服务端流 | `GET /map-drafts/{draftId}/export?draftRevision=` | 首帧 manifest，后续数据块 |
| `/rcs.v1.MapRelease/GetDraftDiff` | 无 | `GET /map-drafts/{draftId}/diff?draftRevision=&baseReleaseId=` | 对象级差异+引用影响 |
| `/rcs.v1.MapRelease/ListReleases` | 无 | `GET /releases?pageSize=&pageToken=&state=` | `createdAt` 倒序游标 |
| `/rcs.v1.DeviceEvents/CheckCommandPermit` | 无 | 内部 gRPC | 已存在，仅补 `protocolRef` |

错误映射：无效引用/参数→`INVALID_ARGUMENT`（HTTP 422）；预览预算耗尽→`RESOURCE_EXHAUSTED`（含 `WITH_RETRY`）；幂等键同参复用、异参→`ALREADY_EXISTS`+`IDEMPOTENCY_CONFLICT`；导入候选过期→`IMPORT_EXPIRED`（422）；旧服务不识别新方法→`UNIMPLEMENTED`（HTTP 501/503）。

---

## 6. 字段编号总表

### 6.1 既有消息的追加字段

| 消息.字段 | 编号 | 类型 | 默认/缺省语义 |
| --- | --- | --- | --- |
| `Issue.severity` | 4 | `Issue.Severity` | 0=由 `ValidationReport.passed` 兜底 |
| `Issue.documentId` | 5 | `string` | 空=不适用 |
| `Issue.objectId` | 6 | `string` | 空=不适用 |
| `Issue.fieldPath` | 7 | `string` | 空=不适用 |
| `MapNode.purpose` | 6 | `MapNode.NodePurpose` | 0=未声明，按旧字段语义 |
| `MapNode.allowedHeadingRad` | 7 | `repeated double` | 空=不限 |
| `MapNode.turnConstraint` | 8 | `MapNode.TurnConstraint` | 0=未声明，按车型/几何推导 |
| `MapEdge.segmentId` | 10 | `string` | 空=无共享路段 |
| `MapEdge.geometryPoints` | 11 | `repeated MapPoint` | 空=直线；非空必须 4 点 |
| `MapEdge.leftWidthM` | 12 | `optional double` | 未设置=未知，不按 0 |
| `MapEdge.rightWidthM` | 13 | `optional double` | 未设置=未知，不按 0 |
| `MapEdge.speedLimitMps` | 14 | `optional double` | 未设置=按车型能力与 roadClass |
| `MapEdge.travelDirection` | 15 | `MapEdge.TravelDirection` | 0=未声明，按正向 |
| `MapConnection.connectionType` | 10 | `MapConnection.ConnectionType` | 0=按域名/楼层推导 |
| `MapConnection.fromDockNodeId` | 11 | `string` | 空=无落点声明 |
| `MapConnection.toDockNodeId` | 12 | `string` | 空=无落点声明 |
| `MapConnection.facility` | 13 | `FacilityBinding` | nil=无设施 |
| `MapConnection.vehicleTypeLimits` | 14 | `repeated VehicleTypeLimit` | 空=沿用 allowedVehicleTypes |
| `MapConnection.capacity` | 15 | `optional uint32` | 未设置=1；0=禁止通行 |
| `MapDocument.regions` | 11 | `repeated MapRegion` | 空=无区域 |
| `MapDocument.scenes` | 12 | `repeated MapScene` | 空=场景由发布包声明 |
| `ValidationReport.compilerVersion` | 5 | `string` | 空=未声明 |
| `ValidationReport.validatedAt` | 6 | `Timestamp` | nil=未声明 |
| `ReleaseManifest.formatVersion` | 3 | `string` | 空=v1；新编译器=v2 |
| `RouteNode.actions` | 3 | `repeated DeviceAction` | 空=无点动作 |
| `RouteEdge.actions` | 4 | `repeated DeviceAction` | 空=无边动作 |
| `RouteEdge.travelDirection` | 5 | `RouteEdge.TravelDirection` | 0=未声明，按正向 |
| `RobotOrder.startSequence` | 5 | `optional uint32` | 未设置=适配器旧推导 |
| `RobotOrder.releasedThroughSequence` | 6 | `optional uint32` | 未设置=旧行为 |
| `RobotOrder.businessPhase` | 7 | `BusinessPhase` | 0=未声明，适配器推导 |
| `DeviceAction.actionId` | 5 | `string` | 点边动作必填；即时动作空=commandId |
| `DeviceAction.blockingType` | 6 | `DeviceAction.BlockingType` | 0=按版本/模板 |
| `ProtocolCommandRef.lastSequenceId` | 6 | `optional uint32` | 未设置=旧尝试，无持久序号 |
| `DeviceCapabilities.supportsTypedOrder` | 6 | `bool` | false=只接受基础订单 |
| `CheckCommandPermitRequest.protocolRef` | 6 | `ProtocolCommandRef` | nil=跳过比对 |

### 6.2 新增消息字段区间

| 消息 | 字段编号范围 | 备注 |
| --- | --- | --- |
| `MapPoint` | 1–2 | xM/yM |
| `FacilityBinding` | 1–4 | facilityId/type/direction/facilityConfigId |
| `VehicleTypeLimit` | 1–6 | 车型与载荷上限 |
| `MapRegion` | 1–6 | regionId..displayLabel |
| `MapNodeRef` | 1–2 | mapId/nodeId |
| `MapScene` | 1–5 | sceneId..allowedVehicleTypes |
| `DraftDocumentChange` | 1–3 | documentId + oneof |
| `ApplyDraftChangesRequest` | 1–6 | context..changes |
| `RouteLoad` | 1–4 | mass/length/width/height |
| `RouteSegment` | 1–9 | kind..physicalResourceIds |
| `PreviewRouteRequest` | 1–11 | context..load |
| `PreviewRouteReply` | 1–8 | draftId..issues |
| `ImportUploadHeader` | 1–9 | context..sha256 |
| `ImportUploadChunk` | 1–2 | header/data |
| `ImportIdMapping` | 1–4 | sourceId..kind |
| `ImportDocument` | 1–10 | documentId..unmappedFields |
| `ImportPendingItem` | 1–4 | code/objectId/fieldPath/message |
| `ImportPreview` | 1–11 | importId..expiresAt |
| `ImportDocumentDecision` | 1–3 | documentId/targetMapId/createNewMap |
| `ApplyImportRequest` | 1–8 | context..decisions |
| `ExportDraftRequest` | 1–5 | context..formatVersion |
| `DraftExportManifest` | 1–7 | draftId..generatedAt |
| `DraftExportChunk` | 1–2 | manifest/data |
| `ObjectDiff` | 1–5 | documentId..fieldPaths |
| `ReferenceImpact` | 1–4 | objectId..referencedMapId |
| `GetDraftDiffRequest` | 1–7 | context..pageToken |
| `DraftDiffReply` | 1–9 | draftId..nextPageToken |
| `ListReleasesRequest` | 1–5 | context..state |
| `ReleaseSummary` | 1–7 | activationId..issues |
| `ListReleasesReply` | 1–2 | releases/nextPageToken |

### 6.3 新增枚举取值

| 枚举 | 取值 |
| --- | --- |
| `Issue.Severity` | 0 UNSPECIFIED、1 INFO、2 WARNING、3 BLOCKING |
| `MapNode.NodePurpose` | 0 UNSPECIFIED、1 WAYPOINT、2 PASS_THROUGH、3 WAITING、4 STATION、5 STORAGE、6 CHARGING、7 DOCKING、8 RAIL_ENTRY |
| `MapNode.TurnConstraint` | 0 UNSPECIFIED、1 FREE、2 NO_IN_PLACE_TURN、3 EXIT_HEADING_ONLY、4 REVERSE_ENTRY_REQUIRED |
| `MapEdge.TravelDirection` | 0 UNSPECIFIED、1 FORWARD_ONLY、2 REVERSE_ONLY、3 BOTH |
| `FacilityBinding.FacilityType` | 0 UNSPECIFIED、1 GATE、2 ELEVATOR、3 CONVEYOR、4 TRANSFER、5 OTHER |
| `FacilityBinding.Direction` | 0 UNSPECIFIED、1 INBOUND、2 OUTBOUND、3 THROUGH |
| `MapConnection.ConnectionType` | 0 UNSPECIFIED、1 SAME_FLOOR、2 CROSS_FLOOR、3 CROSS_DOMAIN、4 FACILITY_PASSAGE |
| `MapRegion.RegionKind` | 0 UNSPECIFIED、1 DISPLAY、2 SPEED_LIMIT、3 NO_ENTRY、4 STORAGE、5 RAIL_ENTRY |
| `RoutePreviewMode` | 0 UNSPECIFIED（非法）、1 TOPOLOGY、2 TRAVERSABLE |
| `RouteSegment.Kind` | 0 UNSPECIFIED、1 EDGE、2 CONNECTION |
| `ImportFormat` | 0 UNSPECIFIED、1 SIMULATOR_GEOMETRY、2 MAP_EDITOR_EXPORT、3 RCS_MAP_PACKAGE、4 WAREHOUSE_LAYOUT_RESULT |
| `MapObjectKind` | 0 UNSPECIFIED、1 NODE、2 EDGE、3 REGION、4 CONNECTION、5 EXTERNAL_STATION、6 CONFLICT_GROUP、7 DOCUMENT |
| `DiffChange` | 0 UNSPECIFIED、1 ADDED、2 REMOVED、3 MODIFIED |
| `BusinessPhase` | 0 UNSPECIFIED、1 TRAVEL、2 PICK、3 DROP、4 CHARGE、5 PARK、6 RAIL_ENTRY |
| `RouteEdge.TravelDirection` | 0 UNSPECIFIED、1 FORWARD、2 REVERSE |
| `DeviceAction.BlockingType` | 0 UNSPECIFIED、1 NONE、2 SOFT、3 HARD |

枚举值前缀均为包内唯一；`MapEdge.TravelDirection` 与 `RouteEdge.TravelDirection` 为嵌套枚举，允许同名值。

---

## 7. 冻结语义规则

### R1 序号分配（Q2）

- 基础单 `updateIndex=0`：`startSequence=0`。
- 续单 `updateIndex>0`：`startSequence = 上一单已发出的 lastSequenceId`。
- 适配器计算：`nodes[i].sequenceId = startSequence + 2i`，`edges[i].sequenceId = startSequence + 2i + 1`。
- 核心在 `RegisterSendAttempt` 同事务写 `protocol_ref.lastSequenceId`（`send_attempts.protocol_ref` 为 `jsonb`，`migrations/core/0008_command_execution.sql:26`，无需迁移）。
- 适配器发现与自身跟踪尾序号不一致→`INVALID_ARGUMENT`，零发布。

### R2 释放边界（Q3）

- 基础单：`released = sequenceId <= releasedThroughSequence`。
- 续单：`nodes[0]`（锚点）恒 `released=false`；其余 `released = sequenceId <= releasedThroughSequence`。
- 合法范围 `[startSequence, startSequence + 2×(len(nodes)-1)]`；小于 `startSequence` 拒绝。
- `releasedThroughSequence == startSequence` 合法：只带锚点，不释放新元素（horizon 预下发）。
- 缺省：基础单全释放；续单锚点不释放、其余释放。

### R3 业务阶段（Q4）

订单级 `businessPhase`，一单一个阶段；取+放拆成两张订单。`UNSPECIFIED` 时适配器按动作类型推导，失败按 `TRAVEL` 并回 `Issue`。

### R4 设施方向（Q9）

`INBOUND/OUTBOUND/THROUGH` 均相对设施。`CROSS_FLOOR` 必须成对：`F1→F2=INBOUND`、`F2→F1=OUTBOUND`，`facilityId` 与 `capacity` 一致，否则 `FACILITY_PAIR_MISSING`。同层未声明按 `THROUGH`；跨层未声明阻断。

### R5 导入候选（Q12）

候选持久化在 `rcs_map`（D08 迁移），`importId` 绑定站点/草稿/修订/格式/源摘要/映射建议；TTL 30 分钟（站点可配）。`ApplyImport` 校验 `importId + expectedDraftRevision + sourceSha256 + 已确认映射`；过期 422 `IMPORT_EXPIRED`。布局结果按 `requestId` 预览需补原报文留存。

### R6 几何（Q6）

`geometryPoints` 固定 4 点三次贝塞尔（P0..P3，含首末端点），顺序 `from→to`；反向边逆序并交换左右宽度；端点与 `Pose` 超容差报 `GEOMETRY_ENDPOINT_MISMATCH`；点数不为 4 报 `GEOMETRY_POINT_COUNT`。

### R7 宽度（Q7）

相对 `from→to`；`optional`，未声明=未知（禁止按 0）；0=该侧不可通行；扫掠包络校验在编译器。

### R8 限速（Q8）

优先级：边/区域 `speedLimitMps` > 车型能力速度 > `roadClass` 默认；区域与边取更严格值；`nominalTravelMs` 只作估计回退，不参与通行判定。

### R9 容量（Q10）

`MapConnection.capacity` 缺省 1，0=禁止通行；并发记账仍以 `physicalResourceIds` 指向的冲突组为准。

### R10 场景（Q11）

场景存 `MapDocument.scenes`；跨图按 `sceneId` 聚合，`mapIds/entryPoints/allowedVehicleTypes` 必须一致，否则 `SCENE_DECLARATION_CONFLICT`；不引用 workflow。

### R11 导入传输（Q13）

`PreviewImport` client-streaming，首帧 `header` 且仅一次；`rcs-api` 以 multipart 流式转发。限额：单包 ≤ 64 MiB、站点并发 ≤ 2、单流 ≤ 5 分钟（站点配置，不进 proto）。

### R12 导出（Q14）

只导出草稿文档；`artifactId=documentId`；首帧 `manifest`，后续 `ArtifactChunk`；车端原生地图与发布制品不走本接口。

### R13 清单格式（Q15）

`ReleaseManifest.formatVersion` 空=`v1`（legacy protojson），新编译器写 `v2`；核心激活前校验，不支持则 `REJECTED`。

### R14 混部（Q16）

`rcs-map` 单版本切换；读取侧 `DiscardUnknown=true` 仅容错；旧版本禁止回写含未知字段的文档；写入前校验服务版本一致。

### R15 发令许可（Q1）

`DeviceEvents.CheckCommandPermit` 唯一归属；适配器在 MQTT 发布前以计划 `protocolRef` 调用，许可有效性与 `expiresAt` 取交集；失败终止发送，已发未确认仍返回 `RESULT_UNKNOWN` 并对账。

---

## 8. 兼容性影响清单

### 8.1 现有调用方

| 调用方 | 影响 | 处置 |
| --- | --- | --- |
| `rcs-api` 现有 7 条地图路由 | 无：新方法追加，旧路由/结构不变 | 新增 handler；部署顺序 `rcs-map` 先行 |
| 新 `rcs-api` + 旧 `rcs-map` | 新方法 `UNIMPLEMENTED` | HTTP 映射 501/503，发布窗口内先升 `rcs-map` |
| `rcs-core` | 不调用 `MapRelease`；当前只发 `robotAction`，新订单字段暂无生产者 | 新增订单生成时按 R1/R2/R3 填字段 |
| 旧 `rcs-vda5050` + 新核心类型化订单 | 旧适配器忽略新字段，会丢点边动作并误释放 horizon | 核心读 `supportsTypedOrder`，false 时不下发类型化字段 |
| 旧核心 + 新适配器 | 字段缺省，走旧推导，行为不变 | 保留 `internal/vda5050` 既有回归 |
| `rcs-periph` | `DeviceAction` 新字段忽略 | 无需改动 |
| `internal/simulator` | 未实现 `RobotAdapter` | 不受影响；D19 再接 |
| Web 工作台 | 新字段可选 | D16 渲染新增字段 |

### 8.2 存量数据

| 数据 | 影响 | 处置 |
| --- | --- | --- |
| `draft_documents.content`（protojson） | 旧行缺新字段=缺省语义；新行被旧 `rcs-map` 读取报未知字段（`internal/api/admin.go:251`、`internal/maps/service.go:232,236`） | 单版本切换（R14） |
| 草稿修订历史 | 当前覆盖写（`internal/maps/store.go:248`），非追加修订 | D08 迁移支持全成或全败与历史可读 |
| `send_attempts.protocol_ref` | 新增 `lastSequenceId` 可选，旧 JSON 缺省；无迁移 | R1 |
| 发布制品（原始 protojson） | 新字段改变字节与摘要；核心当前只存清单 | 新消费者按 `formatVersion` 校验（R13） |
| `layout_receipts` | 无原报文列 | D08 补留存，否则布局结果只能重传 |

### 8.3 生成代码

| 文件 | 变化 |
| --- | --- |
| `internal/gen/rcsv1/release.pb.go` | 新增消息/枚举；既有编号不变 |
| `internal/gen/rcsv1/release_grpc.pb.go` | 新增 7 个方法（2 个流式）与全方法名常量 |
| `internal/gen/rcsv1/device.pb.go` | 新增字段/枚举；服务方法不变 |
| `internal/gen/rcsv1/common.pb.go` | `Issue.Severity` 与 4–7 字段 |
| `scripts/rcs-v1.pb` | 描述符集重新生成（运行时未加载，仅基线） |
| 编译 | 新类型与现有包无重名；旧代码可直接编译 |

### 8.4 契约测试

| 测试 | 影响 | 需补 |
| --- | --- | --- |
| `TestFieldNumbers`（现有 15 条） | 保持通过 | 补 §6.1 新编号断言（至少 `RobotOrder` 5/6/7、`MapEdge` 11–15、`MapDocument` 12、`Issue` 4） |
| `TestServiceMethodNames`（现有 9 条） | 保持通过 | 补 7 个 `/rcs.v1.MapRelease/*` |
| `TestJSONMappingLowerCamelCase` | 保持通过 | 补 `allowedHeadingRad`、`fromDockNodeId`、`releasedThroughSequence` |
| `tests/integration/admin_test.go` | 保持通过 | 批量保存、导入、导出回读、差异分页 |
| `tests/integration/device_test.go` | 保持通过 | permit 失败零发布、协议引用不一致、续单边界 |

### 8.5 `check-generated.sh` 与 CI

- 逐字节比对 `internal/gen/rcsv1` 与 `scripts/rcs-v1.pb`；proto 与生成物必须同一提交。
- 工具链锁定：protoc `25.1`、`protoc-gen-go v1.34.2`、`protoc-gen-go-grpc 1.6.1`。
- CI 已执行：`.github/workflows/ci.yml:36`。
- 生成物禁止手改。

### 8.6 部署顺序

1. `rcs-map`（新方法 + 单版本切换 + D08 迁移）
2. `rcs-api` / UI（新路由）
3. `rcs-core`（订单生成、`lastSequenceId`、`supportsTypedOrder` 门禁）
4. `rcs-vda5050`（类型化订单 + permit 调用）
5. `rcs-periph` 可不动；模拟车按 D19 接新字段

---

## 9. 生成流程（冻结后执行）

```bash
# 1. 先改 proto（按本文 §2–§4）
# 2. 同步 08 §4/§5/§8、18 §3/§5、19 §3
# 3. 生成并校验
cd rcs-runtime
bash scripts/generate-proto.sh
bash scripts/check-generated.sh
# 4. 再改业务代码；提交前
gofmt -l ./cmd ./internal ./tests
go vet ./...
go test ./...
go build ./cmd/...
```

顺序不可颠倒：**proto → 生成物 → 业务代码**；本稿不执行上述命令。

---

## 10. 评审要点

- [ ] 所有新增字段编号与既有编号无冲突（§6.1、§6.2）
- [ ] `optional` 只出现在“未声明 ≠ 0”字段；每个都有缺省语义（§6.1、§7）
- [ ] R1/R2 的序号与释放规则能覆盖基础单、续单、horizon、空释放四种边界
- [ ] `businessPhase` 保持订单级，`RouteNode` 未被追加阶段字段
- [ ] `FacilityBinding.direction` 的相对对象与成对校验写入 18 §3
- [ ] `MapDocument.scenes` 未引用 `WorkflowRef`，`dispatchEpoch` 未被修改
- [ ] `ReleaseManifest.formatVersion` 的 `v1/v2` 判定与激活拒绝路径明确
- [ ] 导入 `importId/expiresAt` 与 D08 候选表、回执幂等一致
- [ ] 7 个新方法的 HTTP 映射与错误码符合 08 §5/§8
- [ ] 生成物、描述符、契约测试同一提交，`check-generated.sh` 可通过

## 11. 明确不动项

| 项 | 结论 |
| --- | --- |
| `RequestContext.dispatchEpoch`（`common.proto:14`） | 类型、编号、语义均不动；新 RPC 不扩大必填范围 |
| `WorkflowRef` / `workflow.proto` / `MapScene.workflowId` | 不动；场景不引用流程版本 |
| `RobotAdapter` / `PeripheralAdapter` 方法 | 不加 permit 镜像 RPC，方法不变 |
| `SendCommandRequest` oneof 11–14 | 编号与类型不变 |
| 既有字段编号（`MapNode` 1–5、`MapEdge` 1–9、`MapConnection` 1–9、`MapDocument` 1–10、`ValidationReport` 1–4、`Issue` 1–3） | 不改号、不删除、不复用 |
| `core.proto` | 不改；`DeviceEvents.CheckCommandPermit` 已存在 |

## 12. 变更文件清单

| 文件 | 变更 |
| --- | --- |
| `rcs-architecture/proto/rcs/v1/common.proto` | `Issue` 追加 4–7 |
| `rcs-architecture/proto/rcs/v1/release.proto` | 7 个 RPC；6 个既有消息追加字段；30 个新消息；12 个新枚举 |
| `rcs-architecture/proto/rcs/v1/device.proto` | 7 个既有消息追加字段；3 个新枚举 |
| `rcs-architecture/08服务间接口契约.md` | §4/§5/§8 同步 |
| `rcs-architecture/18地图编辑器设计.md` | §3/§5 指向最终字段 |
| `rcs-architecture/19VDA5050网关适配方案.md` | §3 字段与 permit 时序 |
| `rcs-runtime/internal/gen/rcsv1/*.pb.go`、`scripts/rcs-v1.pb` | 生成物（后续生成，禁止手改） |
| `rcs-runtime/tests/contract`、`tests/integration` | 新增断言与用例（后续实现） |
