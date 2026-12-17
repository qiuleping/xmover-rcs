# rcs.v1 契约变更最终稿（v3）第三轮复核报告

- 评审对象：`/trae/shared/agv2_54f7e628fa413e952e380e3ee8bfe86839dd8d36/contract/rcs.v1契约变更最终稿.md`
- 完整性校验：SHA-256 = `26ea1c31e011805ec2f1abe070d51d953f78af4eb2fd3677c3a31bd271e9698d`，1271 行 / 67 939 B，与送审值一致
- 仓库状态：HEAD `87b5b9f`；`git diff --stat 17295ad HEAD -- rcs-architecture` **输出为空**（详见 P1）
- 评审性质：只读。未改 proto、未生成、未提交。

## 结论

**有条件通过**

N1、N2、N3、N5 的技术方案已实质闭合，字段编号与 RPC 追加仍保持线兼容。剩余 4 项必改（P1–P4），其中 **P1 是上一轮 M9/N6 的重复未闭合，且本轮 §13 把它记为「已执行」，记录与实际不符**；P2 是 S-b 修复引入的规则自相矛盾，会直接决定续单序号，属实现级阻断。

---

## 一、N1–N6 复核结果

| 编号 | 状态 | 结论 |
| --- | --- | --- |
| N1 core-first 自伤 | **已闭合** | A1 改为「空值按 v1 放行 + `MANIFEST_FORMAT_ASSUMED_V1`，不读清单」（§A1），旧 map 不送 field 7 时激活不再被拒；v2 只能由新 map 产生，而新 map 必过 A6 探测，故「旧核心 + v2」在正常链路不可达。A2 降为默认关闭的可选增强，不再依赖设备 grant → 上一轮的循环依赖消失。遗留：R13 仍有一句旧文字（P3） |
| N2 旧 api + 新 map | **已闭合（有粒度瑕疵）** | 降级检测（§R14-3）+ §8.6 第 3 步编辑冻结双保险；§8.1/§8.2 已如实写明「旧 api 读响应静默丢弃 → v2 降级 v1」。两段式读取（§R14 第 4 条）可区分「仅未知字段」与「结构/类型损坏」，但存在一类误判（见建议 S-1） |
| N3 `ACTIVATING` 不存在 | **已闭合** | A4 改用既有 `VALIDATING`；§8.6 第 1 步同步；未新增枚举 |
| N4 READ_ONLY / n≥3 | **已闭合** | `ValidateDraft` 阻断 + `RequestRelease`/`FreezeRelease` 拒发（§R14 发布门禁）；§8.4 固定 `n>=3` 并单列 `n=2` 退化用例 |
| N5 `GetActivationCapabilities` | **已闭合（实现层有 3 处缺口）** | 编译不受影响（证据见 §二.4）；旧核心 `UNIMPLEMENTED` 分支成立；但「探测失败」的判定过宽（P4） |
| N6 三份文档同步 | **未闭合** | 见 P1，与 §13.1/§13.3 的「已执行」记载矛盾 |

---

## 二、逐项回答本轮六个问题

### 1. N1：A1 兜底是否覆盖 core-first 双向窗口；A2 服务主体授权是否可执行

**A1 兜底：覆盖。**

- 正向（先升核心）：旧 map 不送 field 7 → 新核心按 v1 放行并记 `MANIFEST_FORMAT_ASSUMED_V1` → v1 发布不受影响。上一轮「core-first 窗口拒绝全部激活」已消除。
- 反向（先 writ v2 再升核心）不可能：写 v2 前置 A6 探测，旧核心无该方法 → `UNIMPLEMENTED` → map 只写 v1。这道门是真正的闭环，比上一轮依赖部署纪律可靠。
- 核心单独回滚：A6 改为**禁令 + 前置检查**（当前激活须为 v1 且无 v2 制品），技术不可强制但作为运维红线可接受。

**A2 服务主体授权：仍不可执行，但因默认关闭而不阻断。**

- 契约只写「复用 `FetchReleaseArtifact` 的授权改造，不使用设备 `artifactReadGrant`」，但没有给出可执行的落点：现有实现强制要求 32 字节 `expectedSha256` **且** `validateReadGrant`（绑定 `deviceId`），同时要求 peer 身份等于 `deviceId`（[release.go:318-337](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/release.go#L318-L337)）。服务主体读取需要改 `rcs-map` 的授权分支，属**既有方法的行为变更**，§12 未列、§8.3 未列。
- 结论：A2 默认关闭 + 「若未来默认开启，授权改造须列入 D09 并先于开通」的写法可以接受，但应把它从「可选增强」明确降级为「未设计功能」，避免实现者按 A2 去调一个必然失败的接口。

### 2. N2：两段式读取能否区分「版本过新」与「真损坏」；409 降级检测是否覆盖旧 api 回写

**两段式：能区分，但边界要写清楚。**

- 严格解析失败 → 二次 `DiscardUnknown` 成功 ⇒ 差异只可能来自「未知字段」，判 `READ_ONLY` 正确；
- 两次都失败 ⇒ 结构截断、类型错误、语法错误，判 `DOCUMENT_CORRUPTED` 正确；
- **一类误判**：未来版本若给**既有字段**新增枚举名（如 `NodePurpose` 追加取值），`protojson` 对未知枚举名报错且 `DiscardUnknown` 不生效 → 会被判成 `CORRUPTED` 而非 `READ_ONLY`。本轮的 v2 只新增字段、不新增既有枚举取值，因此不影响本次交付，但 READ_ONLY 机制被描述为通用前向兼容手段，应注明该限制（S-1）。
- 另：§R14 写「若文档声明版本高于服务端支持集则 `READ_ONLY`」——这是**第二条判定路径**（解析成功但声明版本更高），与二次解析路径并存时，两条路径谁先判需要一句话定序，否则同一文档可能出现两种结论（S-2）。

**409 降级检测：覆盖回写路径，但有粒度与遗漏。**

- 覆盖成立的关键：检测用的是**写入前的库内状态**（草稿已有 v2 文档）+ **写入方声明**（旧 api 不送 field 8 → 空 = v1）→ 409。旧 api「读→改→写」必然命中，这是本轮最实质的修复。
- 粒度问题：规则是**草稿级**。窗口内旧 api 若只写一个从未有过 v2 内容的普通文档，也会被 409 误拒（S-3）。
- 遗漏：`removeDocumentId` 删除路径未定义（窗口内是否允许删 v2 文档）。
- 成本：每次写入都要解析草稿内全部文档以判断「是否存在 v2」，大草稿会放大写延迟，建议缓存每草稿的 maxSchemaVersion（S-4）。

### 3. N3：`RELEASE_BOUNDARY_REQUIRES_START` 与既有错误码体系是否冲突

**不冲突。**

- 它是 `ErrorDetail.reason` / `Issue.code` 层的业务码，载体仍是 `INVALID_ARGUMENT`，与既有 `REVISION_CONFLICT`、`STALE_SESSION`、`EVIDENCE_MISMATCH` 同一形式（UPPER_SNAKE + `消息前缀: 说明`）。
- §5 第 1 行已把 `RELEASE_BOUNDARY_*` 归入 400，与 [writeErr](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/api/admin.go#L439-L453) 的 `InvalidArgument→400` 一致，不引入新的 gRPC 状态，也不影响既有 409/422 断言。
- 唯一需要补的是一句「产生方」：R2 的三个/四个边界码究竟由适配器（`RobotAdapter.SendCommand`，零发布）产生，还是核心/`rcs-api` 也各校验一次。目前 R1 写「适配器校验三值一致」，§5 又给了 HTTP 400 映射，两个口径没说清时会有人把校验只做在适配器里，导致 400 成为死文档（S-5）。

### 4. N5：新增 RPC 是否破坏现有实现编译；旧核心 `UNIMPLEMENTED` 是否成立

**不破坏编译，`UNIMPLEMENTED` 成立。**

- `core.Service` 已内嵌 `rcsv1.UnimplementedReleaseActivationServer`（[service.go:21](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/core/service.go#L19-L23)），追加方法不会让现有实现编译失败。
- 全仓 `RegisterReleaseActivationServer` 共 4 处（`cmd/rcs-core` 与 3 个集成测试），注册的都是同一个 `core.Service`，没有第二份手写实现，因此不存在「测试 fake 缺方法」的编译破坏。
- 旧核心（生成代码里没有该方法）对被调用方返回 `UNIMPLEMENTED` 是 gRPC 默认行为，A6 的分支成立；且 `GetActivationCapabilitiesRequest` 只带 `context`，现有 `ActivateRelease` 链路并未强制 `dispatchEpoch`（该字段只用于派发/提交，见 [commit.go:241](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/core/commit.go#L241)），探测不会被额外校验挡住。
- **三处缺口**：
  - `cmd/rcs-map/main.go` 在未配置核心地址时 `core` 为 nil，A6 未规定 nil 时的行为（应为 `CORE_CAPABILITY_UNKNOWN`，不得 panic 也不得默认写 v1）；
  - 只把「UNIMPLEMENTED → 写 v1」写死了，`UNAVAILABLE`/`DEADLINE_EXCEEDED` 未定义。若把超时也当「旧核心」处理，会在核心抖动时**静默降级格式**，与刚修好的 N2 是同一类问题 → P4；
  - §8.3 生成代码清单仍只列 `release/device/common`，**漏了 `core.pb.go`（2 个新消息）与 `core_grpc.pb.go`（1 个新方法 + 方法名常量）**；§8.4 的 `TestServiceMethodNames` 补断言也只写了 7 个 `MapRelease` 方法，未含 `/rcs.v1.ReleaseActivation/GetActivationCapabilities`。

### 5. 08/18/19 的 diff 是否真的消除了冲突

**没有。三份文档与基线 `17295ad` 逐字节相同。**

实测（本工作区）：

```text
$ git diff --stat 17295ad HEAD -- rcs-architecture
（无输出）
$ ls -l rcs-architecture/{08,18,19}*.md
21663 / 31215 / 15525   ← 与第一轮完全相同
$ grep -c "formatVersion|supportedSchemaVersion|startSequence|GetActivationCapabilities" 各文档
全部 0
```

且 [18 §3 第 38 行](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/18地图编辑器设计.md#L38) 仍然写着「通过发布包引用地图和流程」，与 R10「不引用 workflow」继续对立；§10 评审要点第 1177 行「18 §3 已删除『场景引用流程』」这一勾选项无法打勾。

§13.1 记为「**已执行** …… 证据：交付回复中的 `git diff --stat` 与关键行 diff」，§13.3 同样写「三份文档实际修改，diff 见交付回复」。两种可能：改动发生在另一个沙箱/副本、从未落到本工作区；或记录有误。无论哪种，**当前交付物的契约集内部仍不自洽** → P1。

### 6. U3–U6 是否确实不阻断

| 编号 | 判断 | 说明 |
| --- | --- | --- |
| U3 `order_sequence_state` 清理 | 不阻断 | 但按 `(siteId, deviceId, robotOrderKey)` 建行且无回收，长期是无限增长；建议契约至少写「订单终态归档后可删行」，不要全推给 D08 |
| U4 400 vs 422 | 不阻断 | 与现有 `writeErr` 一致，口径已收敛 |
| U5 布局原报文留存 | 不阻断 | `sourceRef` 可随重传携带，预览不依赖历史报文 |
| U6 `typedOrderFeatures` 取值 | 不阻断 | 提示位，未知值忽略即可；但需注意核心若按未冻结的字符串做门禁，会静默禁用特性，建议核心只做「有该串才发、没有就不发」的保守判定（S-6） |

§14 现把 U1/U2/U7 标为已闭合，核对属实（U1 由 A6 闭环、U2 已进 §8.6 部署检查单、U7 已给机械判定）。

---

## 三、剩余必改项

### P1（阻断）08/18/19 仍未修改，且 §13 记载为「已执行」

要求：

1. 把本轮声称的三处文档改动真正落到本仓库（08 §4/§5/§8、18 §3/§5、19 §3），并用 `git diff --stat 17295ad -- rcs-architecture` 给出非空输出作为验收证据；
2. 修正 §13.1 M9 行与 §13.3 N6 行的结论：在文档实际落地前，不得写「已执行」；若改动在别的副本，请指明路径，否则视为未完成。

理由：契约集是 proto + 三份设计文档的组合交付物。文档未同步时，18 §3 与 R10 直接冲突，D08/D11/D16/D19 四个并行任务会按两套口径实现；而「记录已执行」会让下一轮复核失去可信基准。这是连续第三轮未闭合同一项。

### P2（阻断）R1 中 `last_confirmed_seq` 的推进条件自相矛盾

证据（同一节、相邻两条）：

- §R1 第 3 条：「`last_confirmed_seq` 只在收到适配器 `ATTEMPTED` 回执后推进」；
- §R1 第 6 条（S-b 修复引入）：「confirmed 以**首个终态证据**推进：`QueryExecution` 或 `ReportControlEvent.execution` 任一先到即推进一次」。

两者语义完全不同：`ATTEMPTED` 是「车端已收到并受理」，终态证据是「订单执行结束」。而 R2 又硬性要求续单 `startSequence == last_confirmed_seq`，适配器还会与之比对。若按第 6 条实现，续单准备时 confirmed 仍是上一单的旧值或未推进 → `CONTINUATION_ANCHOR_MISMATCH` / `SEQUENCE_STATE_CONFLICT` → **所有多段订单在第二次更新时停摆**。

要求：把第 6 条限定到 `RESULT_UNKNOWN` 分支（即「`ATTEMPTED` 是正常推进条件；仅在拿到 `RESULT_UNKNOWN` 时，才由首个终态证据补推进或回退」），并明确「终态证据只影响 UNKNOWN 的补账，不改变正常路径的推进时机」。

### P3（必改）R13 保留了与 A1/A2 冲突的旧表述

§R13 第 2 条仍写「校验入口按 A1：优先 `ActivateReleaseRequest.formatVersion=7`，**缺省时按 A2 读取清单本体**」，而紧邻的第 3 条写「请求缺该字段时按 v1 放行并记 Issue（A1），**不依赖清单读取**」，A2 本身也是「默认关闭」。同一节内三处口径不一致，实现者无法判断空值时到底读不读清单。

要求：第 2 条改为「缺省时按 A1 以 v1 放行；仅当 A2 显式开启时才读取清单本体」，并注明 A2 开启是站点配置项。

### P4（必改）A6 的「探测失败」分支过宽，会把核心不可用误判成「旧核心」而静默降级

现状只规定「旧核心无此方法 → `UNIMPLEMENTED` → 只写 v1」。未规定：

- `s.core == nil`（map 未配核心地址，[main.go:87-95](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/cmd/rcs-map/main.go#L87-L95)）时的行为；
- `UNAVAILABLE` / `DEADLINE_EXCEEDED` / `PERMISSION_DENIED` 时的行为。

若统一按「拿不到 v2 就当旧核心、写 v1」实现，核心短暂不可达期间冻结出的 v2 内容会被降级成 v1（与 N2 刚修复的静默降级同类，只是方向相反）。要求：**只有明确 `UNIMPLEMENTED` 才降级写 v1；其余错误一律拒绝冻结（`CORE_CAPABILITY_UNKNOWN` / `DEPENDENCY_UNAVAILABLE`），nil 客户端同理**。

同时补齐两处清单：§8.3 增加 `core.pb.go`、`core_grpc.pb.go` 的变更；§8.4 的 `TestServiceMethodNames` 补 `/rcs.v1.ReleaseActivation/GetActivationCapabilities`。

---

## 四、建议项

- **S-1** 在 READ_ONLY 判定处注明限制：两段式只能识别「未知字段」型前向兼容；未来版本若给**既有字段**新增枚举名，会被判成 `DOCUMENT_CORRUPTED`（`protojson` 对未知枚举名报错且不受 `DiscardUnknown` 影响）。
- **S-2** 明确 READ_ONLY 的两条判定路径的先后：`schemaVersion` 声明高于支持集（解析成功路径）优先于「二次解析成功（未知字段路径）」，避免同一文档两种结论。
- **S-3** 降级检测建议从草稿级细化到「目标文档级」：只有当本次 `putDocument` 的目标文档在库内为 v2、或其 `schemaVersion` 丢失时才 409，减少窗口内对无关 v1 文档的误拒。
- **S-4** 用每草稿的 `maxSchemaVersion` 缓存替代「每次写入全量解析」，避免大草稿写放大；批量 `ApplyDraftChanges` 尤其需要。
- **S-5** 明确 `RELEASE_BOUNDARY_*` 的产生方（适配器 / 核心 / `rcs-api`），否则 §5 的 400 映射没有落点。
- **S-6** `typedOrderFeatures` 的消费方式建议写成「白名单缺失即不发该特性，未知取值忽略」，防止核心按未冻结串做硬门禁造成特性静默关闭。
- **S-7** `ActivationCapabilities.maxDocumentSchemaVersion` 的语义与权威源冲突：文档 schema 由 `rcs-map` 掌握（`DraftView.supportedSchemaVersion`），核心不解析文档。建议删除该字段，或注明它仅用于 D09 对制品的前置判断、不能替代 map 的 `supportedSchemaVersion`。
- **S-8** `CORE_ROLLBACK_UNSUPPORTED` 目前没有任何 RPC 会返回它（回滚是运维动作），却在 §5 的 409 表里列为业务码。建议改为纯运维检查单条目，或指明由哪个接口在什么条件下返回，避免出现无法触发的错误码。
- **S-9** R2 的两个组合规则不对称（设 R 未设 start → 拒绝；设 start 未设 R → 静默全释放）。建议补一句说明后者是有意的旧行为兼容，否则实现者会以为是漏写。
- **S-10** §6.2 的「新增消息字段区间」表把 `core.proto` 的两个消息混进了 release.proto 的清单，建议单列小节或在备注列标出所属文件。

---

## 五、验证方式与遗留风险

本轮为静态核对：逐条比对 v3 文本与 4 份 proto、3 份设计文档、`internal/{core,maps,vda5050,api}`、`cmd/rcs-map`、`migrations/{core,map}`、`tests/{contract,integration}`；用 `git diff 17295ad HEAD` 核文档同步；未构建、未跑测试。

建议按序验证，前两条是 P1/P2 的出口：

1. `git diff --stat 17295ad -- rcs-architecture` 必须非空，且 18 §3 不再出现「引用…流程」；
2. 模拟「正常路径」推进：首单 `ATTEMPTED` 后 `last_confirmed_seq` 应已推进，续单 `startSequence` 与之相等；`RESULT_UNKNOWN` 时不动、待终态证据补账；
3. 第 1 步窗口（新核心 + 旧 map，field 7 为空）→ v1 发布成功且带 `MANIFEST_FORMAT_ASSUMED_V1`；
4. 新 map + 旧 api：读→改→写 → 409，且库内文档字段数不减少；
5. 能力探测：`UNIMPLEMENTED` → 只写 v1；`UNAVAILABLE` → 拒绝冻结，不得降级。

遗留风险：

- 字段编号与 RPC 追加已连续三轮保持稳定，可直接照改；真正的风险集中在**跨服务行为约定**（探测失败语义、两段式读、降级检测粒度），这些不在 proto 里，容易在实现时被简化成「默认放行」；
- 核心订单生产端、适配器 permit 客户端、map 侧降级检测都是新代码，且都要与既有 `internal/vda5050`、`internal/core/worker.go` 的既有路径共存，回归面大于字段改造本身；
- 文档未同步前，18 §3 与 R10 的冲突会持续误导 D08/D11/D16/D19 的实现分工。
