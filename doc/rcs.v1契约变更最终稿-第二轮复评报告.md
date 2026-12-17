# rcs.v1 契约变更最终稿（v2 修订稿）第二轮复评报告

- 评审对象：`/trae/shared/agv2_54f7e628fa413e952e380e3ee8bfe86839dd8d36/contract/rcs.v1契约变更最终稿.md`
- 完整性校验：SHA-256 = `718a6e1cff53f8d521906da4cabd5b8bb665a8415ba27b394ba83d9273a64d78`，1203 行 / 59 782 B，与送审值一致
- 仓库状态：HEAD `12e7633`，与声明基线 `17295ad` 的差异**仅**为上一轮评审报告（`doc/` 下 263 行），proto / 业务代码 / 08、18、19 三份文档与基线逐字节相同
- 评审性质：只读。未改 proto、未生成、未提交。

## 结论

**有条件通过**

M1、M3、M4、M5、M6、M7、M8 已实质闭合，且闭合方式与现有事务、序号、错误码模型对得上。剩余 6 项必改（N1–N6），其中 N1、N2 会在**文档规定的部署窗口内造成真实故障**（激活全拒 / 静默降级丢字段），N6 是上一轮 M9 未执行。

不建议在 N1、N2 修正前进入编码。

---

## 一、上一轮 M1–M9 闭合矩阵

| 编号 | 状态 | 核对结论与证据 |
| --- | --- | --- |
| M1 清单校验落点 | **部分闭合** | `ActivateReleaseRequest.formatVersion=7` 已追加（§3.7、§6.1），A1/A3/A5 与现有 `validateArtifactRef` 时序可衔接；`REJECTED` 终态在 [activation.go](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/core/activation.go#L108-L116) 已有落点。**但 A2「核心读取清单」在当前授权模型下不可实现**，且该缺口会让部署第 1 步失效 → N1 |
| M2 写路径静默丢字段 | **部分闭合** | `MapDocument.schemaVersion=13` + 三个 `writerSchemaVersion` + `DraftView.supportedSchemaVersion` + unknown-field 拒绝，逻辑闭环成立（proto3 保留 unknown fields，旧 map 确实能检测并 409）。**但「旧 api + 新 map」这一组合的结论是错的** → N2；READ_ONLY 的发布门禁与读取判定次序缺失 → N4 |
| M3 horizon 非连续 | **闭合** | R2 把 `R` 限定为节点序号，奇数直接拒绝且明确「不向下取整」；`edges[i].released=(i+1<=k)` 与 `nodes[i].released` 严格配对。逐组合验算见 §三 |
| M4 第四边界 / 锚点 | **闭合** | `R<start`、奇数、`R>maxSeq`、区间内四类齐全，区间内按基础/续单 × 3 行展开共 6 组合，`R>max` 明确「拒绝不截断」；锚点硬前置（`nodeId` + `startSequence==last_confirmed_seq`）已写入 |
| M5 尾序号不可恢复 | **闭合** | `CheckCommandPermitReply.lastConfirmedSequence=2` + 「核心值为权威、本地落盘仅优化」+ `ADOPTED_FROM_CORE` / `SEQUENCE_STATE_CONFLICT`，与现有 permit 事务（[device.go:169-335](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/core/device.go#L169-L335)）可共存 |
| M6 planned/confirmed | **闭合** | 新增 `rcs_core.order_sequence_state`，`REJECTED_BEFORE_SEND` 不推进、`RESULT_UNKNOWN` 阻塞续单，消除了上一轮「先落库已发出」的死锁路径。补一条：终态证据另有 `ReportControlEvent` 异步写入，需明确「首次终态证据推进一次」的幂等口径 |
| M7 错误码映射 | **闭合** | §5 改为 400/409/429/501/503/422（422 仅校验报告），与 [writeErr](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/api/admin.go#L439-L453) 现状一致；`Unimplemented`/`ResourceExhausted` 两个新分支确实是旧路由不会产生的状态，不影响既有断言 |
| M8 文件归属 | **闭合** | §4.3 已拆为「`core.proto` 服务 / `device.proto` 消息」，§8.2 已把 `admin.go:251` 更正为 api 写入口，§12 计数改为 8 |
| M9 三份文档同步 | **未闭合** | `git status` 干净、三份文档 mtime 与字节数同上一轮（21 663 / 31 215 / 15 525）；新字段名命中数**全为 0**；[18 §3 第 38 行](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/18地图编辑器设计.md#L38)仍写「通过发布包引用地图和流程」。§13.1 声称「本轮同步」与实际不符 → N6 |

---

## 二、剩余必改项

### N1（阻断）A2 与 `FetchReleaseArtifact` 授权模型冲突，并会让部署第 1 步拒绝全部激活

证据链：

- 现有 `FetchReleaseArtifact` 要求 `expectedSha256` **且** 校验 `artifactReadGrant`，该 grant 用 `grantSecret` 签名并绑定 `(siteId, deviceId, releaseId, artifactId, sha)`（[release.go:328-337](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/release.go#L328-L337)）。
- 同时它还要求调用方 peer 身份等于 `deviceId`（[release.go:318-323](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/release.go#L318-L323)）。核心不是设备，`deviceId` 为空或为自身服务名都过不了这两关。
- grant 的签发方设计上就是核心，且面向车端备图（08 §5 第 2 步原文）。于是 A2 变成「核心必须先给自己签一张绑定设备主体的读取凭证」的循环。

后果不止于「A2 写不出来」：按 §8.6，第 1 步只升 `rcs-core`，此时 `rcs-map` 仍是旧版、**不会送 field 7**；新核心按 A1 落到 A2，A2 失败按 A4 判 `REJECTED` + `MANIFEST_FETCH_FAILED`。也就是说「core 先行」这一部署门禁在自身窗口内会让**所有发布激活被拒**（包括 v1 回退）。这与「门禁覆盖旧核心窗口」的目标直接相反。

要求（三选一，建议 a+c）：

- a) 把 `formatVersion` 空值语义改为「按 `v1` 处理并记 `Issue`（`MANIFEST_FORMAT_ASSUMED_V1`）」，A2 降级为可选增强，不再作为拒绝条件；
- b) 若确实要保留 A2，必须在契约里显式追加 `FetchReleaseArtifact` 的授权改造（允许同站点 `rcs-core` 服务主体读取清单制品，或为清单单独开一条不走设备 grant 的路径），并把它列入 §12 变更清单与 D 任务；
- c) 把「`rcs-map` 每次 `ActivateRelease` 必须填 field 7」写成硬性要求（当前唯一调用点 [release.go:284](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/release.go#L284) 可控），使 A1 成为主路径。

另需补一句：**核心不可单独回滚**到不支持 `formatVersion` 判定的版本，否则 v2 门禁完全失效（U1 目前只写「能力探测待定」，没有回滚约束）。

### N2（阻断）R14「旧 api + 新 map fail-closed」的结论不成立，且该窗口就在部署第 3 步

R14 表格第 3 行写「旧 `rcs-api` + 新 `rcs-map`：旧 api 严格解析新字段→400/500 fail-closed」。实际路径不是这样：

- 旧 api 的读路径拿的是**类型化** `DraftDocument`（[admin.go:214-225](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/api/admin.go#L214-L225)），它不做 JSON 解析；新字段被 gRPC 层收进 unknown fields，`writeJSON`/protojson 序列化时被**静默丢弃**，返回 200。
- 旧 api 的写路径也不送 `writerSchemaVersion`（field 8 在旧代码里不存在），新 map 收到空值按 `v1` 处理并放行；而 `MapDocument.schemaVersion` 已在旧 api 的读响应里被丢弃，所以回写时该字段为空——**v2 文档被静默降级成 v1，新字段全部丢失**。
- 该组合不是假想：§8.6 第 3 步（map 已升、api 未升）就是这个状态，窗口内任意一次「打开草稿→保存」即触发。

要求：在 `rcs-map` 侧加**降级检测**——当草稿中已存在 `schemaVersion=v2`（或含新字段）的文档，而本次写入方声明 `""/v1` 时，返回 409 `DOCUMENT_SCHEMA_TOO_NEW`；并在 §8.6 第 3 步同时写明「map 升完到 api 升完之间冻结草稿编辑」作为兜底。二者至少落地一条。

（`rcs-api` 读侧在处理响应时对 `ProtoReflect().GetUnknown()` 非空直接 409，是新 api 才有的能力，救不了旧 api，不能作为处置。）

### N3（必改）A4 引用了不存在的状态 `ACTIVATING`

`ReleaseView.State` 只有 `STATE_UNSPECIFIED / PENDING / VALIDATING / WAITING_DRAIN / ACTIVE / REJECTED / SUPERSEDED`（[release.proto:227-242](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/proto/rcs/v1/release.proto#L227-L242)），核心侧常量同样没有 `activating`。A4「保持 `ACTIVATING`」无处落。要么改成 `VALIDATING`/`PENDING`，要么在契约里显式追加 `ACTIVATING = 7`（追加合法，但必须写进 §6.3 与 proto 块，不能只在散文里出现）。

### N4（必改）READ_ONLY 的判定次序与发布门禁未定义

两处必须补死：

1. **判定次序不可单次完成。** 「读取侧仅在版本过新时用 `DiscardUnknown=true`」在实现上无法先验判断「是否过新」：`DiscardUnknown` 会清空 unknown fields，丢弃后就没法再检测。实际只能是「严格解析失败 → 二次带 `DiscardUnknown` 解析 → 成功则标 `READ_ONLY`，仍失败则 `DOCUMENT_CORRUPTED`」。若实现成「始终 DiscardUnknown」，结构性损坏会被误判成 CURRENT 并静默吞字段。契约应把这两段式写清楚。
2. **READ_ONLY 文档能否发布未定义。** `ValidateDraft`/`FreezeRelease` 会遍历全部文档（[service.go:172-180](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/service.go#L172-L180)、[release.go:47-57](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/release.go#L47-L57)）。含 READ_ONLY 文档的草稿是否允许 `RequestRelease`？当前规则下「能读不能写」但没说「不能发」，会出现「发布出去的正是自己读不全的文档」。

### N5（必改）`UpdateDraftDocumentRequest.writerSchemaVersion=8` 没有 proto 声明块

该字段只出现在 §6.1 第 843 行与 R14 散文里，§3.7（标题正是「文档 schema 版本与激活请求」）的代码块只声明了 `DraftDocument`/`DraftView`/`ActivateReleaseRequest`。契约自称「可直接照改」，漏声明意味着这条最关键的老接口（编辑器主保存路径 `PUT /map-drafts/{draftId}/documents/{documentId}`）的改造点只能靠表格推断。要求补进 §3.7 的代码块并注明 6/7 是既有 oneof、8 在其后。

### N6（必改）M9 未执行：08/18/19 仍是原文

实测：三份文档 mtime 与字节数同上一轮，`formatVersion`/`supportedSchemaVersion`/`writerSchemaVersion`/`lastConfirmedSequence`/`startSequence`/`releasedThroughSequence`/`typedOrderFeatures` 命中数**全部为 0**；[18 §3](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/18地图编辑器设计.md#L38)「通过发布包引用地图和流程」与 R10「不引用 workflow」仍然对立。§13.1 把 M9 记为「采纳/本轮同步」与实际不符，属**记录失真**，比单纯没做完更需要纠正——否则下一轮无法用 §13 判断进度。

---

## 三、逐项回答本轮六个问题

### 1. M1 的 A1–A5 与部署门禁能否覆盖「旧核心无法拒 v2」的窗口

**不能完整覆盖。**

- 正向窗口成立：`core`(1) → `map`(2)，v2 只可能由新 map 产生，那时核心已具备 A1。✅
- 反向不成立：核心单独回滚到不支持 `formatVersion` 的版本后，旧核心对 field 7 无感、也不读清单，v2 直接被放行；契约只写「待定能力探测」，没有禁止该回滚。❌
- **更严重的是 core-first 自伤**：第 1 步窗口内旧 map 不送 field 7，新核心走 A2，而 A2 因 grant/身份模型不可用（N1），激活会被判 `MANIFEST_FETCH_FAILED`。门禁为了防「v2 被误放行」，先把「v1 正常发布」堵死了。❌
- 保护强度完全取决于 A1 是否总被填值。目前「空=读清单判定」使 A1 变成可选，建议改为「map 必须填，空仅用于兼容旧 map，且空值按 v1 放行 + Issue」。

### 2. M2 的写入拒绝与读侧容错边界是否自洽；409 是否与现有错误码冲突

- **写入拒绝自洽**：proto3 保留 unknown fields，旧 map 能在 `ProtoReflect().GetUnknown()` 上检出并 409，这条真的能拦住上一轮发现的最危险路径（200 静默丢字段）。✅
- **读侧容错不自洽**：见 N4 的两段式问题；另外「旧 map 读新文档→500」与「版本不兼容」仍靠状态码区分度不足，`DOCUMENT_CORRUPTED` 只有新版才会返回。⚠️
- **409 与现有错误码不冲突**：`writeErr` 现已把 `FailedPrecondition`、`AlreadyExists`、`Aborted` 都映射到 409（[admin.go:445-446](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/api/admin.go#L445-L446)），新增 `VERSION_CONFLICT/DOCUMENT_UNKNOWN_FIELDS/DOCUMENT_SCHEMA_TOO_NEW/IMPORT_EXPIRED` 复用同码，既有 409 断言不受影响。✅
- 语义上唯一别扭处：`DOCUMENT_UNKNOWN_FIELDS` 本质是请求格式问题，却用 409（状态冲突）表达。这是「不改全局映射」的合理代价，可接受，建议在 §5 注一句理由。✅/⚠️

### 3. M3 的节点序号限定、奇数拒绝、边 released 公式是否和现有 horizon 生成逻辑对得上

**对得上，逐组合验算通过。**

现有实现（[adapter.go:455-489](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/vda5050/adapter.go#L455-L489)）在 `startSequence = prev.tailSeq` 时给出 `node i = start+2i`、`edge i = start+2i+1`，与 R1 公式同构；`tailSeq = start+2(n-1)` 恰为 R2 的 `maxSeq`。

| 场景 | k | 契约结论 | 验算 |
| --- | --- | --- | --- |
| 基础单 `R=0` | 0 | 仅 `nodes[0]`，无边 | `i<=0` → node0；`i+1<=0` → 无边 ✅ |
| 基础单 `0<R<max` | 1..n-2 | `nodes[0..k]`、`edges[0..k-1]` | 已释放边终点为已释放节点，`edge[k]` 终点未释放 ✅ |
| 基础单 `R=max` | n-1 | 全部 | `i<=n-1`、`i<=n-2` 全命中 ✅ |
| 续单 `R=start` | 0 | 锚点 false，无新节点、无边 | `1<=i<=0` 空；`i+1<=0` 空 ✅ |
| 续单 `start<R<max` | 1..n-2 | 锚点 false，`nodes[1..k]`、`edges[0..k-1]` | `edge[0]` 起点为已通过的锚点，属正常续单形态 ✅ |
| 续单 `R=max` | n-1 | 锚点 false，其余全释放 | ✅ |

奇数拒绝、`R>max` 拒绝不截断，方向正确，且比「向下取整」更安全（消除同一输入两种解释）。与现有「边恒 `Released:true`」的改造已列入 R2 实现注意与 D11 验收，明确了这是**行为变更**而非纯追加。✅

唯一剩余空洞：`startSequence` 未设而 `releasedThroughSequence` 已设的组合未定义（R1 说前者缺省走旧推导、R2 说后者缺省走旧行为，两者交叉没有规则）。建议直接规定「设 R 必设 startSequence，否则 `INVALID_ARGUMENT`」。

### 4. M4 四类边界表的组合是否完整、有无自相矛盾

**完整且无自相矛盾。** 四类边界（低于下界 / 非节点序号 / 高于上界 / 区间内）互斥且穷尽整数域；区间内 6 个组合覆盖两类订单 × 三种位置；`R=start` 在基础单释放 `nodes[0]`、在续单不释放任何元素，两者差异由「锚点恒 false」解释清楚，上一轮「只带锚点，不释放新元素」的歧义已删除。✅

一处测试矩阵瑕疵（建议）：§8.4 的六点 `{start-1, start, start+1, start+2, max, max+2}` 在 `n=2` 时退化（`start+2 == max`），只有 `n>=3` 才真正覆盖「区间内」；用例需固定 `n>=3`，否则 `start+2` 与 `max` 两条断言重复、`0<R<max` 分支实际未被测到。

### 5. §14 的 U1–U7 是否确实不阻断本轮

| 编号 | 判断 | 说明 |
| --- | --- | --- |
| U1 旧核心无法拒 v2 | **不成立，阻断** | 不只「待定能力探测」：A2 不可用会让 core-first 窗口拒绝全部激活（N1），且缺回滚禁令 |
| U2 permit 的 mTLS 放行 | 不阻断（部署项） | 但必须在运维手册写死：第 4 步前先放通 `rcs-vda5050` 服务身份，否则 fail-closed 会让全站车停摆 |
| U3 `order_sequence_state` 清理 | 不阻断 | 建议同时给出「订单归档即删行」或 TTL，防止长期增长 |
| U4 400 vs 422 | 不阻断 | 已按现有实现收敛，口径正确 |
| U5 布局原报文留存 | 不阻断 | `sourceRef` 可在重传时携带，预览不依赖历史报文 |
| U6 `typedOrderFeatures` 取值集 | 不阻断 | 作为提示位，未知值忽略即可 |
| U7 v2 字段清单 | 不阻断 | 但 v2 的判定会直接影响 N2 的降级检测，建议至少先冻结「v2 = 出现 `schemaVersion=13` 或任一 6–15 号新字段」这一可机械判定的定义 |

### 6. 08/18/19 同步后是否还有字段名或语义冲突

**同步未发生，因此冲突仍在**（N6）。现状：

- 08：§5 第 2 步原文已描述「核心随后调用 `FetchReleaseArtifact` 读取清单」，与 A2 方向一致 ✅，但**没有任何授权细节**，正是 N1 的伏笔；§4 的 permit 比对集、§8 的新错误映射均未落字段名。
- 18：§3 仍写「场景…引用地图和流程」，与 R10/§11 直接冲突 ❌；§3 未出现 `schemaVersion`/`supportedSchemaVersion`，与 M2 的写入门禁无法对应。
- 19：§3 第 2 条语义与 R1/R2 一致（「初始节点从 0 开始」「从上一已释放末节点及其原序号拼接」）✅，但 `startSequence`/`releasedThroughSequence`/边界表/permit 时序均未同步。

结论：三份文档目前仍只能作为「语义参考」，不能作为实现依据；§9 的提交门槛写法正确，但门槛尚未被执行。

---

## 四、建议项

- **S-a** `ReleaseManifest.versions` 「v2 时各项非空」可能过严：`VersionSet` 含 `workflowRevision`/`policyRevision`，未启用流程或策略的站点会因此被判 `MANIFEST_VERSIONS_MISSING` 而无法激活。建议改为「`releaseId`/`mapRevision`/`domainRevision`/`deviceProfileRevision` 必填，其余可为空」。
- **S-b** R1 的「终态证据推进 confirmed」只写了 `QueryExecution` 一条路径，但 `ReportControlEvent.execution` 才是主路径（[device.go:494-553](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/core/device.go#L494-L553)）。建议明确「首个终态证据（无论来源）推进一次，幂等」。
- **S-c** `rcs_core.order_sequence_state` 标注为「D08 迁移」易与 map 域的 `migrations/map/0004` 混淆，建议写明实际文件路径（`migrations/core/0015+`）。同理 R5 的候选表。
- **S-d** §8.6 第 3 步的窗口风险（N2）建议同时给出运维口径：「map 升完到 api 升完之间，编辑器只读或停写」。
- **S-e** `DraftView.supportedSchemaVersion` 为空即 v1 的判定，对「旧 map 且草稿内已有 v2 文档」这种不可能状态无需处理，但建议在 R14 表格里注一句「旧 map 不存在 v2 文档」的前提，避免读者以为可以混存。
- **S-f** A1 的支持集写 `{"", "v1", "v2"}`，其中 `""` 与「空=v1」重复表达，建议直接写 `{"", "v1", "v2"}` 并注明 `""` 等价 `v1` 仅为兼容未声明，不作为独立版本号向下游传递。

---

## 五、验证方式与遗留风险

本轮只做静态核对：逐条比对 v2 修订稿与 4 份 proto、3 份设计文档、`internal/{core,maps,vda5050,api}` 关键路径、`migrations/{core,map}`、`tests/contract`；未构建、未跑测试（评审不产出代码）。

建议按序验证闭环，前两条是 N1/N2 的出口：

1. **N1**：模拟第 1 步窗口（新核心 + 旧 map，请求不带 field 7）→ 发布 v1 必须成功，且记 `MANIFEST_FORMAT_ASSUMED_V1`；
2. **N2**：草稿内已有 v2 文档，用旧 api 读→改→写 → 必须 409，不得 200 且字段减少；
3. **N3**：`formatVersion=v99` → `REJECTED` + `UNSUPPORTED_MANIFEST_FORMAT`，状态必须是既有枚举值；
4. **M3/M4**：`n>=3` 下六点边界 × 基础/续单，断言 `released` 位串与 `edges[i].released=(i+1<=k)` 完全一致；
5. **M5/M6**：适配器重启后续单 → 一次接管 `ADOPTED_FROM_CORE`；`RESULT_UNKNOWN` 期间禁止生成下一续单。

遗留风险（不影响本轮结论，需实现阶段认领）：

- 核心订单生产端（R1/R2/R3 的写入方）整体是新代码，`internal/vda5050` 既有订单校验需要按新公式改造并保留 legacy 分支；
- 适配器→核心 permit 是新增依赖方向，mTLS 放行与 fail-closed 会把「配置错误」放大成「全站停摆」，必须进部署检查单；
- 三份文档未同步前，D08/D11/D16/D19 并行开发会各自按不同口径实现，这是当前最大的过程风险。
