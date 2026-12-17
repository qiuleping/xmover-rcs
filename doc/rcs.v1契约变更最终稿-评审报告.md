# rcs.v1 契约变更最终稿 评审报告

- 评审对象：`/trae/shared/agv2_54f7e628fa413e952e380e3ee8bfe86839dd8d36/contract/rcs.v1契约变更最终稿.md`（40 057 B）
- 完整性校验：SHA-256 = `38f3fb9e2cd84ebfdc569ea20afe95f03f5b5a3a2017f22acb320f2a8169f411`，与送审值一致
- 对照基线：仓库 HEAD `17295ad`（与契约声明基线一致），`git status` 干净
- 评审范围：`rcs-architecture/proto/rcs/v1/{common,release,device,core}.proto`、`rcs-architecture/{08,18,19}*.md`、`rcs-runtime/internal/{core,maps,vda5050,api}`、`migrations/{core,map}`、`tests/contract`
- 评审性质：只读评审。未修改 proto、未生成代码、未提交。

## 结论

**有条件通过**

理由：字段编号与枚举命名层面**没有发现任何冲突、复用或保留位违规**，7 个新 RPC 为纯追加，对现有调用方与生成代码是线兼容的；这部分可以照改。但 §7 的冻结语义中有 4 条（R1、R2、R13、R14）在现有实现下**无法按字面落地或被现有链路架空**，另有 3 项文档归属/错误码与实现不符。这些属于"规则需补正后再编码"，不涉及推翻编号方案，因此判为有条件通过，不建议直接进入编码。

必改项 9 条（M1–M9），其中 M1–M4 为阻断级：不改则无法实现或会静默损坏数据。

---

## 一、逐项核对结果

### 1. 字段编号冲突 / 复用 / 保留位

**结论：通过。** 全部新增字段号均为空闲号，无复用。

逐条核对（现有定义 → 新增号）：

| 消息 | 现有已用号 | 新增号 | 结论 |
| --- | --- | --- | --- |
| `Issue` | 1–3 | 4、5、6、7 | 空闲，且 `ErrorDetail.issues` 复用不受影响 |
| `MapNode` | 1–5 | 6、7、8（9 不声明） | 空闲 |
| `MapEdge` | 1–9（9 为 `optional maxLoadKg`） | 10–15 | 空闲 |
| `MapConnection` | 1–9 | 10–15 | 空闲 |
| `MapDocument` | 1–10 | 11、12 | 空闲 |
| `ValidationReport` | 1–4 | 5、6 | 空闲 |
| `ReleaseManifest` | 1–2 | 3 | 空闲 |
| `RouteNode` | 1–2 | 3 | 空闲 |
| `RouteEdge` | 1–3 | 4、5 | 空闲 |
| `RobotOrder` | 1–4 | 5、6、7 | 空闲 |
| `DeviceAction` | 1–4 | 5、6 | 空闲 |
| `ProtocolCommandRef` | 1–5 | 6 | 空闲 |
| `DeviceCapabilities` | 1–5 | 6 | 空闲 |
| `CheckCommandPermitRequest` | 1–5 | 6 | 空闲 |

其他核对点：

- `SendCommandRequest` oneof 11–14 在 [device.proto](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/proto/rcs/v1/device.proto#L155-L160) 未改动，与契约 §11 一致，`TestFieldNumbers` 的 15 条断言继续成立。
- 全仓 proto **没有任何 `reserved` 声明**，因此不存在"撞保留位"问题。`MapNode` 9 号"预留但不声明"在 proto3 下合法；但因为没有 `reserved 9;`，后续误用不会被编译器拦住，只能靠文档约束。
- 枚举命名：新增顶层枚举 5 个（`RoutePreviewMode`、`ImportFormat`、`MapObjectKind`、`DiffChange`、`BusinessPhase`）取值均带自身前缀，包内唯一；其余 10 个为嵌套枚举，`MapEdge.TravelDirection` 与 `RouteEdge.TravelDirection` 同名合法（Go 侧生成 `MapEdge_TRAVEL_DIRECTION_*` / `RouteEdge_TRAVEL_DIRECTION_*`，不撞）。
- 数量自洽：§12 声明的"30 个新消息、12 个新枚举（release）、7 个既有消息 + 3 个枚举（device）、6 个既有消息（release）"与实际逐个数一致。
- `optional` 用法：`startSequence`/`releasedThroughSequence`（0 是合法基础单序号）、`leftWidthM`/`rightWidthM`/`speedLimitMps`、`capacity`（0=禁止通行）、`lastSequenceId` 都确属"未声明 ≠ 零值"，用法正确。

### 2. R1–R15 在现有事务 / 序号 / 会话模型下的可实现性

**结论：不通过（规则层）。** 逐条如下。

| 规则 | 可实现性 | 说明 |
| --- | --- | --- |
| R1 序号分配 | 部分 | `startSequence + 2i / +2i+1` 与 [adapter.go](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/vda5050/adapter.go#L455-L489) 现有推导完全同构，基础单与续单都吻合；但"同事务写 lastSequenceId"与外发顺序冲突（M6），且核心当前**根本不产生 `RobotOrder`**（只发 `robotAction`，见 [worker.go](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/core/worker.go#L596-L620)） |
| R2 释放边界 | 不通过 | 缺上界越界规则、奇数序号边界会破坏 VDA horizon 连续性、`R == startSequence` 表述自相矛盾（M3、M4） |
| R3 业务阶段 | 可 | `businessPhase` 订单级、取放拆单，与 `updateIndex` 续单模型不冲突 |
| R4 设施方向 | 可 | 成对校验落在 `MapConnection.facility`，编译期可做 |
| R5 导入候选 | 可（有前置） | 需新增 `rcs_map` 迁移建候选表；`layout_receipts` 确实没有原报文列（[0002_layout_receipts.sql](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/migrations/map/0002_layout_receipts.sql#L5-L14)），契约 §8.2 描述准确 |
| R6 几何 | 可 | 固定 4 点三次贝塞尔在 de Casteljau 分割下仍闭合（一分二各 4 点），反向逆序保形 |
| R7 宽度 | 可 | — |
| R8 限速 | 可 | 优先级链在编译器内可判 |
| R9 容量 | 可 | — |
| R10 场景 | 可 | 跨图按 `sceneId` 聚合在草稿组合校验内完成 |
| R11 导入传输 | 可（有前置） | 需给 chunk 上限，见 S5 |
| R12 导出 | 可 | — |
| R13 清单格式 | **不通过** | 核心拿不到 `ReleaseManifest` 本体（M1） |
| R14 混部 | **不通过** | 单版本切换不足以覆盖写入侧静默丢字段（M2） |
| R15 发令许可 | 可（有前置） | 规则与 [08 §4](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/08服务间接口契约.md) 已一致；但适配器目前没有到核心的 gRPC 客户端，属新增依赖方向 |

关于"四条序号边界 + 续单锚点"的具体结论：

- **下界**：`R < startSequence` → 拒绝，规则明确 ✅
- **空释放**：`R == startSequence` 在续单成立（锚点恒 `false`，无新元素释放）；但在**基础单**与"基础单 `released = seq <= R`"直接冲突——按后者会释放 `nodes[0]`，按前句又"不释放新元素"。基础单没有锚点，这句是照续单写的，须改写 ❌
- **上界**：`R == startSequence + 2×(len(nodes)-1)` 成立；但**`R > 上界` 完全未定义**（拒绝？截断到上界？），这是第四条边界 ❌
- **步长**：R2 允许 R 落在任意整数序号，包括**边序号**（`start+2i+1`）。此时 `edge[i]` 已释放而 `nodes[i+1]` 未释放，形成"已释放边指向未释放终点节点"的非连续 horizon，VDA 5050 不允许；现有实现更是把边恒设为 `Released: true`（[adapter.go:484](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/vda5050/adapter.go#L484)），一旦按 R2 改造必然踩到 ❌
- **续单锚点**：规则默认 `nodes[0]` 是上一单末节点，但**从未写明"续单 `nodes[0].nodeId` 必须等于上一单末节点"**；现有适配器是强校验的（[adapter.go:446](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/vda5050/adapter.go#L446-L449)），条款应显式化 ⚠️

### 3. 7 个新 RPC 与流式签名的影响

**结论：通过（生成代码层面）/ 有条件（HTTP 映射层面）。**

- 纯追加方法，无重命名、无签名改动，旧客户端按方法名调用不受影响；旧 `rcs-map` 对新方法返回 `UNIMPLEMENTED`。
- `maps.Service` 已嵌入 `UnimplementedMapReleaseServer`（[service.go:20](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/service.go#L20)），新增服务端方法**不会破坏现有编译**，未实现即默认 `UNIMPLEMENTED`，与 §8.6"rcs-map 先行"的排布自洽。
- 两个流式（`PreviewImport` 客户端流、`ExportDraft` 服务端流）在当前架构下可行：`rcs-api` 是自写 `net/http` 路由 + 生成式 gRPC 客户端，不经 grpc-gateway，因此不受"gateway 不支持客户端流"的限制。
- 生成物影响与 §8.3 描述一致：`release_grpc.pb.go` 增 7 个方法（含 2 个流式全名常量）、`scripts/rcs-v1.pb` 需同提交重生成（[check-generated.sh](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/scripts/check-generated.sh#L18-L22) 逐字节比对，CI 在第 36 行已挂）。
- **问题**：§5 的错误码→HTTP 映射与现有 `writeErr` 不一致（M7）；新增 7 条路由与既有路由的 pattern 不冲突，Go 1.22 mux 可共存 ✅。

### 4. 旧 rcs-map 的 protojson 未知字段风险

**结论：不通过。单版本切换不足够。**

实测当前行为（三处，均未设 `DiscardUnknown`，全仓 0 处）：

1. 读：`GetDraftDocument` → `convertMapDocument` → [protojson.Unmarshal](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/service.go#L88) 严格解析。旧 map 读含新字段的文档 → 解析失败 → 直接 `INTERNAL_ERROR` 500（[service.go:72-75](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/service.go#L72-L75)），不是"忽略"。
2. 校验：同一严格解析在 [service.go:232,236](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/service.go#L231-L239) 被 `err == nil` 吞掉，最终返回业务码 `DOCUMENT_PARSE_FAILED`（"文档无法解析"）。**版本不兼容被伪装成数据损坏**，运维无法区分。
3. 写：这是最危险的一条。`UpdateDraftDocument` 收到的是**类型化** `DraftDocument`，旧 map 的生成代码会把新字段存进 unknown fields，而 [protojson.Marshal](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/service.go#L141-L146) **不序列化 unknown fields** → 落库静默丢弃新字段，接口仍返回 200。

含义：`DiscardUnknown=true` 只解决第 1 条的报错，不能解决第 3 条的**静默数据丢失**；而 R14 的"写入前校验服务版本一致"目前**没有任何契约落点**——`draft_documents` 没有 schema 版本列（[0002_layout_receipts.sql](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/migrations/map/0002_layout_receipts.sql#L16-L24)），`UpdateDraftDocumentRequest` 也没有携带写入方版本。回滚 `rcs-map`（而 `rcs-api` 仍是新版）就会命中这条路径。

### 5. 新核心 + 旧适配器的 `supportsTypedOrder` 门禁

**结论：条件可落地。** 语义方向是对的：旧适配器不认 6 号字段 → 反序列化为 `false` → 核心退化为基础订单，**fail-closed**，不会误发类型化字段。

但两个前置在当前代码里不存在：

- 核心**没有任何 `GetCapabilities` 调用**（仅 [ops.go:79](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/api/ops.go#L79) 用于外设诊断），也没有能力缓存表/刷新策略；门禁要落地必须新增"核心→适配器能力查询 + 缓存 + 过期/失联降级"。
- `bool` 把"不支持"与"未查询/查询失败"混为一谈。一旦能力查询超时，核心会静默退化成旧订单形态，需要在规则里写明 fail-closed + 告警，否则现场表现为"部分车莫名其妙没收到点边动作"。
- 另外核心当前完全不产生订单，门禁的"false 分支"实际上是要求永久保留一套 legacy 订单生成逻辑，成本应在契约里显式认领。

### 6. `formatVersion` 的校验落点

**结论：不通过（规则落空）。**

契约 R13 写"核心激活前校验，不支持则 `REJECTED`"，但现有链路上核心**根本拿不到清单内容**：

- `ActivateReleaseRequest.manifest` 的类型是 `ArtifactRef`，不是 `ReleaseManifest`（[release.proto:213-220](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/proto/rcs/v1/release.proto#L213-L220)）。
- 核心只做 `validateArtifactRef`（摘要长度/非零）并把**这个 ref** 序列化进 `activations.manifest`（[activation.go:39-45](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/core/activation.go#L39-L45)、[:91-98](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/core/activation.go#L89-L99)）。
- `rcs-map` 传给核心的也是 `ManifestRef`（[release.go:284-291](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/release.go#L284-L291)）。
- [08 §5 第 2 步](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/08服务间接口契约.md)确实写了"核心持久登记后…随后调用 `FetchReleaseArtifact` 读取清单与所需制品"，但**实现里没有这一步**。

所以对"旧核心激活路径是否真的不解析清单"的准确回答是：**旧核心比"不解析"更彻底——它连清单内容都没取过**，因此会无条件放行 `v2` 清单。同理，"新核心校验"也不是加几行判断就行，而是要先补出 08 §5 描述的 fetch+parse 链路（含读取授权与失败语义），或在 `ActivateReleaseRequest` 追加一个 `formatVersion`（新号 7，追加合法）。

附带问题：`FreezeRelease` 构造清单时只写了 `Artifacts`，**从未填写 `VersionSet versions`**（[release.go:70](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/release.go#L70)）。契约要求新编译器写 `formatVersion=v2`，那么同批也必须把 `versions` 补上，否则新核心即使拿到清单也校验不了版本集。

### 7. 与 08 / 18 / 19 的一致性

**结论：不一致（未同步）。** 关键词实测命中（08 / 18 / 19）：

| 关键词 | 08 | 18 | 19 |
| --- | --- | --- | --- |
| `formatVersion`、`supportsTypedOrder`、`startSequence`、`releasedThroughSequence`、`businessPhase` | 0 | 0 | 0 |
| `ApplyDraftChanges`、`PreviewRoute`、`ExportDraft`、`GetDraftDiff`、`ListReleases` | 0 | 1 | 0 |
| `geometryPoints`、`turnConstraint`、`scenes`、`capacity`、`vehicleTypeLimits` | 0 | 0 | 0 |

即三份文档目前仍是"语义描述"，没有任何最终字段名/编号。契约 §9 把"同步 08 §4/§5/§8、18 §3/§5、19 §3"列为待办，思路正确，但**没有给出门槛**：只要文档未同步就存在两套口径，D08/D16/D19 的多人并行开发会分叉。

已发现的**实质矛盾**（不只是缺字段）：

- [18 §3 第 38 行](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/18地图编辑器设计.md#L38)："`sceneId` 配置作业入口、允许车型及地图范围，通过发布包**引用地图和流程**" —— 与 R10 / Q11"不引用 workflow、不引入 `workflowId`"直接相反，18 必须改。
- [19 §3 第 2 条](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/19VDA5050网关适配方案.md)："节点与边共用连续序列，初始节点从 0 开始…从上一已释放末节点及其原序号拼接" —— 与 R1/R2 **语义一致** ✅，只差字段名；但"初始节点从 0 开始"在续单场景需要补一句"锚点沿用原序号"。
- [08 §4](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/08服务间接口契约.md)已写"适配器在实际外发前按…复核"，与 R15 一致 ✅；但未提 `protocolRef` 的参数位置与比对字段集。
- 18 §4.2 提到"试算缓存以 `(siteId, draftId, draftRevision, 编译器版本)` 隔离"，而 `ValidationReport` 有 `compilerVersion`、`ReleaseManifest` 只有 `formatVersion`——两个"版本"口径需要在文档里区分清楚，否则实现时容易混用。

**遗漏字段**（对照 08/18 的业务诉求）：

- `ReleaseSummary` 缺 `draftId` / `draftRevision`：18 MAP-008 要求"查看版本差异和受影响范围"，`ListReleases` 只能列到 `releaseId`/`baseReleaseId`，无法回溯是哪次草稿修订发布的。
- 缺 **文档级 schema/格式版本**字段（`MapDocument.schemaVersion` 或 `DraftDocument` 平级），这是 R14 唯一的可判定落点（见 M2）。
- `ImportPreview` 未回显 `sourceRef`；`ApplyImport` 无法核对调用方声称的来源（只有 `sourceSha256` 可校验）。
- `PreviewRouteReply` 未回显 `vehicleTypeId` / 实际 `headingRad`，试算结果不可复现（18 §4.2 要求"标明版本及限制原因"）。
- `DeviceCapabilities.supportsTypedOrder` 为单一布尔，无法表达"支持类型化订单但不支持倒车/边动作"的车型（19 §3 表中 `travelDirection=REVERSE` 是"车型动作/参数表达"）。

---

## 二、必改项

### M1（阻断）R13 校验落点不存在，核心拿不到 `ReleaseManifest`

证据：`ActivateReleaseRequest.manifest` 是 `ArtifactRef`（[release.proto:213-220](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/proto/rcs/v1/release.proto#L213-L220)）；核心只校验 ref 并原样存库（[activation.go:39-45](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/core/activation.go#L39-L45)）；map 传的是 ref（[release.go:284](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/release.go#L284)）；08 §5 第 2 步的 fetch 未实现。

要求（二选一，建议都做）：

1. 给 `ActivateReleaseRequest` 追加 `string formatVersion = 7;`（追加合法，但需同步修改契约 §11"core.proto 不改"的措辞——该消息实际在 `release.proto`，见 M8），核心在 `validateArtifactRef` 之后比对支持集，不支持置 `REJECTED`；
2. 明确核心实现 08 §5 第 2 步的"读清单"（`FetchReleaseArtifact` + 校验 + 解析 `formatVersion`），并写明读取失败/授权失败时激活的终态。

同时必须修 `FreezeRelease` 写入 `ReleaseManifest.versions`（[release.go:70](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/release.go#L70)），否则"新编译器写 v2"只写了半个清单。

### M2（阻断）R14 的定义不足以防止写入侧静默丢字段

证据见 §4。要求：

1. 在文档载体上加 schema/格式版本字段（`MapDocument` 追加或 `DraftDocument` 追加），并在 `UpdateDraftDocumentRequest`/`ApplyDraftChangesRequest` 上带写入方版本；
2. 写入侧必须**拒绝**而非丢弃：旧服务收到消息后检查 `len(msg.ProtoReflect().GetUnknown()) > 0` 或 `详情版本 > 自身版本` → 返回 `FAILED_PRECONDITION`/`UNSUPPORTED_FORMAT`，明确禁止回写；
3. 读取侧 `DiscardUnknown=true` 只能定位为"只读容错"，且必须在合同里写明"该路径返回的文档禁止再保存"；
4. 解析失败要与"文档损坏"区分错误码（现在混为 `DOCUMENT_PARSE_FAILED`），否则回滚当天排障会误判为数据损坏。

### M3（阻断）R2 允许 R 落在边序号，产生非连续 horizon

要求：把 `releasedThroughSequence` 的合法集合限定为节点序号 `{start, start+2, …, start+2(n-1)}`；奇数（边序号）取值拒绝或明确向下取整到 `start+2k`，并说明理由（VDA 已释放边不得指向未释放终点节点）。同时把现有"边恒 `Released: true`"（[adapter.go:484](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/vda5050/adapter.go#L484)）列为必须改造点。

### M4（阻断）R2 缺第四边界，且"空释放"表述与基础单冲突

要求：补 `R > start+2(n-1)` 的处置（建议拒绝，代码 `INVALID_ARGUMENT`）；把"`R == 上界`"与"`R == 下界`"两种边界分别对**基础单/续单**写出完整取值表（4 种 × 2 类），删掉"只带锚点，不释放新元素"这句只对续单成立的表述。并把"续单 `nodes[0].nodeId` 必须等于上一单末节点"写成硬性前置。

### M5（阻断）适配器尾序号无持久化，续单在重启后不可恢复

证据：`sentOrder` 只是内存字段（[adapter.go:60](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/vda5050/adapter.go#L60)、[:371](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/vda5050/adapter.go#L371)、[:382](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/vda5050/adapter.go#L382)），重启后 `prev.has=false`，续单被 [adapter.go:438-442](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/vda5050/adapter.go#L438-L442) 直接拒绝且永久不可自愈。

R1 把"核心持久 `lastSequenceId`、适配器只校验"作为冻结前提，但校验方自己无状态。要求：明确重启/换实例后的接管规则（适配器持久化尾序号落盘，或以核心 `lastSequenceId` 为权威做一次性接管并记录审计），否则该规则只在"进程不重启"的理想条件下成立。

### M6（阻断）R1 的"同事务写 lastSequenceId"与发令顺序矛盾，且"上一单"无可靠来源

证据：`RegisterSendAttempt` 先提交（[worker.go:480](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/core/worker.go#L480)）→ 再复核许可（[:489](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/core/worker.go#L489)）→ 最后外发（[:499](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/core/worker.go#L499)）。许可被拒时"已发出"的序号已经落库，重试按 R1 推导 `startSequence` 会与适配器真实尾序号不一致，而 R1 又规定不一致必须 `INVALID_ARGUMENT` 零发布 → 该订单永久卡死。

要求：区分 `planned`/`confirmed` 两个值（或改为适配器返回 `ATTEMPTED` 后再写入），并明确"上一单 `lastSequenceId`"的读取来源。当前 `send_attempts` 只能按 `protocol_ref->>'orderId'` 检索（[0008:26](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/migrations/core/0008_command_execution.sql#L26)），既无索引也无订单级记录，建议补订单级字段或独立表并说明是否需要迁移。

### M7（必改）§5 错误码 → HTTP 映射与现有实现不符

证据：[admin.go:443-444](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/api/admin.go#L443-L444) `InvalidArgument → 400`，契约写 422；[admin.go:439-453](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/api/admin.go#L439-L453) 未处理 `Unimplemented` / `ResourceExhausted`，会落成 **500**，契约要求 501/503 与"预算耗尽可重试"。

422 在仓库里只用于"校验报告未通过"这一种语义（[admin.go:326-331](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/api/admin.go#L326-L331)，对应 [admin_test.go:225](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/tests/integration/admin_test.go#L225) 的断言）。要求：统一口径——要么契约改成 400/409/503 并保留 422 仅用于校验报告，要么明确要改 `writeErr` 并列出对现有 8 条路由的影响面（现有集成测试有 422/409 断言，改动即破坏）。

### M8（必改）§4.3 文件归属写错：`CheckCommandPermitRequest` 在 `device.proto`

契约 §4.3 标题标注"文件：core.proto（已存在…消息定义共用 device.proto 的声明）"，该消息实际定义在 [device.proto:163-169](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/proto/rcs/v1/device.proto#L163-L169)，`core.proto` 只有服务声明（[core.proto:25-31](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/proto/rcs/v1/core.proto#L25-L31)，第 28 行即契约引用的位置）。照改时极易在 `core.proto` 里重复声明导致编译失败。要求：改为 `device.proto`，并把 §12 的 device.proto 计数（"7 个既有消息"）与此处一致。

同类归属错误：§8.2 把 `internal/api/admin.go:251` 归为"旧 `rcs-map` 读取"，实际是 `rcs-api` 的写入口（严格解析新字段 → 400）。风险面因此比契约描述更大（旧 api 也会拒新字段），应在 §8.1/§8.2 更正。

### M9（必改）08/18/19 未同步，且 18 §3 与 R10 冲突

要求：把"同步三份文档"从 §9 的流程注释提升为**与 proto 同一提交的验收条件**，并至少消除 [18 §3 第 38 行](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/18地图编辑器设计.md#L38)"场景引用流程"与 R10"不引用 `workflowId`"的矛盾；把 §6.1 的 35 条字段编号表原样落入 08 §5，把 R1/R2/R3 落入 19 §3，把 R4/R10 落入 18 §3。

---

## 三、建议项

- **S1** 契约称"现有 7 条地图路由"，实际 [admin.go:52-59](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/api/admin.go#L52-L59) 共 8 条（含 `POST /releases`、`GET /releases/{activationId}`）。影响面评估应按 8 条口径。
- **S2** `DraftDocumentChange.remove` 用 `bool` 放在 oneof 里，语义上 `remove=false` 既"存在"又"未删除"，建议改为空消息 `Remove remove = 3;`。
- **S3** 明确 permit 的比对字段集。现有 `protocolRefConflict` 只比 `orderId`/`orderUpdateId`/`actionId`/`peripheralRequestId`（[device.go:558-580](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/core/device.go#L558-L580)），不比较 `protocolVersion` 与新增的 `lastSequenceId`；R15 说"以计划 `protocolRef` 调用"但没说比哪些，需写明，否则新旧适配器行为会不一致。
- **S4** `supportsTypedOrder` 建议改为按动作/能力位表达（倒车、边动作、订单动作），并写明"能力查询失败 = 按 false 处理 + 告警"。
- **S5** R11 未给 chunk 上限。gRPC 默认单消息 4 MiB，64 MiB 单包必须切片；建议写明 chunk 建议值（如 1 MiB）与 `rcs-api` 的 `MaxRecvMsgSize` 配置。
- **S6** `ImportUploadHeader.totalSizeBytes` 用 `0=未知` 表达"未声明"，与"未声明 ≠ 零值必须 optional"的自定规则不完全一致；0 无业务意义，可接受，建议在字段注释里显式写明。
- **S7** `ReleaseSummary` 补 `draftId` / `draftRevision`（见 §7 遗漏字段）；`ListReleasesReply` 可考虑补 `totalCount`（分页 UI 需要）。
- **S8** 19 §3 的线协议表写"VDA 3.0.1 边不带 `start/endNodeId`"，但现有报文恒发这两个字段（[adapter.go:483-486](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/vda5050/adapter.go#L483-L486)）。该表一旦冻结，适配器必须加"按协议版本条件编码"，建议在契约里显式列为待改代码点，避免被当作既有能力。
- **S9** `ReleaseManifest` 现只写 `Artifacts`（[release.go:70](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/release.go#L70)），`VersionSet` 长期为空。既然本次要动清单格式，建议一并把 `versions` 纳入必填并加校验，否则"制品版本集"这一层设计始终悬空。
- **S10** §8.1 "`rcs-core` 不调用 `MapRelease`"与 08 §5 第 2 步（核心读清单）冲突，按 M1 的方案统一后再改此表。
- **S11** `MapNode` 9 号建议写 `reserved 9;`（后续要用时再改注释声明），成本极低且能防误用；若坚持"预留但不 reserved"，请在 §6.1 明示"该号不得被任何其他字段占用"。

---

## 四、已确认无问题的部分

- 字段编号全部空闲，无复用、无删除、无改号（14 张既有消息逐一核对，见 §1 表）。
- 枚举取值包内前缀唯一，嵌套同名枚举合法，Go 生成名不冲突。
- `SendCommandRequest` oneof 11–14、`RequestContext.dispatchEpoch`、`RobotAdapter`/`PeripheralAdapter` 方法均未改动，与 §11"明确不动项"一致。
- `send_attempts.protocol_ref` 是 `jsonb`（[0008:26](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/migrations/core/0008_command_execution.sql#L26)），追加 `lastSequenceId` 确实**无需迁移**，契约 §8.2 判断正确。
- `layout_receipts` 确实无原报文列，契约 §8.2 的"需补留存"判断正确。
- `TestFieldNumbers` 15 条、`TestServiceMethodNames` 9 条、`TestJSONMappingLowerCamelCase` 的现状与契约 §8.4 描述完全一致；新增断言清单（`RobotOrder` 5/6/7、`MapEdge` 11–15、`MapDocument` 12、`Issue` 4）方向正确。
- 工具链锁定（protoc 25.1 / protoc-gen-go v1.34.2 / protoc-gen-go-grpc 1.6.1）、`check-generated.sh` 逐字节比对、CI 挂载位置（`.github/workflows/ci.yml:36`）均与仓库实际一致。
- `ReleaseManifest` 追加 3 号字段、`ValidationReport` 追加 5/6 号字段，对既有 `RequestRelease`/`ValidateDraft` 线上报文无破坏。

---

## 五、验证方式与遗留风险

本次评审为**静态核对**：比对契约文本与 4 份 proto、3 份设计文档、`internal/{core,maps,vda5050,api}` 的关键实现路径、2 个域的迁移脚本、契约测试。未执行构建与测试（评审不产出代码）。

建议在修订稿通过后按以下顺序验证闭环：

1. 改 proto → `bash scripts/generate-proto.sh` → `bash scripts/check-generated.sh`（确认编号与描述符同提交）；
2. 补 `tests/contract` 的编号/JSON 键断言（§8.4 清单）；
3. M2 的回归用例：新文档 → 旧代码读取 → 必须返回明确的不兼容错误码，而不是 500/静默落库；
4. M1 的回归用例：`formatVersion=v99` 清单 → 激活必须 `REJECTED`；
5. M3/M4 的边界用例：`R ∈ {start-1, start, start+1, start+2, max, max+2}` 六点 × {基础单, 续单}。

遗留风险（不影响本次结论，但需在实现阶段认领）：

- 核心当前不产生 `RobotOrder`，R1/R2/R3 的生产端全部是新代码，工作量与回归面（`internal/vda5050` 既有 500+ 行订单校验）都不小；
- 适配器新增"发令前调核心 permit"是新的依赖方向（适配器→核心），需要新增配置、mTLS 服务身份放行条目，并定义核心不可达时的行为；
- 单版本切换意味着 `rcs-map` 回滚窗口内不能有任何新字段写入，这在多实例/蓝绿场景下需要额外的写入门禁（M2 落地后才能保证）。
