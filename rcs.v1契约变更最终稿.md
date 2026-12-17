# rcs.v1 契约变更最终稿（已冻结，可直接照改）

- 基线：提交 `17295ad`
- 冻结依据：[契约冻结决策清单.md](契约冻结决策清单.md)（Q1–Q16 于 2026-12-17 全部按推荐答案通过）
- 上游设计：[契约变更方案-地图编辑器与VDA5050网关.md](契约变更方案-地图编辑器与VDA5050网关.md)
- 变更文件：`rcs-architecture/proto/rcs/v1/release.proto`、`device.proto`、`common.proto`
- 状态：**契约已冻结（v3，2026-12-17 第二轮复评修订）**。已处理 M1–M9、S1–S11、N1–N6 与 S-a–S-f，逐条记录见 §13；本文不改实际 proto、不生成代码、不改业务代码、不提交 Git
- 评审基线：`/trae/shared/agv2_54f7e628fa413e952e380e3ee8bfe86839dd8d36/contract/rcs.v1契约变更最终稿-评审报告.md`（结论：有条件通过）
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
  reserved 9; // 预留给 optional double minTurnRadiusM；启用前须先移除此行（S11）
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
  string schemaVersion = 13; // 空=v1；新编辑器写 v2；写入侧据此拒绝降级回写（M2）
}
```

### 3.3 草稿写入与路线预览

```proto
message RemoveDraftDocument {} // 空消息：出现在 oneof 中即表示删除（S2）

message DraftDocumentChange {
  string documentId = 1; // 权威值；putDocument.documentId 必须为空或相同
  oneof change {
    DraftDocument putDocument = 2;
    RemoveDraftDocument remove = 3; // 存在=删除（追加墓碑）
  }
}

message ApplyDraftChangesRequest {
  RequestContext context = 1;
  BusinessActor actor = 2;
  string operationId = 3;          // 站点内幂等键
  string draftId = 4;
  uint64 expectedDraftRevision = 5;
  repeated DraftDocumentChange changes = 6; // 空=INVALID_ARGUMENT；documentId 重复=INVALID_ARGUMENT
  string writerSchemaVersion = 7; // 写入方文档 schema；空=v1；高于服务端支持集即拒绝（M2）
}

enum RoutePreviewMode {
  ROUTE_PREVIEW_MODE_UNSPECIFIED = 0; // 显式非法：INVALID_ARGUMENT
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
  string vehicleTypeId = 9;        // 回显实际试算车型
  optional double headingRad = 10; // 回显实际采用的车头方向；两者保证结果可复现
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
  string sourceRef = 12;                   // 回显 ImportUploadHeader.sourceRef，供 ApplyImport 核对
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
  string writerSchemaVersion = 9;                // 写入方文档 schema；空=v1（M2）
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
  string draftId = 8;        // 回溯发布来源草稿（S7）
  uint64 draftRevision = 9;  // 回溯发布来源修订
}

message ListReleasesReply {
  repeated ReleaseSummary releases = 1;
  string nextPageToken = 2;
  uint64 totalCount = 3; // 当前过滤条件下总数；0=未统计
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
  VersionSet versions = 1;   // v2 时 releaseId/mapRevision/domainRevision/deviceProfileRevision 必填（S-a）
  repeated ArtifactRef artifacts = 2;
  string formatVersion = 3;  // 空=v1（legacy protojson）；新编译器写 v2
}
```

### 3.7 文档 schema 版本与激活请求（M1/M2）

```proto
// release.proto：DraftDocument 追加 6 号；DraftView 追加 5 号
message DraftDocument {
  enum Compatibility {
    COMPATIBILITY_UNSPECIFIED = 0;
    COMPATIBILITY_CURRENT = 1;
    COMPATIBILITY_READ_ONLY = 2; // 含未知字段，仅可查看；禁止回写
  }
  string documentId = 1;
  oneof content {
    MapDocument mapDocument = 2;
    DeviceProfileDocument deviceProfile = 3;
    WorkflowDocument workflow = 4;
    StrategyDocument strategy = 5;
  }
  Compatibility compatibility = 6; // 读取侧容错标记；写入侧必须拒绝 READ_ONLY 文档
}

message DraftView {
  string draftId = 1;
  uint64 draftRevision = 2;
  string baseReleaseId = 3;
  repeated string documentIds = 4;
  string supportedSchemaVersion = 5; // 服务端支持的最高文档 schema；空=v1（M2）
}

// release.proto：UpdateDraftDocumentRequest 追加 8 号；既有 oneof 6/7 不动（N5）
message UpdateDraftDocumentRequest {
  RequestContext context = 1;
  BusinessActor actor = 2;
  string operationId = 3;
  string draftId = 4;
  uint64 expectedDraftRevision = 5;
  oneof change {
    DraftDocument putDocument = 6;
    string removeDocumentId = 7;
  }
  string writerSchemaVersion = 8; // 空=v1；新 map 的降级检测依赖此值（N2）
}

// release.proto：ActivateReleaseRequest 追加 7 号（M1）
message ActivateReleaseRequest {
  RequestContext context = 1;
  string activationId = 2;
  string releaseId = 3;
  ArtifactRef manifest = 4;
  optional string expectedActiveActivationId = 5;
  BusinessActor requestedBy = 6;
  string formatVersion = 7; // 新 map 必填；空=按 v1 放行并记 Issue（兼容旧 map，N1）
}

// core.proto：ReleaseActivation 服务追加（能力探测，N5/U1）
service ReleaseActivation {
  // ... 现有方法
  rpc GetActivationCapabilities(GetActivationCapabilitiesRequest) returns (ActivationCapabilities);
}

message GetActivationCapabilitiesRequest {
  RequestContext context = 1;
}

message ActivationCapabilities {
  repeated string manifestFormats = 1;    // 例 ["v1","v2"]
  string maxDocumentSchemaVersion = 2;    // 例 "v2"
}
```

**A1 校验优先级（N1）。** 新 `rcs-map` 必须填 `formatVersion=7`；支持集 `{"","v1","v2"}`，其中 `""` 仅等价 `v1`、不作为独立版本向下游传递。非空且不支持→`REJECTED` + `UNSUPPORTED_MANIFEST_FORMAT`；**为空时按 `v1` 放行并记 `Issue(MANIFEST_FORMAT_ASSUMED_V1)`，不读清单、不判失败**，避免 core-first 窗口误拒全部 v1 激活。

**A2 清单读取（未设计、默认关闭，P3）。** A2 **默认关闭**，本期不启用。`FetchReleaseArtifact` 当前的 `artifactReadGrant` 绑定设备主体（`siteId/deviceId/releaseId/artifactId/sha`），核心无法使用；**“允许核心服务主体读清单”的授权分支尚未设计**。启用前必须在 `internal/maps/release.go` 完成以下改造并评审：① 在 `FetchReleaseArtifact` 增加调用方主体判定，只允许同站点 `rcs-core` 服务身份；② 新增“清单读取”授权决策分支，绑定 `releaseId/artifactId/expectedSha256`，不签发设备 grant、不走 deviceId 校验；③ 增加拒绝码 `MANIFEST_READ_FORBIDDEN` 与审计；④ 配置 `core.manifestReadEnabled` 默认 `false`，未完成上述改造不得打开。A2 关闭时一律按 A1（field 7）判定，**不因无法读取清单而拒绝 v1**。

**A3 拒绝终态。** 支持集外格式→激活 `REJECTED`，问题码 `UNSUPPORTED_MANIFEST_FORMAT`，不进入 `WAITING_DRAIN`、不写激活指针、不准备车端地图。`v2` 清单缺必填版本→`MANIFEST_VERSIONS_MISSING`，同样 `REJECTED`；`VersionSet` 必填 `releaseId/mapRevision/domainRevision/deviceProfileRevision`，`workflowRevision/policyRevision` 可为空（S-a）。

**A4 读取失败（仅 A2 启用时）。** 网络/授权失败在重试预算（默认 3 次指数退避）内保持 `VALIDATING`（既有枚举，N3）；超预算→`REJECTED` + `MANIFEST_FETCH_FAILED`；摘要/长度不符→`REJECTED` + `ARTIFACT_DIGEST_MISMATCH`（不重试同一损坏制品）。调用方以原 `activationId` 重试，幂等返回已有终态。

**A5 版本口径。** `ValidationReport.compilerVersion` 是编译器版本，`ReleaseManifest.formatVersion` 是制品格式版本，二者不可互换；试算缓存按 `(siteId, draftId, draftRevision, compilerVersion)` 隔离，激活按 `formatVersion` 判定。

**A6 能力探测与回滚（N5/U1）。** `rcs-map` 写 `v2` 清单前必须调用 `GetActivationCapabilities`：返回 `manifestFormats` 含 `"v2"` 才允许冻结 v2；旧核心无此方法→`UNIMPLEMENTED`，map 只写 v1 并拒绝 v2 冻结（`CORE_CAPABILITY_UNKNOWN`）。**禁止核心单独回滚**到不支持 field 7/能力探测的版本：回滚前必须确认当前激活版本为 `v1` 且无 `v2` 制品，否则禁止回滚。该约束是部署检查项，**不产生 API 错误码**（E4）；详见 §8.6。

**A7 探测失败与 `core==nil`（P4）。** 只有“待写文档含 v2 / 待冻结清单为 v2”时才需要探测；纯 v1 路径不探测。失败处置如下，**任何分支都不得静默降级为 v1**：

| 条件 | 处置 | 业务码/HTTP |
| --- | --- | --- |
| `core == nil`（未配置客户端/地址） | 拒绝 v2 操作，提示未配置核心地址 | `CORE_UNREACHABLE` / 503 |
| `UNAVAILABLE`、`DEADLINE_EXCEEDED`、连接超时 | 拒绝 v2 操作，可重试；默认 2s 超时、1 次重试 | `CORE_UNREACHABLE` / 503 |
| `UNIMPLEMENTED`（旧核心） | 拒绝 v2 操作，明确“核心不支持能力探测” | `CORE_CAPABILITY_UNKNOWN` / 409 |
| 探测成功但不含 `"v2"` | 拒绝 v2 操作 | `CORE_CAPABILITY_UNKNOWN` / 409 |
| 探测成功且含 `"v2"` | 允许冻结 v2 | — |

禁止行为：探测超时/不可达时把 v2 请求改写为 v1 并返回成功；这会让调用方误以为 v2 已生效。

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
  bool supportsTypedOrder = 6; // false=只接受基础订单；能力查询失败按 false + 告警（S4）
  repeated string typedOrderFeatures = 7; // 例：edge_actions、reverse_travel、order_actions
}
```

### 4.3 发令许可（M5/M8/S3）

```proto
// core.proto：仅服务声明，方法已存在，不改
service DeviceEvents {
  // ... 现有其他方法
  rpc CheckCommandPermit(CheckCommandPermitRequest) returns (CheckCommandPermitReply);
}
```

```proto
// device.proto：消息定义；Request 追加 6 号，Reply 追加 2 号
message CheckCommandPermitRequest {
  RequestContext context = 1;
  DeviceSession target = 2;
  string commandId = 3;
  uint32 attemptNo = 4;
  uint64 deviceControlVersion = 5;
  ProtocolCommandRef protocolRef = 6; // 计划外发的协议引用；nil=仅校验命令身份
}

message CheckCommandPermitReply {
  google.protobuf.Timestamp permittedUntil = 1; // 语义不变
  optional uint32 lastConfirmedSequence = 2;    // 该订单上一单已确认尾序号；基础单/无订单语义时为空
}
```

**比对字段集（S3）。** 核心比较 `protocolVersion`、`orderId`、`orderUpdateId`、`actionId`、`peripheralRequestId`；`lastSequenceId` **不参与** permit 比对，只用于序号审计与接管。不一致→核心拒绝，适配器以 `PROTOCOL_REF_CONFLICT` 终止发送，零发布。

**序号接管（M5）。** 适配器本地无尾序号（重启/换实例）时，以 `lastConfirmedSequence` 为权威一次性接管：续单 `startSequence` 必须等于它，相等待即接受并记录审计事件 `ADOPTED_FROM_CORE`；本地与核心不一致→拒绝并报 `SEQUENCE_STATE_CONFLICT`，进入对账。适配器本地落盘仅作优化，核心值始终优先。

**依赖方向（R15）。** 适配器→核心是新依赖，需新增地址、服务身份与 mTLS 放行；核心不可达时不得发布（fail-closed）。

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
| `/rcs.v1.MapRelease/ApplyDraftChanges` | 无 | `PATCH /map-drafts/{draftId}/documents` | 全成或全败，返回新 `DraftView`；未知字段/版本过新→409 |
| `/rcs.v1.MapRelease/PreviewRoute` | 无 | `POST /map-drafts/{draftId}/route-preview` | 不可达=OK+`reachable=false`；非法引用 400 |
| `/rcs.v1.MapRelease/PreviewImport` | 客户端流 | `POST /map-drafts/{draftId}/imports/preview`（multipart 转发） | 返回候选与 `importId` |
| `/rcs.v1.MapRelease/ApplyImport` | 无 | `POST /map-drafts/{draftId}/imports/{importId}/apply` | 复用批量事务；候选过期 409 `IMPORT_EXPIRED` |
| `/rcs.v1.MapRelease/ExportDraft` | 服务端流 | `GET /map-drafts/{draftId}/export?draftRevision=` | 首帧 manifest，后续数据块 |
| `/rcs.v1.MapRelease/GetDraftDiff` | 无 | `GET /map-drafts/{draftId}/diff?draftRevision=&baseReleaseId=` | 对象级差异+引用影响 |
| `/rcs.v1.MapRelease/ListReleases` | 无 | `GET /releases?pageSize=&pageToken=&state=` | `createdAt` 倒序游标 |
| `/rcs.v1.DeviceEvents/CheckCommandPermit` | 无 | 内部 gRPC | 已存在，仅补 `protocolRef` |
| `/rcs.v1.ReleaseActivation/GetActivationCapabilities` | 无 | 内部 gRPC | 能力探测；旧核心 `UNIMPLEMENTED`（N5） |

错误映射（M7，与现有 `writeErr` 对齐；`422` 仍**只**用于“校验报告未通过”）：

| 场景 | gRPC 状态 | 业务码 | HTTP |
| --- | --- | --- | --- |
| 非法引用/参数/空 changes | `INVALID_ARGUMENT` | `INVALID_REQUEST`、`RELEASE_BOUNDARY_*` | 400 |
| 版本冲突、未知字段、schema 过新/降级、只读文档写入、候选过期 | `FAILED_PRECONDITION` | `VERSION_CONFLICT`、`DOCUMENT_UNKNOWN_FIELDS`、`DOCUMENT_SCHEMA_TOO_NEW`、`DOCUMENT_READ_ONLY`、`IMPORT_EXPIRED`、`CORE_CAPABILITY_UNKNOWN` | 409 |
| 幂等键同参复用/异参 | `ALREADY_EXISTS` | `IDEMPOTENCY_CONFLICT` | 409 |
| 校验报告未通过 | `OK`（`ValidateDraft` 正常返回） | — | 422（既有语义） |
| 试算预算/并发耗尽 | `RESOURCE_EXHAUSTED` | `BACKPRESSURE` | 429 + `Retry-After` |
| 旧服务未实现新方法 | `UNIMPLEMENTED` | `UNIMPLEMENTED` | 501 |
| 依赖不可用（含能力探测不可达） | `UNAVAILABLE` | `DEPENDENCY_UNAVAILABLE`、`CORE_UNREACHABLE` | 503 |
| 结构性文档损坏 | `DATA_LOSS` | `DOCUMENT_CORRUPTED` | 500 |

`writeErr` 需新增 `Unimplemented→501`、`ResourceExhausted→429` 两个分支；旧路由从不产生这两个状态，现有 422/409 断言不受影响。`DOCUMENT_UNKNOWN_FIELDS` 本质是请求格式问题，但为不改全局映射，复用 `FAILED_PRECONDITION→409`，在 `ErrorDetail` 中以业务码区分。若坚持“业务输入错误一律 422”，需改全局映射并同步现有 8 条路由的集成断言，本期不采纳。

激活被拒（`UNSUPPORTED_MANIFEST_FORMAT` 等）走 `ActivateRelease` 的 **OK + activation.state=REJECTED**，不是 gRPC 错误。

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
| `MapNode` 保留位 | 9 | `reserved 9` | 不得被任何字段占用；启用前先删除 `reserved`（S11） |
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
| `MapDocument.schemaVersion` | 13 | `string` | 空=v1；新编辑器=v2（M2） |
| `ValidationReport.compilerVersion` | 5 | `string` | 空=未声明 |
| `ValidationReport.validatedAt` | 6 | `Timestamp` | nil=未声明 |
| `ReleaseManifest.formatVersion` | 3 | `string` | 空=v1；新编译器=v2；v2 时 `versions` 四项必填 |
| `ActivateReleaseRequest.formatVersion` | 7 | `string` | 空=读清单判定；优先于清单本体（M1） |
| `RouteNode.actions` | 3 | `repeated DeviceAction` | 空=无点动作 |
| `RouteEdge.actions` | 4 | `repeated DeviceAction` | 空=无边动作 |
| `RouteEdge.travelDirection` | 5 | `RouteEdge.TravelDirection` | 0=未声明，按正向 |
| `RobotOrder.startSequence` | 5 | `optional uint32` | 未设置=适配器旧推导 |
| `RobotOrder.releasedThroughSequence` | 6 | `optional uint32` | 未设置=旧行为；设置时必须是节点序号（R2） |
| `RobotOrder.businessPhase` | 7 | `BusinessPhase` | 0=未声明，适配器推导 |
| `DeviceAction.actionId` | 5 | `string` | 点边动作必填；即时动作空=commandId |
| `DeviceAction.blockingType` | 6 | `DeviceAction.BlockingType` | 0=按版本/模板 |
| `ProtocolCommandRef.lastSequenceId` | 6 | `optional uint32` | 未设置=旧尝试，无持久序号 |
| `DeviceCapabilities.supportsTypedOrder` | 6 | `bool` | false=只接受基础订单；查询失败按 false + 告警 |
| `DeviceCapabilities.typedOrderFeatures` | 7 | `repeated string` | 空=仅基础类型化；取值 `edge_actions`/`reverse_travel`/`order_actions` |
| `CheckCommandPermitRequest.protocolRef` | 6 | `ProtocolCommandRef` | nil=仅校验命令身份 |
| `CheckCommandPermitReply.lastConfirmedSequence` | 2 | `optional uint32` | 空=无订单语义；用于重启接管（M5） |
| `DraftDocument.compatibility` | 6 | `DraftDocument.Compatibility` | 0=未声明；READ_ONLY 禁止回写（M2） |
| `DraftView.supportedSchemaVersion` | 5 | `string` | 空=v1；写入方据此预检（M2） |
| `UpdateDraftDocumentRequest.writerSchemaVersion` | 8 | `string` | 空=v1（M2） |
| `ApplyDraftChangesRequest.writerSchemaVersion` | 7 | `string` | 空=v1（M2） |
| `ApplyImportRequest.writerSchemaVersion` | 9 | `string` | 空=v1（M2） |

### 6.2 新增消息字段区间

| 消息 | 字段编号范围 | 备注 |
| --- | --- | --- |
| `MapPoint` | 1–2 | xM/yM |
| `FacilityBinding` | 1–4 | facilityId/type/direction/facilityConfigId |
| `VehicleTypeLimit` | 1–6 | 车型与载荷上限 |
| `MapRegion` | 1–6 | regionId..displayLabel |
| `MapNodeRef` | 1–2 | mapId/nodeId |
| `MapScene` | 1–5 | sceneId..allowedVehicleTypes |
| `DraftDocumentChange` | 1–3 | documentId + oneof（`remove` 为空消息） |
| `RemoveDraftDocument` | 无字段 | 空消息，存在即删除 |
| `ApplyDraftChangesRequest` | 1–7 | context..writerSchemaVersion |
| `RouteLoad` | 1–4 | mass/length/width/height |
| `RouteSegment` | 1–9 | kind..physicalResourceIds |
| `PreviewRouteRequest` | 1–11 | context..load |
| `PreviewRouteReply` | 1–10 | draftId..headingRad |
| `ImportUploadHeader` | 1–9 | context..sha256 |
| `ImportUploadChunk` | 1–2 | header/data |
| `ImportIdMapping` | 1–4 | sourceId..kind |
| `ImportDocument` | 1–10 | documentId..unmappedFields |
| `ImportPendingItem` | 1–4 | code/objectId/fieldPath/message |
| `ImportPreview` | 1–12 | importId..sourceRef |
| `ImportDocumentDecision` | 1–3 | documentId/targetMapId/createNewMap |
| `ApplyImportRequest` | 1–9 | context..writerSchemaVersion |
| `ExportDraftRequest` | 1–5 | context..formatVersion |
| `DraftExportManifest` | 1–7 | draftId..generatedAt |
| `DraftExportChunk` | 1–2 | manifest/data |
| `ObjectDiff` | 1–5 | documentId..fieldPaths |
| `ReferenceImpact` | 1–4 | objectId..referencedMapId |
| `GetDraftDiffRequest` | 1–7 | context..pageToken |
| `DraftDiffReply` | 1–9 | draftId..nextPageToken |
| `ListReleasesRequest` | 1–5 | context..state |
| `ReleaseSummary` | 1–9 | activationId..draftRevision |
| `ListReleasesReply` | 1–3 | releases/nextPageToken/totalCount |
| `DraftDocument`（既有，追加） | 1–6 | 新增 compatibility=6 |
| `DraftView`（既有，追加） | 1–5 | 新增 supportedSchemaVersion=5 |
| `ActivateReleaseRequest`（既有，追加） | 1–7 | 新增 formatVersion=7 |
| `GetActivationCapabilitiesRequest` | 1 | context |
| `ActivationCapabilities` | 1–2 | manifestFormats/maxDocumentSchemaVersion |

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
| `DraftDocument.Compatibility` | 0 UNSPECIFIED、1 CURRENT、2 READ_ONLY |

枚举值前缀均为包内唯一；`MapEdge.TravelDirection` 与 `RouteEdge.TravelDirection` 为嵌套枚举，允许同名值。

---

## 7. 冻结语义规则

### R1 序号分配与尾序号持久化（Q2/M5/M6）

- 订单身份 `(siteId, deviceId, robotOrderKey)`。核心新增 `rcs_core.order_sequence_state`（`migrations/core/` 按序追加，D08 迁移）保存 `last_planned_seq`、`last_confirmed_seq`、`confirmed_update_index`；`send_attempts.protocol_ref` 只记录本次尝试的**计划值**（`jsonb` 本身无需改结构）。
- 基础单 `updateIndex=0`：`startSequence=0`。
- 续单 `updateIndex>0`：`startSequence = last_confirmed_seq`。`last_confirmed_seq` 只在收到适配器 `ATTEMPTED` 回执后推进，且与 attempt disposition 同事务更新。
- `REJECTED_BEFORE_SEND`：不推进 confirmed，重试沿用同一 `startSequence`（许可被拒不消耗序号）。
- `RESULT_UNKNOWN`：不推进 confirmed，并禁止生成下一续单（`SEQUENCE_PENDING_RECONCILIATION`）；`QueryExecution` 确认已执行后补推进，确认未执行则回退 planned。
- `ATTEMPTED`：适配器已接手发布，核心在同一事务推进 `last_confirmed_seq = planned`，这是续单读取 confirmed 的**唯一常规推进点**（P2）。
- `RESULT_UNKNOWN` 补账分支：仅在 `QueryExecution` 或 `ReportControlEvent.execution` 确认“已执行”后补推 `planned` 一次；确认“未执行”则回退 planned、不推进。补账幂等键 = `(attempt, 终态结果)`，同一组合首次推进生效，重复证据不重复推进（E6）；两源结论冲突进入对账。该分支之外不以“首个终态证据”推进 confirmed。
- 核心计算 `planned = startSequence + 2×(len(nodes)-1)` 写入 attempt ref；适配器编码 `nodes[i]=start+2i`、`edges[i]=start+2i+1`。
- 适配器校验三值一致：订单 `startSequence`、`CheckCommandPermitReply.lastConfirmedSequence`（续单）、本地跟踪尾序号；任一不一致→`INVALID_ARGUMENT`/`SEQUENCE_STATE_CONFLICT`，零发布。
- 缺省：无 `startSequence` 时沿用旧推导（基础单 0，续单依适配器内存）；该分支无跨重启保证，仅用于旧核心灰度。

### R2 释放边界（Q3/M3/M4）

`releasedThroughSequence` 是**节点序号**，不是任意序号；记 `n=len(nodes)`、`maxSeq=startSequence+2(n-1)`、`k=(R-startSequence)/2`。

| 条件 | 处置 | 业务码 |
| --- | --- | --- |
| `R < startSequence` | 拒绝 | `RELEASE_BOUNDARY_BELOW_START` |
| `(R-startSequence) % 2 != 0`（落在边序号） | 拒绝，**不向下取整**，避免同一输入两种解释 | `RELEASE_BOUNDARY_NOT_NODE` |
| `R > maxSeq` | 拒绝，**不截断** | `RELEASE_BOUNDARY_ABOVE_MAX` |
| `startSequence <= R <= maxSeq` 且为偶数 | 按下表释放 | — |

| 订单类型 | `R` | 节点释放 | 边释放 |
| --- | --- | --- | --- |
| 基础单 `updateIndex=0`（start=0） | `R=0` | 仅 `nodes[0]` | 无 |
| 基础单 | `0<R<maxSeq` | `nodes[0..k]` | `edges[0..k-1]` |
| 基础单 | `R=maxSeq` | 全部节点 | 全部边 |
| 续单 `updateIndex>0` | `R=startSequence`（k=0） | 锚点 `nodes[0]` 恒 `false`，**无新节点** | 无 |
| 续单 | `startSequence<R<maxSeq` | 锚点 `false`，`nodes[1..k]` 释放 | `edges[0..k-1]`（`edge[0]` 连接已占用的锚点，可释放） |
| 续单 | `R=maxSeq` | 锚点 `false`，其余全部释放 | 全部边 |

统一规则：`edges[i].released = (i+1 <= k)`，即**已释放边的终点必须是已释放节点或已占用的锚点**，保证 horizon 连续；`nodes[i].released` 基础单为 `i<=k`，续单为 `1<=i<=k`。

前置硬约束：续单 `nodes[0].nodeId` 必须等于上一单最后一个节点，且 `startSequence == last_confirmed_seq`，否则 `CONTINUATION_ANCHOR_MISMATCH`，零发布。

缺省语义：字段未设置=完全旧行为（基础单全释放；续单锚点 `false`、其余全释放；边按现有实现恒释放），不得把“未设置”解释为 `R=0`。字段设置时必须按上表，并同步改造现有“边恒 `Released: true`”的实现。

字段组合（用户 N3）：**设置 `releasedThroughSequence` 但未设置 `startSequence` → 拒绝**，业务码 `RELEASE_BOUNDARY_REQUIRES_START`（`INVALID_ARGUMENT`），不得回退到旧推导；两者必须成对出现。

实现注意（M3）：现有适配器把边恒设 `Released=true`，字段设置后必须按 `i+1<=k` 计算；该改动列入 D11 验收。

### R3 业务阶段（Q4）

订单级 `businessPhase`，一单一个阶段；取+放拆成两张订单。`UNSPECIFIED` 时适配器按动作类型推导，失败按 `TRAVEL` 并回 `Issue`。

### R4 设施方向（Q9）

`INBOUND/OUTBOUND/THROUGH` 均相对设施。`CROSS_FLOOR` 必须成对：`F1→F2=INBOUND`、`F2→F1=OUTBOUND`，`facilityId` 与 `capacity` 一致，否则 `FACILITY_PAIR_MISSING`。同层未声明按 `THROUGH`；跨层未声明阻断。

### R5 导入候选（Q12）

候选持久化在 `rcs_map`（`migrations/map/` 按序追加，D08 迁移），`importId` 绑定站点/草稿/修订/格式/源摘要/映射建议；TTL 30 分钟（站点可配）。`ApplyImport` 校验 `importId + expectedDraftRevision + sourceSha256 + sourceRef + 已确认映射`；过期返回 409 `IMPORT_EXPIRED`。布局结果按 `requestId` 预览需补原报文留存。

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

`PreviewImport` client-streaming，首帧 `header` 且仅一次；`rcs-api` 以 multipart 流式转发。chunk 建议 1 MiB（gRPC 默认单消息 4 MiB，`rcs-api` 需相应设置 `MaxRecvMsgSize`/`MaxSendMsgSize`）；单包 ≤ 64 MiB、站点并发 ≤ 2、单流 ≤ 5 分钟（站点配置，不进 proto）。

### R12 导出（Q14）

只导出草稿文档；`artifactId=documentId`；首帧 `manifest`，后续 `ArtifactChunk`；车端原生地图与发布制品不走本接口。

### R13 清单格式与激活校验（Q15/M1）

- `ReleaseManifest.formatVersion` 空=`v1`（legacy protojson）；新编译器写 `v2`，并同时填写非空 `versions`（当前 `FreezeRelease` 只写 `artifacts`，必须补）。
- 核心支持集 `{"", "v1", "v2"}`。校验入口按 A1：优先 `ActivateReleaseRequest.formatVersion=7`，缺省时**按 v1 放行，不读取清单**（与 A1/A2 一致，E1）。
- 请求缺该字段时按 `v1` 放行并记 Issue（A1），不依赖清单读取。旧核心没有 `GetActivationCapabilities`，`rcs-map` 探测失败即只写 `v1`，因此正常链路不会产生“旧核心 + v2”；若绕过探测强行提交 v2，旧核心会放行，属运维违规，由回滚禁令与探测双重约束（A6/§8.6）。
- 拒绝终态见 A3/A4：`UNSUPPORTED_MANIFEST_FORMAT`、`MANIFEST_VERSIONS_MISSING`、`MANIFEST_FETCH_FAILED`、`ARTIFACT_DIGEST_MISMATCH`；均为 `ActivateRelease` OK + `state=REJECTED`，不写激活指针、不备车端地图。

### R14 文档 schema 与混部（Q16/M2）

- 版本常量与机械判定（U7）：“v2 文档”= `MapDocument.schemaVersion=="v2"` **或** 出现任一新增字段（`MapNode` 6–8、`MapEdge` 10–15、`MapConnection` 10–15、`MapDocument` 11–12）；`v1`=两者皆无。“旧 map 不可能生成 v2 文档”是矩阵前提（S-e）。
- 写入请求携带写入方版本：`UpdateDraftDocumentRequest.writerSchemaVersion=8`、`ApplyDraftChangesRequest.writerSchemaVersion=7`、`ApplyImportRequest.writerSchemaVersion=9`；服务端支持集 `{"", "v1", "v2"}`。
- 写前预检（`rcs-api`，新版本才具备）：读取 `DraftView.supportedSchemaVersion`（空=`v1`），小于待写文档版本→409 `DOCUMENT_SCHEMA_TOO_NEW`，不调用 `rcs-map`。
- **读侧两段式（N2/N4）**：先严格 `protojson.Unmarshal`；成功→按 `CURRENT` 返回（若文档声明版本高于服务端支持集则 `READ_ONLY`）。失败→**仅对同一响应二次**以 `DiscardUnknown=true` 重试；成功→`compatibility=READ_ONLY`；仍失败→`DOCUMENT_CORRUPTED`。**禁止始终 `DiscardUnknown`**，否则结构性损坏会被误标成 `CURRENT`。
- 写入侧纵深防御（`rcs-map`），**必须拒绝而非丢弃**：
  1. 递归检查 request、change、`DraftDocument`、`MapDocument` 及各嵌套对象的 unknown fields（`ProtoReflect().GetUnknown()`），非空→409 `DOCUMENT_UNKNOWN_FIELDS`，附对象/字段路径；
  2. `writerSchemaVersion` 或文档内 `schemaVersion` 高于支持集→409 `DOCUMENT_SCHEMA_TOO_NEW`；
  3. **降级检测（N2，文档级，E5）**：对每个 `change.documentId`，仅当**该文档当前存储版本为 v2**、且本次对同一文档的写入声明 `""`/`v1` 时→409 `DOCUMENT_SCHEMA_TOO_NEW`；同一草稿内其他 v1 文档不受影响；新建 `documentId` 无历史版本，不触发。显式 `remove` v2 文档允许（删除不等于降级），但须记录审计。
  4. 对 `READ_ONLY` 文档的写入→409 `DOCUMENT_READ_ONLY`；
  5. 结构性解析失败→`DOCUMENT_CORRUPTED`（`DATA_LOSS`），不再统一伪装 `DOCUMENT_PARSE_FAILED`。
- **READ_ONLY 发布门禁（N4）**：`ValidateDraft` 遇到 READ_ONLY 文档必须返回阻断问题 `DOCUMENT_READ_ONLY`（`passed=false`）；`RequestRelease`/`FreezeRelease` 拒绝发布含 READ_ONLY 文档的草稿，不生成制品。只读文档只能查看或在新版本中重建。

| 组合 | 行为 |
| --- | --- |
| 新 `rcs-map` + 新 `rcs-api` | 正常；api 预检 + map 侧 unknown-field/降级校验 |
| 旧 `rcs-map` + 新 `rcs-api` | 旧 map 返回空 `supportedSchemaVersion`（v1）→ 新 api 拒绝写入 v2（409）；旧 map 不能生成 v2 文档 |
| **新 `rcs-map` + 旧 `rcs-api`** | 旧 api 读响应时把新字段收进 unknown fields、`protojson` 输出**静默丢弃**（200）；回写不带 `writerSchemaVersion`，且 `schemaVersion` 已被丢弃 → **v2 被降级成 v1**。新 map 以“目标文档当前为 v2 + 写入方声明 v1”判定降级并 409；同时按 §8.6 在 map→api 窗口**冻结草稿编辑**。新 api 的 unknown-field 检查救不了旧 api |
| 旧 map + 旧 api | 无 v2 文档，行为不变 |

结论：单版本切换仍是部署基线；对「新 map + 旧 api」必须同时具备**降级检测**（代码）与**编辑冻结**（运维），缺一不可；`supportedSchemaVersion` 预检只覆盖「旧 map + 新 api」。

### R15 发令许可（Q1/M5/S3）

`DeviceEvents.CheckCommandPermit` 唯一归属，不新增镜像 RPC。适配器在 MQTT 发布前携带计划 `protocolRef` 调用：核心比对 `protocolVersion/orderId/orderUpdateId/actionId/peripheralRequestId`，`lastSequenceId` 不参与比对；不一致→`PROTOCOL_REF_CONFLICT`，零发布。许可有效期与 `expiresAt` 取交集，过期即停；失败终止发送并返回 `REJECTED_BEFORE_SEND`；已发未确认仍返回 `RESULT_UNKNOWN` 并对账。`CheckCommandPermitReply.lastConfirmedSequence` 用于重启接管（R1）。核心不可达=不发布（fail-closed）。

---

## 8. 兼容性影响清单

### 8.1 现有调用方

| 调用方 | 影响 | 处置 |
| --- | --- | --- |
| `rcs-api` 现有 8 条地图/发布路由（S1） | 旧路由与结构不变；新增 7 条路由 | 影响面按 8 条口径评估 |
| 新 `rcs-api` + 旧 `rcs-map` | 新方法 `UNIMPLEMENTED` → 501（需补 `writeErr` 分支） | 按 §8.6：先升 `rcs-core` 支持 v2，再升 `rcs-map`；新方法在本次发布窗口内启用 |
| 新 `rcs-api` + 旧 `rcs-map`（写 v2 文档） | 旧 map 返回空 `supportedSchemaVersion`（=v1），新 api 预检拒绝 409，不会静默丢字段 | R14 |
| 旧 `rcs-api` + 新 `rcs-map` | 旧 api 读响应时丢弃 unknown fields（200），回写不带 `writerSchemaVersion`、`schemaVersion` 已丢→**v2 被静默降级成 v1**；新 api 的检查救不了旧 api | 新 map 降级检测返回 409 + §8.6 第 3 步冻结编辑；单版本切换 |
| `rcs-core` | 激活路径需校验 field 7、可选读清单、新增 `GetActivationCapabilities`（M1/N1/N5）；新增 `order_sequence_state`（M6）；核心当前只发 `robotAction`，订单生产端是新代码 | R1/A1–A6；D08/D09/D11 |
| 旧 `rcs-vda5050` + 新核心类型化订单 | 忽略 5/6/7 与点边动作，误释放 horizon | `supportsTypedOrder=false` 降级；查询失败按 false + 告警 |
| 新适配器 + 旧核心 | 无 `lastConfirmedSequence`，续单只能靠本地状态 | 保留旧推导；HA 前先升核心 |
| 新适配器依赖 permit | 适配器→核心是新依赖方向，需地址、mTLS、授权 | 核心不可达=不发布（R15） |
| `rcs-periph` | `DeviceAction` 新字段忽略 | 无需改动 |
| `internal/simulator` | 未实现 `RobotAdapter` | D19 再接 |
| Web 工作台 | 新字段可选；`READ_ONLY` 文档只读 | D16 渲染与禁用保存 |

### 8.2 存量数据

| 数据 | 影响 | 处置 |
| --- | --- | --- |
| `draft_documents.content`（protojson） | 旧行缺新字段=缺省；旧 `rcs-map` 严格解析新字段→500（`internal/maps/service.go:88`、`:72-75`）；旧 `rcs-api` 读响应时把 unknown fields 静默丢弃（200），回写又不带 `writerSchemaVersion`、`schemaVersion` 已丢→v2 被降级成 v1（N2） | R14：map 降级检测 + §8.6 编辑冻结；单版本切换 |
| 草稿修订历史 | 当前覆盖写（`internal/maps/store.go:248`），非追加修订 | D08 迁移支持全成或全败与历史可读 |
| `send_attempts.protocol_ref` | 新增 `lastSequenceId` 为计划值，`jsonb` 无需改结构 | 无迁移 |
| 新增 `order_sequence_state` | 订单级 `last_confirmed_seq` 是续单权威来源 | D08 新增表迁移（M6） |
| 发布制品（原始 protojson） | 新字段改变字节与摘要；`formatVersion=v2` 需 `versions` 非空 | 新消费者按 `formatVersion` 校验；旧核心不读清单会放行 v2，靠部署门禁（R13） |
| 旧 map 读新文档 | 严格解析失败→500，不会静默改数据 | 回滚窗口禁止写 v2；只读容错仅新版本提供 |
| `layout_receipts` | 无原报文列 | D08 补留存，否则布局结果只能重传 |

### 8.3 生成代码

| 文件 | 变化 |
| --- | --- |
| `internal/gen/rcsv1/release.pb.go` | 新增消息/枚举；`DraftDocument`/`DraftView`/`ActivateReleaseRequest` 追加字段；既有编号不变 |
| `internal/gen/rcsv1/release_grpc.pb.go` | 新增 7 个方法（2 个流式）与全方法名常量 |
| `internal/gen/rcsv1/device.pb.go` | 新增字段/枚举；`CheckCommandPermitReply` 追加 2；服务方法不变 |
| `internal/gen/rcsv1/common.pb.go` | `Issue.Severity` 与 4–7 字段 |
| `internal/gen/rcsv1/core.pb.go` | `GetActivationCapabilitiesRequest`、`ActivationCapabilities`（P4） |
| `internal/gen/rcsv1/core_grpc.pb.go` | `ReleaseActivationClient/Server` 新增 `GetActivationCapabilities`，常量 `ReleaseActivation_GetActivationCapabilities_FullMethodName`（P4） |
| `scripts/rcs-v1.pb` | 描述符集重新生成（运行时未加载，仅基线） |
| 编译 | 新类型与现有包无重名；旧代码可直接编译 |

### 8.4 契约测试

| 测试 | 影响 | 需补 |
| --- | --- | --- |
| `TestFieldNumbers`（现有 15 条） | 保持通过 | 补 §6.1 新编号断言（至少 `RobotOrder` 5/6/7、`MapEdge` 11–15、`MapDocument` 12/13、`Issue` 4、`ActivateReleaseRequest` 7、`CheckCommandPermitReply` 2） |
| `TestServiceMethodNames`（现有 9 条） | 保持通过 | 补 7 个 `/rcs.v1.MapRelease/*` 与 `/rcs.v1.ReleaseActivation/GetActivationCapabilities`（P4） |
| `TestFieldNumbers` 增补 | 新增 | `GetActivationCapabilitiesRequest.context=1`、`ActivationCapabilities.manifestFormats=1`、`maxDocumentSchemaVersion=2` |
| 生成物编译断言 | 新增 | `var _ rcsv1.ReleaseActivationClient = ...`；引用 `ReleaseActivation_GetActivationCapabilities_FullMethodName`，确保 `core.pb.go`/`core_grpc.pb.go` 与 proto 同源（P4） |
| `TestJSONMappingLowerCamelCase` | 保持通过 | 补 `allowedHeadingRad`、`fromDockNodeId`、`releasedThroughSequence`、`writerSchemaVersion`、`lastConfirmedSequence` |
| `tests/integration/admin_test.go` | 保持通过 | 批量保存、导入、导出回读、差异分页；新增 `supportedSchemaVersion` 预检与 409 断言 |
| `tests/integration/device_test.go` | 保持通过 | permit 失败零发布、协议引用不一致、续单边界；边界矩阵固定 `n>=3`，六点 `{start-1,start,start+1,start+2,max,max+2}` × 基础/续单；另加 `n=2` 退化用例单独断言 `start+2==max`（N4） |
| M1 回归 | 新增 | `formatVersion=v99` 清单→激活 `REJECTED`；清单读取超时→`MANIFEST_FETCH_FAILED` |
| M2 回归 | 新增 | 新文档→旧代码读取→明确 409/500 不兼容错误，不静默落库；未知字段写入→409 |

### 8.5 `check-generated.sh` 与 CI

- 逐字节比对 `internal/gen/rcsv1` 与 `scripts/rcs-v1.pb`；proto 与生成物必须同一提交。
- 工具链锁定：protoc `25.1`、`protoc-gen-go v1.34.2`、`protoc-gen-go-grpc 1.6.1`。
- CI 已执行：`.github/workflows/ci.yml:36`。
- 生成物禁止手改。

### 8.6 部署顺序

1. `rcs-core`（支持 field 7 / `VALIDATING` 重试 / `GetActivationCapabilities`；新增 `order_sequence_state`）
   - 回滚约束：存在 v2 制品或当前激活为 v2 时，禁止回滚到不支持 v2 的核心；先回退到 v1 并确认无 v2 制品。该条是部署检查项，不产生 API 错误码（E4）。
2. `rcs-map`（新方法 + v2 写入 + 降级检测 + 能力探测 + D08 迁移）
   - 写 v2 前必须 `GetActivationCapabilities` 返回 `"v2"`；旧核心→只写 v1。
3. `rcs-api` / UI（新路由 + `supportedSchemaVersion` 预检）
   - **窗口冻结（N2/S-d）**：`rcs-map` 升完到 `rcs-api` 升完之间，编辑器只读或停写；此时旧 api 读→改→写会把 v2 静默降级，新 map 的降级检测返回 409，二者缺一不可。
4. `rcs-vda5050`（类型化订单 + permit 客户端 + 序号接管）
   - **部署前置（N6）**：先在核心 mTLS/授权白名单登记 `rcs-vda5050` 服务身份并放通 `CheckCommandPermit`；用单台车做 canary，验证“核心不可达→零 MQTT 发布 + 告警”；未通过不得全站放量。
5. `rcs-periph` 可不动；模拟车按 D19 接新字段

顺序理由：`rcs-map` 写 v2 前必须已有能校验 v2 的核心（M1/N5）；适配器依赖核心 permit 与订单字段，放最后。任何一步失败按原版本回退，但核心回滚受第 1 条约束。

---

## 9. 生成流程（冻结后执行）

```bash
# 1. 先改 proto（按本文 §2–§4）
# 2. 同步 08 §4/§5/§8、18 §3/§5、19 §3（与 proto 同一提交）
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

提交门槛（M9）：08/18/19 三份文档字段名同步与 proto 同一提交；M1–M4 的回归用例（§8.4 最后两行）必须存在，否则不得合入。

---

## 10. 评审要点

- [ ] 所有新增字段编号与既有编号无冲突，`MapNode` 9 已 `reserved`（§6.1、§6.2）
- [ ] `optional` 只出现在“未声明 ≠ 0”字段；每个都有缺省语义（§6.1、§7）
- [ ] R2 的六点边界 `{start-1, start, start+1, start+2, max, max+2}` × {基础单, 续单} 均有明确结果，奇数拒绝、越界拒绝（M3/M4）；设 R 未设 start 时拒绝 `RELEASE_BOUNDARY_REQUIRES_START`
- [ ] 续单锚点 `nodeId` 与 `startSequence == last_confirmed_seq` 是硬前置（R2）
- [ ] R1 区分 planned/confirmed，`order_sequence_state` 迁移与 D08 对齐（M6）
- [ ] A1–A6：field 7 必填、空值按 v1 放行 + Issue、`FetchReleaseArtifact` 仅可选增强、`VALIDATING`、`versions` 必填项、能力探测与回滚禁令（M1/N1/N3/N5）
- [ ] R14：两段式读取、`supportedSchemaVersion` 预检、unknown-field 拒绝、**降级检测**、READ_ONLY 写入/发布双门禁、解析错误区分（M2/N2/N4）
- [ ] 「新 map + 旧 api」窗口同时具备降级检测与编辑冻结，不把新 api 的检查当作旧 api 的处置（N2）
- [ ] 边界测试固定 `n>=3`，并单列 `n=2` 退化用例（N4）
- [ ] §5 错误映射与现有 `writeErr` 一致，422 仍只用于校验报告（M7）
- [ ] `CheckCommandPermit` 服务在 `core.proto`、消息在 `device.proto`，无重复声明（M8）
- [ ] 18 §3 已删除“场景引用流程”，与 R10 一致（M9）
- [ ] 生成物、描述符、契约测试与文档同步同一提交，`check-generated.sh` 可通过

## 11. 明确不动项

| 项 | 结论 |
| --- | --- |
| `RequestContext.dispatchEpoch`（`common.proto:14`） | 类型、编号、语义均不动；新 RPC 不扩大必填范围 |
| `WorkflowRef` / `workflow.proto` / `MapScene.workflowId` | 不动；场景不引用流程版本 |
| `RobotAdapter` / `PeripheralAdapter` 方法 | 不加 permit 镜像 RPC，方法不变 |
| `SendCommandRequest` oneof 11–14 | 编号与类型不变 |
| 既有字段编号（`MapNode` 1–5、`MapEdge` 1–9、`MapConnection` 1–9、`MapDocument` 1–10、`ValidationReport` 1–4、`Issue` 1–3） | 不改号、不删除、不复用 |
| `core.proto` | 既有方法不改；追加 `ReleaseActivation.GetActivationCapabilities` 与 2 个消息（N5） |
| `release.proto` 的 `ActivateReleaseRequest` | **唯一例外**：追加 7 号 `formatVersion`（M1）；§11 原文“core.proto 不改”不覆盖此消息 |

## 12. 变更文件清单

| 文件 | 变更 |
| --- | --- |
| `rcs-architecture/proto/rcs/v1/common.proto` | `Issue` 追加 4–7 |
| `rcs-architecture/proto/rcs/v1/release.proto` | 7 个 RPC；9 个既有消息追加字段（含 `DraftDocument`/`DraftView`/`ActivateReleaseRequest`）；31 个新消息；13 个新枚举（含 `DraftDocument.Compatibility`） |
| `rcs-architecture/proto/rcs/v1/device.proto` | 8 个既有消息追加字段（含 `CheckCommandPermitReply`）；3 个新枚举 |
| `rcs-architecture/proto/rcs/v1/core.proto` | 追加 `GetActivationCapabilities` RPC + 2 个消息；既有方法不变 |
| `rcs-architecture/08服务间接口契约.md` | §4 比对集、§5 字段/激活校验/能力探测、§8 错误映射 |
| `rcs-architecture/18地图编辑器设计.md` | §3 字段名与“不引用流程”、§5 字段/只读文档 |
| `rcs-architecture/19VDA5050网关适配方案.md` | §3 序号/释放/permit 字段与边界表 |
| `rcs-runtime/internal/gen/rcsv1/*.pb.go`（含 `core.pb.go`、`core_grpc.pb.go`）、`scripts/rcs-v1.pb` | 生成物（后续生成，禁止手改） |
| `rcs-runtime/tests/contract`、`tests/integration` | 新增断言与用例（后续实现） |

---

## 13. 评审意见处理记录

### 13.1 必改项

| 编号 | 结论 | 落点 |
| --- | --- | --- |
| M1 清单校验落点 | **采纳** | `ActivateReleaseRequest.formatVersion=7`；A1–A6；`ReleaseManifest.versions` 必填项收窄；部署顺序 core 先行 |
| M2 写路径静默丢字段 | **采纳** | `MapDocument.schemaVersion=13`；三个 `writerSchemaVersion`；`DraftView.supportedSchemaVersion`；`DraftDocument.compatibility`；409 错误码 |
| M3 horizon 非连续 | **采纳** | R2 限定节点序号；`edges[i].released=(i+1<=k)`；奇数拒绝；边释放改造列入 D11 |
| M4 第四边界缺失 | **采纳** | R2 四边界表（基础/续单）；`R>max` 拒绝不截断；锚点硬前置；删除“只带锚点”歧义表述 |
| M5 尾序号不可恢复 | **采纳** | R1 接管规则 + `CheckCommandPermitReply.lastConfirmedSequence=2`；核心值为权威、本地落盘仅优化 |
| M6 planned/confirmed 矛盾 | **采纳** | R1 区分 planned/confirmed；`REJECTED_BEFORE_SEND` 不推进；`RESULT_UNKNOWN` 阻塞续单；新增 `rcs_core.order_sequence_state`（D08） |
| M7 错误码映射不符 | **采纳** | §5 重写：400/409/429/501；422 仅校验报告；`writeErr` 补 `Unimplemented`/`ResourceExhausted` |
| M8 文件归属写错 | **采纳** | §4.3 拆为 `core.proto` 服务 + `device.proto` 消息；§8.2 更正 `admin.go:251` 为 api 写入口；§12 计数改为 8 |
| M9 三份文档未同步 | **已执行** | 本轮实际修改 08 §4/§5/§8、18 §3/§5/§6、19 §3/§4；18 §3 删除“引用流程”。证据：交付回复中的 `git diff --stat` 与关键行 diff |

### 13.2 建议项

| 编号 | 结论 | 说明 |
| --- | --- | --- |
| S1 路由条数 | **采纳** | §8.1 改为 8 条 |
| S2 `remove` 布尔 | **采纳** | 改为空消息 `RemoveDraftDocument` |
| S3 permit 比对集 | **采纳** | §4.3 明确五字段；`lastSequenceId` 不参与 |
| S4 能力位 | **部分采纳** | 保留 `supportsTypedOrder` 作 fail-closed 总开关，新增 `typedOrderFeatures` 表达倒车/边动作；不改为纯位图，避免“未查询=0”歧义 |
| S5 chunk 上限 | **采纳** | R11 增 1 MiB 建议与 `MaxRecvMsgSize` |
| S6 `totalSizeBytes=0` | **采纳** | 字段注释明确 0=未知（§3.4） |
| S7 发布列表字段 | **采纳** | `ReleaseSummary.draftId/draftRevision`、`ListReleasesReply.totalCount` |
| S8 3.0.1 边字段 | **采纳** | 19 §3 标注“按版本条件编码”为待改代码点 |
| S9 `versions` 空 | **采纳** | `ReleaseManifest.versions` v2 必填；`FreezeRelease` 同批补写 |
| S10 核心不调 MapRelease | **修订** | 核心激活路径默认不读清单（A2 可选）；新增 `GetActivationCapabilities` 能力探测 |
| S11 `reserved 9` | **采纳** | `MapNode` 增 `reserved 9;` |

### 13.3 第二轮复评 N1–N6 与 S-a–S-f

| 编号 | 结论 | 落点 |
| --- | --- | --- |
| N1 core-first 自伤 | **采纳 a+c，b 记录为可选** | A1 空值按 v1 放行 + `MANIFEST_FORMAT_ASSUMED_V1`；A2 降为可选增强且不使用设备 grant；新 map 必填 field 7；核心回滚禁令（A6） |
| N2 旧 api + 新 map | **采纳** | R14 矩阵更正；map 侧“目标文档当前 v2 + 写入方 v1”文档级降级检测 409（E5）；§8.6 第 3 步冻结编辑；两段式读取 |
| N3（用户）设 R 未设 start | **采纳** | R2 新增字段组合规则：拒绝 `RELEASE_BOUNDARY_REQUIRES_START`，不得回退旧推导 |
| N3（报告）`ACTIVATING` 不存在 | **采纳** | A4 改为既有 `VALIDATING`；不新增枚举 |
| N4（用户）n≥3 矩阵 | **采纳** | §8.4 固定 `n>=3`，另加 `n=2` 退化用例单独断言 `start+2==max` |
| N4（报告）READ_ONLY | **采纳** | 两段式读取；`ValidateDraft` 阻断 `DOCUMENT_READ_ONLY`；`RequestRelease`/`FreezeRelease` 拒发只读文档 |
| N5（用户）U1 阻断 | **已闭合** | `GetActivationCapabilities` 能力探测 + map 写 v2 前强制校验 + 核心回滚禁令 |
| N5（报告）`writerSchemaVersion` 无声明块 | **采纳** | §3.7 补 `UpdateDraftDocumentRequest` 完整声明，注明 oneof 6/7、字段 8 |
| N6（用户）U2 mTLS | **已闭合** | §8.6 第 4 步部署检查单：服务身份白名单 + canary + fail-closed 验证；19 §3 同步 |
| N6（报告）M9 未执行 | **已执行** | 三份文档实际修改，diff 见交付回复；本表不再以“已同步”代替证据 |
| P1 证据对不上 | **已提供** | `contract/docs-sync.patch` + `contract/docs/` 三份完整文件 + HEAD/status/sha256（见交付回复） |
| P2 confirmed 歧义 | **采纳** | R1：`ATTEMPTED` 唯一常规推进；`RESULT_UNKNOWN` 仅补账分支推进一次 |
| P3 A2 授权 | **采纳** | A2 标注“未设计、默认关闭”；列出 `release.go` 四条改造分支，未完成不得开启 |
| P4 探测失败处理 | **采纳** | A7：`core==nil`/`UNAVAILABLE`/超时→503、`UNIMPLEMENTED`/不含 v2→409，禁止降级 v1；补 `core.pb.go`/`core_grpc.pb.go` 与方法名断言 |

### 13.4 第四轮复核 E1–E6

| 编号 | 结论 | 落点 |
| --- | --- | --- |
| E1 R13 与 A1/A2 矛盾 | **已改** | R13 第二条改为“缺省按 v1 放行，不读取清单”，与 A1/A2/A4 口径一致 |
| E2 503 缺码 | **已补** | §5 依赖不可用行加入 `CORE_UNREACHABLE` |
| E3 patch 行尾空格 | **已修** | 清理三份文档行尾空白后重新导出 `docs-sync.patch` |
| E4 回滚码无返回点 | **已删码** | 改为部署检查项，明确“不产生 API 错误码”；§5/A6/§8.6/08 同步删除 |
| E5 降级检测误拒 | **已收窄** | 由草稿级改为**文档级**：仅目标文档当前为 v2 且写入 v1 时拒绝；新建文档与同草稿其他 v1 文档不受影响 |
| E6 补账幂等键 | **已明确** | 幂等键 = `(attempt, 终态结果)`，首次推进生效 |
| S-a `versions` 过严 | **采纳** | A3 仅要求 `releaseId/mapRevision/domainRevision/deviceProfileRevision` 必填 |
| S-b 终态证据 | **采纳** | R1 收敛为：`ATTEMPTED` 是唯一常规推进点；`RESULT_UNKNOWN` 仅在补账确认“已执行”后推进一次 |
| S-c 迁移路径 | **采纳** | R1/R5 写明 `migrations/core|map/` 按序追加 |
| S-d 窗口风险 | **采纳** | §8.6 第 3 步“只读或停写” |
| S-e 旧 map 无 v2 | **采纳** | R14 矩阵前提注记 |
| S-f `""` 语义 | **采纳** | A1 注 `""` 仅等价 v1，不向下游传递 |

## 14. 仍未达成一致 / 遗留

| 编号 | 事项 | 当前处理 |
| --- | --- | --- |
| U1 旧核心无法拒 v2 | **已闭合（N5）** | 增加 `GetActivationCapabilities`；map 写 v2 前探测；核心回滚禁令 |
| U2 permit mTLS | **已闭合（N6）** | 写入 §8.6 部署检查单：服务身份白名单 + canary + fail-closed 验证 |
| U3 `order_sequence_state` 清理 | 未阻断 | 建议订单归档即删行或 TTL；由 D08 定 |
| U4 400 vs 422 | 未阻断 | 本期 422 仅校验报告；统一 422 需改全局映射 |
| U5 布局原报文留存 | 未阻断 | D08 设计；`sourceRef` 可随重传携带 |
| U6 `typedOrderFeatures` 取值 | 未阻断 | 提示位，未知值忽略；D11/D20 签署后冻结 |
| U7 v2 精确字段 | **已闭合** | R14 机械判定：`schemaVersion=="v2"` 或出现 6–15 号任一新增字段 |
