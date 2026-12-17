# rcs.v1 契约变更最终稿（v4）第四轮复核报告

- 评审对象：`/trae/shared/agv2_54f7e628fa413e952e380e3ee8bfe86839dd8d36/contract/rcs.v1契约变更最终稿.md`
- 完整性校验：SHA-256 = `3e342bb29d3711976ebd3b7372d4afc1a8c79c18f0835c36546cdfc3fee5b959`，1292 行 / 71 003 B，与送审值一致
- P1 证据：`docs-sync.patch`（SHA `052b760e…30ecf`）+ `docs/{08,18,19}`（SHA `0ee2b89f…`、`bcf3d87e…`、`1ab12f3e…`），三段前缀均与送审值一致
- 评审基线：本工作区 `17295ad` 的归档副本（未使用对方 HEAD，避免提交差异干扰）
- 评审性质：只读。未改 proto、未生成、未提交。

## 结论

**有条件通过（仅剩 1 条文本必改）**

P1 证据独立验证通过，P2、P4 闭合，P3 的 A2 声明部分闭合。剩余 E1 是 R13 中一句未随 A1/A2 改写的旧表述（纯文本、无线上影响），改掉一行即可转「通过」，无需重新评审编号或方案。E2、E3 为建议级。

---

## 一、P1 证据验证（独立复现）

在 `17295ad` 的干净归档副本上执行，未触碰本工作区：

```text
$ git archive 17295ad | tar -x -C /tmp/p1chk
$ git apply --check -p1 .../docs-sync.patch
APPLY_CHECK_OK
$ git apply -p1 .../docs-sync.patch
APPLIED            （仅 2 行 trailing whitespace 警告，见 E3）
$ diff 应用后文件 vs contract/docs/
MATCH 08服务间接口契约.md
MATCH 18地图编辑器设计.md
MATCH 19VDA5050网关适配方案.md
```

三项结论：

1. **补丁基线正确**：`--check` 在 `17295ad` 上无冲突通过，说明 patch 确实相对声明基线生成，未被对方 HEAD（`4473349`）的内容污染。
2. **补丁与 `contract/docs/` 逐字节一致**：三份全部 `MATCH`，不存在「patch 与文档副本两套版本」的风险。
3. **冲突确已消除**：[18 §3 第 38 行](file:///workspace/xmover-rcs-m1t8j37r/rcs-architecture/18地图编辑器设计.md#L38) 现为「……通过发布包引用地图与**场景**；**场景不引用流程/workflow**，流程由任务侧固定 `WorkflowRef`，发布包不携带 `workflowId`」，与 R10 一致；原句「引用地图和流程」在该文档中命中数已为 0。18 第 49 行同步写入 `regions=11`、`scenes=12`、`schemaVersion=13` 与 `formatVersion`/`GetActivationCapabilities` 口径。

新字段名落位抽查（应用后的文档）：

| 文档 | formatVersion | supportedSchemaVersion | writerSchemaVersion | lastConfirmedSequence | startSequence | releasedThroughSequence | GetActivationCapabilities |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 08 | 5 | 1 | 6 | 1 | 1 | 1 | 2 |
| 19 | 0 | 0 | 0 | 1 | 2 | 2 | 0 |

19 号文档不出现 `formatVersion`/`supportedSchemaVersion`/`GetActivationCapabilities` 是**正确的**：这三者是发布清单与核心能力探测的字段，属 08/18 领域，19 只承担订单序号、释放边界与 permit 时序。因此不判为遗漏。

**P1 判为闭合**。另需说明：上一轮我指出 §13.1 M9 记为「已执行」而实际未落地；本轮该记录已被 `docs-sync.patch` 与 `contract/docs/` 实证，记录不再失真。

---

## 二、P2 复核（ATTEMPTED 推进、RESULT_UNKNOWN 补账、幂等与冲突）

§R1 已重写，四条规则互相咬合、无残留矛盾：

| 规则 | 现文本 | 核对 |
| --- | --- | --- |
| 常规推进 | 「`ATTEMPTED`：适配器已接手发布，核心在同一事务推进 `last_confirmed_seq = planned`，这是续单读取 confirmed 的**唯一常规推进点**」 | 与「续单 `startSequence = last_confirmed_seq`」「适配器三值一致」闭环；`send_attempts.disposition` 与 `order_sequence_state` 同事务，现有 `RegisterSendAttempt` 事务结构可承载 |
| 不推进 | `REJECTED_BEFORE_SEND` 不推进、沿用同 `startSequence`；`RESULT_UNKNOWN` 不推进并禁止生成下一续单 | 消除上一轮「先落库已发出」的死锁 |
| 补账 | 仅在 `RESULT_UNKNOWN` 且确认「已执行」后补推 `planned` 一次；确认「未执行」回退 planned、不推进 | 边界收窄，不再与常规推进冲突 |
| 幂等与冲突 | 「补账推进对同一 attempt 幂等，两源结论冲突进入对账、不推进」；并显式声明「该分支之外不以『首个终态证据』推进 confirmed」 | 上一轮第 3 条与第 6 条的对立已消除；两源（`QueryExecution` / `ReportControlEvent.execution`）冲突有明确归宿 |

一处可再明确（不阻断）：补账幂等的**判定键**建议写成「(attempt 或 commandId, 终态结果) 首次即推进」，否则实现者可能按 `eventId` 判重，导致 `QueryExecution` 与事件上报各推进一次。

**P2 判为闭合。**

---

## 三、P3 复核（A2 未设计声明与开关）

**A2 声明部分：闭合。** §A2 已从「可选增强」改写为「**未设计、默认关闭**」，并把改造拆成可验收的四条：

1. `FetchReleaseArtifact` 增加调用方主体判定，只允许同站点 `rcs-core` 服务身份；
2. 新增「清单读取」授权决策分支，绑定 `releaseId/artifactId/expectedSha256`，不签发设备 grant、不过 deviceId 校验；
3. 新增拒绝码 `MANIFEST_READ_FORBIDDEN` 与审计；
4. `core.manifestReadEnabled` 默认 `false`，未完成改造不得打开。

这与我在上一轮指出的实现约束一致（现有 [release.go:318-337](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/internal/maps/release.go#L318-L337) 强制 32 字节摘要 + 绑定 `deviceId` 的 grant + peer 身份等于 `deviceId`）。08 §5 第 2 步也已同步写明 A2 未设计，全文只此一处提及 `FetchReleaseArtifact`，无旧口径残留。

**但 R13 的残留句未改 → E1。**

### E1（必改，一行文本）R13 第 2 条仍指示「缺省时按 A2 读取清单本体」

- §R13 第 2 条（第 1046 行）：「校验入口按 A1：优先 `ActivateReleaseRequest.formatVersion=7`，**缺省时按 A2 读取清单本体**」；
- §R13 第 3 条（第 1047 行）：「请求缺该字段时按 `v1` 放行并记 Issue（A1），**不依赖清单读取**」；
- §A1（第 634 行）：「**为空时按 `v1` 放行**……**不读清单、不判失败**」；
- §A2（第 636 行）：A2 未设计、默认关闭。

四条里有三条说不读、一条说读，且 A2 本身不可用。要求把第 2 条改为：「缺省时一律按 A1 以 `v1` 放行并记 `MANIFEST_FORMAT_ASSUMED_V1`；A2 为未设计功能，开启条件见 §A2」。这是纯文本修正，不涉及 proto 与编号，改完即可转「通过」。

---

## 四、P4 复核（A7 失败矩阵、错误码、生成物断言）

**A7 失败矩阵：闭合。** 五分支穷尽且与「禁止静默降级」一致：

| 条件 | 处置 | 码 / HTTP |
| --- | --- | --- |
| `core == nil` | 拒绝 v2 操作 | `CORE_UNREACHABLE` / 503 |
| `UNAVAILABLE`、`DEADLINE_EXCEEDED`、连接超时（2s、1 次重试） | 拒绝 v2，可重试 | `CORE_UNREACHABLE` / 503 |
| `UNIMPLEMENTED`（旧核心） | 拒绝 v2 | `CORE_CAPABILITY_UNKNOWN` / 409 |
| 成功但不含 `"v2"` | 拒绝 v2 | `CORE_CAPABILITY_UNKNOWN` / 409 |
| 成功且含 `"v2"` | 允许冻结 v2 | — |

并显式列出禁止行为：「探测超时/不可达时把 v2 请求改写为 v1 并返回成功」。这正是上一轮 P4 要求的 fail-closed 语义，且补上了 `core == nil` 的 [main.go:87-95](file:///workspace/xmover-rcs-m1t8j37r/rcs-runtime/cmd/rcs-map/main.go#L87-L95) 分支。矩阵前面的限定「只有待写文档含 v2 / 待冻结清单为 v2 时才探测，纯 v1 路径不探测」也避免了给旧链路平白加一次跨服务调用。

**生成物断言：闭合。** §8.3 已补 `core.pb.go`（2 个消息）与 `core_grpc.pb.go`（新方法 + `ReleaseActivation_GetActivationCapabilities_FullMethodName`）；§8.4 已补 `/rcs.v1.ReleaseActivation/GetActivationCapabilities` 到 `TestServiceMethodNames`，并新增「生成物编译断言」（`var _ rcsv1.ReleaseActivationClient` + 引用方法名常量）。

**编号稳定性复验**：v4 未新增任何 proto 字段，`ReleaseManifest`(1–3)、`ActivateReleaseRequest`(1–7)、`DraftDocument`(1–6)、`ActivationCapabilities`(1–2) 与 v3 一致；§12 计数（release 9 既有 + 31 新消息 + 13 新枚举、device 8 既有 + 3 枚举、core 追加 RPC + 2 消息）不变，无新冲突。

**P4 判为闭合。**

---

## 五、残余项

### 必改

- **E1** R13 第 2 条「缺省时按 A2 读取清单本体」与 A1/A2 及同节第 3 条冲突，见 §三。改一行即可。

### 建议

- **E2** §5 错误表 503 行只列 `DEPENDENCY_UNAVAILABLE`，而 A7 新引入 `CORE_UNREACHABLE`/503 与 `CORE_CAPABILITY_UNKNOWN`/409（后者已在 409 行）。建议在 503 行补 `CORE_UNREACHABLE`，否则「码 → HTTP」的唯一权威表不完整。
- **E3** 补丁有 2 行 trailing whitespace（08 §5 第 1、2 条行尾空格），不影响应用与内容；建议顺手清理，避免后续 `git diff --check` 噪声。
- **E4**（延续上一轮 S-8，未处理）`CORE_ROLLBACK_UNSUPPORTED` 仍无任何 RPC 会返回它——回滚是运维动作。建议改为运维检查单条目，或注明由哪个接口在什么条件下返回，避免出现不可触发的错误码。
- **E5**（延续上一轮 S-3）降级检测是**草稿级**，窗口内旧 api 写无关 v1 文档也会 409。若窗口期需要允许部分编辑，建议细化到「目标文档在库内为 v2 或其 `schemaVersion` 丢失」；若窗口一律停写，则维持现状并注明这是有意保守。
- **E6** P2 补账的幂等键建议显式写「按 (attempt, 终态结果) 首次推进」，避免按 `eventId` 判重导致双推进。

---

## 六、验证方式

本轮为静态核对 + 补丁独立复现：在 `17295ad` 归档副本上执行 `git apply --check` / `git apply`，与 `contract/docs/` 三份文件逐字节比对；逐条比对 v4 文本与 4 份 proto、`internal/{core,maps,vda5050,api}`、`cmd/rcs-map`、`migrations/{core,map}`、`tests/{contract,integration}`；未构建、未跑测试。

建议 E1 改完后按序验证：

1. `git apply --check` 保持通过，应用结果仍与 `contract/docs/` 逐字节一致（防有人只改 patch 不改文档）；
2. 「空 field 7 + 旧 map」→ v1 激活成功且带 `MANIFEST_FORMAT_ASSUMED_V1`；
3. 探测三类失败（`core==nil` / 超时 / `UNIMPLEMENTED`）→ 分别 503 / 503 / 409，均不产生 v1 冻结；
4. 续单推进：`ATTEMPTED` 后 `last_confirmed_seq` 已推进且续单 `startSequence` 相等；`RESULT_UNKNOWN` 不动，补账只推进一次。

遗留风险（不随本轮结论变化）：

- 契约层已无阻断项，真正的风险转移到实现：core 订单生产端、适配器 permit 客户端、map 侧降级检测均为新代码，须与既有 `internal/vda5050`、`internal/core/worker.go` 路径共存；
- 三份文档已同步，但若不与 proto 同一次提交，`check-generated.sh` 之外的文档漂移仍靠人工纪律，建议在 CI 里加一条「proto 与 08/18/19 的同提交检查」。
