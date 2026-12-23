# 26 隔离证据 fence-evidence.json 契约（v1）

[返回架构设计目录](README.md)

> **状态：v1 已冻结（2026-12-23），关闭 V1.1 CLOSE 缺口 L-02。** 契约正文见本文，机器可校验 schema 见 [schema/fence-evidence.v1.schema.json](schema/fence-evidence.v1.schema.json)。本文只冻结“证据文件写什么、谁读、怎么演进”，不改运行时行为。

## 1. 冻结结论

`fence-evidence.json` 是**部署/演练流程写出的文档约定产物，不是仓库内代码生成物**。仓库内没有任何生产代码创建它；`rcs-core` 只把它当不透明 JSON 透传给运维视图。因此 v1 契约的落地方式是：

| 项目 | 落地位置 |
| --- | --- |
| 权威字段与语义 | 本文 §3–§5 |
| 机器可校验 schema | [schema/fence-evidence.v1.schema.json](schema/fence-evidence.v1.schema.json)（JSON Schema 2020-12） |
| 运行时文件路径（不变） | `$RCS_HA_GATE_DIR/fence-evidence.json`，默认 `/run/rcs-ha`（`internal/ha/gate.go` 的门禁目录口径） |
| 演练归档路径（不变） | `drill/<YYYY-MM-DD>-<场景>/fence-evidence.json`（[20 §6.3](20双机接管设计.md#63-rpo--rto-测量方法与证据形式)） |
| 写入方 | 接管/演练 runbook（运维手工或部署脚本）；V1.1 HA 关闭，不产生该文件，V1.2 接管演练起按本契约写入 |
| 校验时机 | 写入后由演练负责人/评审人按 schema 校验并随证据归档；仓库内不新增运行时校验代码 |

**明确不做的：** 不给 `rcs-core` 增加字段解析或强校验，不修改现有集成测试里的临时样例，不把证据 schema 变成生产调度依赖。

## 2. 现状：谁写、谁读、实际字段

### 2.1 产生方

| 产生方 | 位置 | 行为 |
| --- | --- | --- |
| 接管/演练 runbook（运维、DBA、现场） | 门禁目录与 `drill/` 归档目录 | 唯一真实写入方；内容要求由 [20 §4.3 规则 6、§5.1、§6.3](20双机接管设计.md#51-隔离层级与证据) 约定 |
| [console_read_e2e_test.go](../rcs-runtime/tests/integration/console_read_e2e_test.go#L927) | 测试临时门禁目录 | 仅写入 `{"method":"BMC","target":"node-a","approvedBy":["ops-a","ops-b"]}`，用于断言“文件存在即透传”；**不是字段契约**，本版不修改测试 |

仓库内检索 `fence-evidence` 只命中上述测试、`console_read.go` 与文档；`d19-regression-evidence/ha/ha-drill.sh` 只写门禁文件，不写隔离证据。

### 2.2 消费方

| 消费方 | 位置 | 读取行为（现状） |
| --- | --- | --- |
| `rcs-core` 隔离证据视图 | [console_read.go](../rcs-runtime/internal/core/console_read.go#L547-L577) `readIsolationEvidence` | 只做 `os.ReadFile` 与 `json.Valid`：HA 未启用时只回 `readAt`；目录未配置回 `error`；文件缺失 `present=false` 且不算错误；非法 JSON 时把原文转成字符串放 `contentJson` 并置 `error`。**从不解析字段** |
| 生产控制面只读接口 | [22-1 §9](../rcs-runtime/doc/22-1D22运营态势只读接口契约.md#9-get-consoleproduction-stated18-六视图) `GET /console/production-state` | 以 `{present,path,contentJson,readAt,error}` 下发；D-06 下调度员整块打码进 `redactedBlocks`，仅运维可见 |
| 人工审计 | RPO/RTO 复核、D18-03/05 验收、`signoff.md` | 按本文 §3 阅读；字段缺失即证据不足，按 `UNKNOWN` 处理 |

### 2.3 当前实际字段与取值

- **无强制 schema。** 现有测试样例只有 `method`、`target`、`approvedBy` 三个键，且 `method` 取值 `BMC`。
- **文档语义字段。** [20 §5.1](20双机接管设计.md#51-隔离层级与证据) 要求：时间、方式、执行人、目标节点、BMC/PDU 序列号与电源端口、双路 PSU 状态、boot_id、门禁文件创建/删除记录、关联工单/审批 ID。
- **v1 取舍。** 以上语义全部进 schema；测试样例的 `method=BMC`、`target`、`approvedBy` 不兼容 v1 命名，属于“存在性透传样例”，不随本契约变更，避免把 `.json` 契约偷偷升级成代码契约。

## 3. 字段定义（v1.0）

顶层对象，`additionalProperties=false`。必填 13 项。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `schemaVersion` | string `^1\.[0-9]+$` | 是 | 当前 `"1.0"`；版本策略见 §6 |
| `evidenceId` | string（标识符） | 是 | 证据唯一 ID，建议 `FE-<YYYYMMDD>-<序号>` |
| `siteId` | string（标识符） | 是 | 与门禁 `siteId`、站点代次表一致 |
| `scenario` | enum | 是 | `PLANNED_SWITCHOVER` / `FAILOVER` / `BRAIN_SPLIT` / `DISASTER_RECOVERY` / `DRILL` |
| `recordedAt` | UTC 时间 | 是 | 证据定稿时间 |
| `timeAuthority` | enum | 否 | `NODE_CLOCK`（默认）/ `DB_CLOCK` |
| `clockSkewMs` | integer 0–600000 | 否 | 节点与权威时间的偏差绝对值（毫秒） |
| `clockSkewNote` | string ≤512 | 条件 | `clockSkewMs>1000` 时必填 |
| `operator` | object | 是 | `{name, role, contact?}`；`role` ∈ `OPS_ONCALL`/`DBA`/`SITE_ENGINEER`/`TEST_ENGINEER`/`BUSINESS_OWNER`/`OTHER` |
| `approvers` | string[] ≤8 | 否 | 审批人；演练/计划切换应双人，故障切换可事后补签 |
| `approvedAt` | UTC 时间 | 否 | 审批时间；补签时晚于 `recordedAt` |
| `ticket` | string ≤128 | 是 | 工单/变更单/审批 ID |
| `targetNode` | object | 是 | `{nodeId, role, hostname?, rack?}`；`role` ∈ `OLD_PRIMARY`/`OLD_STANDBY`/`UNKNOWN` |
| `bootId` | string | 是 | 被隔离节点隔离前的 boot_id，用于证明旧门禁/租约不可复用 |
| `siteEpoch` / `timelineId` | integer ≥1 | 否 | 关联站点代次与 PG timeline；隔离时尚未分配可省略 |
| `result` | enum | 是 | `PASSED` / `FAILED` / `UNKNOWN`；`UNKNOWN` 按未通过处理 |
| `isolation` | object | 是 | 节点层隔离：`method` ∈ `BMC_POWER_OFF`/`PDU_POWER_OFF`/`SITE_DUAL_PSU_CUT`，含 `startedAt`/`completedAt`、`bmc`/`pdu`/`psu` |
| `layers` | object[] ≥1 | 是 | 六层隔离证据：`layer` ∈ `NODE`/`NETWORK`/`DATABASE`/`APPLICATION`/`DEVICE`/`UPSTREAM`；每层最多一条，`NODE` 必填 |
| `gates` | object[] | 是 | 门禁文件记录：`gate` ∈ `ingress`/`dispatch`，`operation` ∈ `CREATED`/`REMOVED`/`REVOKED`/`REJECTED`，含 `path`/`at`/`bootId`/`actor`/`ticket`/`scope`/`approvers`/`expiresAt`/`reason` |
| `checks` | object[] | 否 | 关键校验项 `{name, passed, output?, checkedAt}`，如 `ping_target`、`pg_is_in_recovery` |
| `failures` | object[] | 条件 | `result≠PASSED` 至少一条：`{code, detail, layer?}`；`PASSED` 时必须为空或省略 |
| `artifacts` | object[] | 否 | 归档附件 `{name, path, kind, sha256?}` |
| `notes` | string ≤4096 | 否 | 补充说明，禁止密钥 |

**跨字段约束（schema 已强制）：**

1. `result=PASSED` ⇒ `isolation.completedAt` 必填，`layers` 至少一条 `layer=NODE` 且 `verified=true`，`failures` 为空。
2. `result=FAILED/UNKNOWN` ⇒ `failures` 至少一条。
3. `isolation.method` ⇒ 对应证据块必填：`BMC_POWER_OFF`→`bmc`，`PDU_POWER_OFF`→`pdu`，`SITE_DUAL_PSU_CUT`→`psu` 且 `pathAOff/pathBOff` 均为 `true`。
4. `clockSkewMs>1000` ⇒ `timeAuthority=DB_CLOCK` 且 `clockSkewNote` 必填。

**schema 无法强制、由评审/脚本检查的语义：** 时间先后（`startedAt ≤ completedAt ≤ recordedAt`）；`layers` 按 `layer` 去重；`targetNode.nodeId`/`bootId` 与现场清单一致；`gates[].path` 与 `RCS_HA_GATE_DIR` 一致；自由文本不含密码、令牌、私钥。

## 4. 时间与坐标口径

**时间。**

- 全部时间使用 RFC3339 UTC，**必须以 `Z` 结尾**；禁止 `+08:00` 等本地偏移。允许小数秒（1–9 位）。
- 节点 NTP/chrony 偏差要求 ≤1000 ms；超过时 `timeAuthority` 必须为 `DB_CLOCK`，`clockSkewNote` 写明偏差与校正方式，`recordedAt` 以主库时间校正。
- `recordedAt` 是证据定稿时间，不是隔离完成时间；隔离动作区间用 `isolation.startedAt/completedAt`，各层检查用 `checkedAt`。
- 顺序口径：`startedAt ≤ completedAt ≤ recordedAt`；`approvedAt` 晚于 `recordedAt` 仅表示事后补签，不做拒绝。

**坐标。**

- v1 **不包含经纬度等地理坐标**。节点身份用逻辑坐标：`siteId > targetNode.nodeId`，可选 `rack{room, rackId, ru}`（`ru` 为 1–48 标准机柜单元）。
- 电源侧用**稳定资产标识**而非位置推断：BMC/PDU 取 `address + serial`，电源端口取面板/铭牌标签 `powerPort`/`outlet`。禁止把插座序号、机柜位置当作设备唯一标识。
- 后续若站点确需地理坐标，只能在 1.x 增加可选 `geo{lat, lon}`，坐标系固定 WGS 84（EPSG:4326）、十进制度，不得改变现有字段语义；v1 文件不因缺 `geo` 失效。

## 5. 与相邻契约的关系

- **门禁文件** `ingress.approved`/`dispatch.approved`：字段口径在 [ha/gate.go](../rcs-runtime/internal/ha/gate.go#L45-L61)，本证据的 `gates[]` 只**记录对门禁文件做了什么**，不复制门禁内容；两者 `bootId`、`siteId`、`siteEpoch` 必须可相互印证。
- **门禁台账** `rcs_core.ha_gate_events`：运行时权威审计，记录每次判定；`fence-evidence.json` 是演练/接管的一次性证据，二者不是同一份数据，不要求逐条对应。
- **站点代次证据** `rcs_core.site_epoch.evidence`：保留隔离方式、时间、执行人、WAL 位点、审批 ID；本文件的 `siteEpoch`/`timelineId` 用于把两者关起来，不复制 WAL 位点。
- **只读接口** `isolationEvidence.contentJson`：保持原样透传；本契约不新增 proto 字段、不改变 D-06 打码口径。

## 6. 版本号与向后兼容策略

- **版本载体**：payload 内的 `schemaVersion`（`MAJOR.MINOR`），当前冻结 `1.0`。文件名固定为 `fence-evidence.json`，**不加版本后缀**，避免消费方路径变化；schema 文件按 MAJOR 命名：`fence-evidence.v1.schema.json`。
- **MINOR（1.x，向后兼容）**：只新增可选字段、新增枚举值、放宽约束。消费者必须忽略未知字段，未知枚举值按 `UNKNOWN`/原样展示处理，不得因此判定隔离通过或失败。schema 文件在原 `v1` 文件上更新。
- **MAJOR（2.0，破坏性）**：删除/重命名必填字段、改字段类型或语义、删除枚举值、收紧已有合法取值。必须新建 `fence-evidence.v2.schema.json`，并在本文新增迁移说明；旧归档文件不改写。
- **消费方策略**：`rcs-core` 保持不透明透传（未知 MAJOR 也能显示原文 + `error` 提示的改造属于 V1.2 前端/运维视图工作，不在本次范围）；人工评审必须按文件自带 `schemaVersion` 选择对应 schema。
- **生产方策略**：演练脚本/模板必须写明写入的 `schemaVersion`；归档后证据只读，不因 schema 升级回写历史文件。
- **兼容性结论**：由于运行时从不解析字段，1.x 的任何 MINOR 变更都不需要数据迁移、不影响调度；MAJOR 变更只影响写入模板、评审工具和运维展示。

## 7. 校验示例

以下示例均可直接用 `schema/fence-evidence.v1.schema.json` 校验；箭头后为预期结果。

### 7.1 合法：最小可用（D18 演练）

```json
{
  "schemaVersion": "1.0",
  "evidenceId": "FE-20261223-0001",
  "siteId": "sim-site",
  "scenario": "DRILL",
  "recordedAt": "2026-12-23T02:15:04Z",
  "operator": {"name": "ops-a", "role": "OPS_ONCALL"},
  "ticket": "CHG-2026-1223-01",
  "targetNode": {"nodeId": "node-a", "role": "OLD_PRIMARY"},
  "bootId": "7f3c1e2a-9b44-4c1d-8a77-2d5e6f708192",
  "result": "PASSED",
  "isolation": {
    "method": "BMC_POWER_OFF",
    "startedAt": "2026-12-23T02:10:00Z",
    "completedAt": "2026-12-23T02:11:30Z",
    "bmc": {"address": "10.20.0.11", "serial": "BMC-SN-0001", "powerPort": "PSU-A"}
  },
  "layers": [
    {"layer": "NODE", "method": "BMC_POWER_OFF", "verified": true,
     "evidence": "ping 0/20; ssh timeout; BMC power state=off",
     "checkedAt": "2026-12-23T02:11:40Z"}
  ],
  "gates": [
    {"gate": "dispatch", "operation": "REMOVED", "path": "/run/rcs-ha/dispatch.approved",
     "at": "2026-12-23T02:09:30Z", "bootId": "7f3c1e2a-9b44-4c1d-8a77-2d5e6f708192", "actor": "ops-a"}
  ]
}
```

→ **通过**。

### 7.2 合法：全字段（时钟已校正、六层证据）

```json
{
  "schemaVersion": "1.2",
  "evidenceId": "FE-20261223-0002",
  "siteId": "sim-site",
  "scenario": "FAILOVER",
  "recordedAt": "2026-12-23T03:40:00Z",
  "timeAuthority": "DB_CLOCK",
  "clockSkewMs": 4800,
  "clockSkewNote": "值班机 NTP 偏差 4.8s，时间已按主库 now() 校正",
  "operator": {"name": "ops-b", "role": "OPS_ONCALL", "contact": "值班群 8812"},
  "approvers": ["ops-lead", "site-lead"],
  "approvedAt": "2026-12-23T03:41:00Z",
  "ticket": "CHG-2026-1223-07",
  "targetNode": {"nodeId": "node-a", "role": "OLD_PRIMARY", "hostname": "rcs-a",
                 "rack": {"room": "R-01", "rackId": "A12", "ru": 20}},
  "bootId": "7f3c1e2a-9b44-4c1d-8a77-2d5e6f708192",
  "siteEpoch": 3,
  "timelineId": 2,
  "result": "PASSED",
  "isolation": {
    "method": "SITE_DUAL_PSU_CUT",
    "startedAt": "2026-12-23T03:30:00Z",
    "completedAt": "2026-12-23T03:33:20Z",
    "psu": {"pathAOff": true, "pathBOff": true, "verifiedAt": "2026-12-23T03:33:10Z"}
  },
  "layers": [
    {"layer": "NODE", "method": "SITE_DUAL_PSU_CUT", "verified": true, "evidence": "双路 PSU 指示全灭", "checkedAt": "2026-12-23T03:33:20Z"},
    {"layer": "NETWORK", "method": "SWITCH_PORT_DISABLE", "verified": true, "evidence": "端口 err-disabled，ARP 无响应", "checkedAt": "2026-12-23T03:34:00Z"},
    {"layer": "DATABASE", "method": "PG_DEMOTE", "verified": true, "evidence": "旧主 pg_is_in_recovery=true", "checkedAt": "2026-12-23T03:34:30Z"},
    {"layer": "APPLICATION", "method": "GATE_FILE_REMOVED", "verified": true, "evidence": "ingress/dispatch 均不存在", "checkedAt": "2026-12-23T03:35:00Z"},
    {"layer": "DEVICE", "method": "MQTT_DISCONNECT", "verified": true, "evidence": "旧 Broker 发布计数 0", "checkedAt": "2026-12-23T03:35:30Z"},
    {"layer": "UPSTREAM", "method": "VIP_DETACH", "verified": true, "evidence": "VIP 仅新节点持有", "checkedAt": "2026-12-23T03:36:00Z"}
  ],
  "gates": [
    {"gate": "ingress", "operation": "REMOVED", "path": "/run/rcs-ha/ingress.approved", "at": "2026-12-23T03:29:00Z", "ticket": "CHG-2026-1223-07"},
    {"gate": "dispatch", "operation": "REMOVED", "path": "/run/rcs-ha/dispatch.approved", "at": "2026-12-23T03:28:30Z", "ticket": "CHG-2026-1223-07"}
  ],
  "checks": [
    {"name": "ping_target", "passed": false, "output": "100% packet loss", "checkedAt": "2026-12-23T03:33:30Z"},
    {"name": "pg_is_in_recovery", "passed": true, "output": "t", "checkedAt": "2026-12-23T03:34:30Z"}
  ],
  "artifacts": [
    {"name": "bmc-power.log", "path": "logs/bmc-power.log", "kind": "LOG",
     "sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
  ],
  "notes": "演练编号 D18-03；旧主未复电，未发生旧代次写入。"
}
```

→ **通过**（`schemaVersion=1.2` 验证 MINOR 兼容：1.0 消费方可忽略新增可选字段）。

### 7.3 非法示例（节选关键字段，其余同 7.1）

| # | 改动 | 预期错误（JSON Pointer / 关键字） |
| --- | --- | --- |
| 1 | 删除 `bootId` | 根级，`required`：`'bootId' is a required property` |
| 2 | `recordedAt` 改为 `"2026-12-23T10:15:04+08:00"` | `/recordedAt`，`pattern`：不是以 `Z` 结尾的 UTC 时间 |
| 3 | `isolation.method` 改为 `"POWER_OFF"` | `/isolation/method`，`enum`：不在 3 个方式枚举内 |
| 4 | `result` 改为 `"FAILED"`，删除 `failures` | 根级，`required`：`'failures' is a required property` |
| 5 | `result` 保持 `PASSED`，`layers[0].verified` 改为 `false` | `/layers`，`contains`：缺少 `layer=NODE` 且 `verified=true` 的项 |
| 6 | 增加 `clockSkewMs: 5000` 且保持 `timeAuthority: "NODE_CLOCK"` | 根级，`required`/`const`：必须 `DB_CLOCK` 且带 `clockSkewNote` |
| 7 | 增加顶层 `operatorToken: "..."` | 根级，`additionalProperties`：未定义字段被拒绝 |

> 示例 7.1/7.2 与上表 7 条已在 2026-12-23 用 `jsonschema 4.26.0`（Draft 2020-12）实测：2 条合法全部通过，7 条非法全部被对应关键字拒绝。复跑命令与输出见交付记录（不入库）。

## 8. 变更控制

- 修改本契约或 schema 属于**接口约定变更**：先改本文件与 schema，再更新演练模板/脚本；涉及运行时校验或字段解析才会触碰代码，需另立任务与 PR。
- 任何 MAJOR 变更必须在本文件新增“版本历史”并说明旧证据的处置；MINOR 变更在 §6 追加一行即可。
- 评审检查项：必填/枚举是否与 §3 一致；时间是否全 UTC；是否泄漏密钥；跨字段约束是否仍能表达；示例是否仍可校验通过。

## 9. 版本历史

| 版本 | 日期 | 变更 |
| --- | --- | --- |
| 1.0 | 2026-12-23 | 首次冻结：关闭 V1.1 CLOSE 缺口 L-02；定义字段、枚举、时间/坐标口径、版本兼容与校验示例 |
