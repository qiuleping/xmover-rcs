# A23 证据报告（master `bb806fe`）

## 0. 结论

| 项 | 值 |
| --- | --- |
| master tip | `bb806fe4e1f0c8d199b2122ab224a63415ad12fa`（#35 前端 + #36 write 派生 + #32 审计断言 + #39 文档 + #40 阈值） |
| 采集时间 | 2026-12-22 13:30–13:32（Asia/Shanghai，UTC+08:00） |
| 断言条数 | 真环境 **74** 条；fixture 回归 **203** 条 |
| 失败数 | 真环境 **0**；fixture **0** |
| 结论 | 七卡（运维/调度员）、403 三件套、六条只读路由响应原文全部采集完成，断言全通过。**但两处库内联动为「空态」**（无隔离证据文件、无降级授权），见 §6 缺口。 |
| 目录 | `b1b-a23/evidence-bb806fe/`（`SHA256SUMS` 内含全部文件哈希） |

> 旧证据（`48f210a` / `87bc435` 时代）已按指示作废，`b1b-a23/out/` 已删除。

---

## 1. 采集环境

| 项 | 值 |
| --- | --- |
| 工具链 | go1.27.5（`GOTOOLCHAIN=auto` 下载）、node v22.23.4、Chromium（playwright `chromium-1148`）、视口 1440×900、`theme=dark` |
| 数据库 | PostgreSQL 17.12，`127.0.0.1:15432`，core/map 双域迁移完成 |
| 核心 | `rcs-core`（HA 启用，`RCS_HA_BOOT_ID=boot-b1b`），bootstrap 结果 `ACTIVE_SYNC`、`epoch=1`、`dispatchGate=true` |
| API | `rcs-api` 监听 `127.0.0.1:8080`，控制台令牌：`ops-token`(运维) / `dispatch-token`(调度员) / `nogrant-token`(无 system.read) |
| 门禁 | `/tmp/b1b/gates/{ingress,dispatch}.approved`，权限 `0600`、`bootId=boot-b1b`、`dispatchEpoch=1` |
| 授权 | `ops-console` 11 个动作码（含 `system.read.sensitive`）；`dispatch-console` 10 个（不含 sensitive） |
| 前端产物 | 由 `git archive bb806fe` 导出，与仓库 HEAD 无关（工作区未切换、未改代码） |

启动命令（可复现，脚本为 `/tmp/b1b/start.sh`）：

```bash
go build -o /tmp/b1b/bin/ ./cmd/rcs-api ./cmd/rcs-core ./cmd/migrate   # 需 web/map-editor/dist，证据构建里放了占位 index.html
RCS_PG_URL=... ./bin/migrate -domain core && RCS_PG_URL=... ./bin/migrate -domain map
RCS_HA_ENABLED=1 RCS_HA_MODE=active RCS_HA_EPOCH_ALLOCATOR=core RCS_HA_AUTO_ACTIVATE=1 \
RCS_HA_GATE_DIR=/tmp/b1b/gates RCS_HA_BOOT_ID=boot-b1b ./bin/rcs-core
RCS_API_CONSOLE_TOKENS='ops-token:site-b1b:ops-console;dispatch-token:site-b1b:dispatch-console;nogrant-token:site-b1b:nogrant' ./bin/rcs-api
```

---

## 2. 七卡 × 两角色（每张带读取时间与 requestId）

| 角色 | 整页 | requestId | 读取时间（页面元信息） | 分卡图 |
| --- | --- | --- | --- | --- |
| 运维（`ops-token`） | `live/shots/live-ops.png` | `55c4c7d0a3dbabf1` → 见 `live/manifest.json` 实采值 | 同图 `#pv-read-meta` | `live/shots/card--pv-*--live-ops.png`（7 张）+ `live/shots/meta--live-ops.png` |
| 调度员（`dispatch-token`） | `live/shots/live-dispatch.png` | 见 `live/manifest.json` | 同图 `#pv-read-meta` | `live/shots/card--pv-*--live-dispatch.png`（7 张）+ `live/shots/meta--live-dispatch.png` |

- 每张单卡图与 `meta--<case>.png` 出自**同一次页面渲染、同一个 requestId**；`manifest.json` 的 `cases[]` 记录了 `requestId`、`readMeta` 原文、响应原文路径。
- 响应原文：`live/responses/production-state--live-ops.json`、`--live-dispatch.json`（含 `x-request-id` 头与完整 body）。
- 断言要点：
  - 运维：七卡全在、`write`＝OPEN、`.locked` 命中 0、隔离证据「未提供隔离证据」（无文件，非无权限）。
  - 调度员：`字段级打码：无敏感授权（HTTP 200）`、`redactedBlocks：isolationEvidence`；mode 1 处、epoch 3 处、gates 5 处（×2 行）、lease 3 处灰锁，`.locked` 合计 17；隔离证据整块「无权限查看隔离证据」；**不出现任何 403**。

## 3. 403 越权三件套（requestId `fc6b4006fb459061`）

| 件 | 文件 | 关键内容 |
| --- | --- | --- |
| ① 页面 | `live/shots/live-403.png` | 「无权限：缺少动作码 system.read（HTTP 403 PermissionDenied）」+ `ACTION_ACCESS_DENIED` + `rcs_core.console_grants`；七个 `pv-*` 锚点全部不存在 |
| ② 审计 | `denied/audit-row.txt` | `audit_id=23 · principal_id=nogrant · action=system.read · object_key=site:site-b1b · result=denied:ACTION_ACCESS_DENIED` |
| ③ 访问日志 | `denied/access-log.txt` | `result=denied`、`principalId=nogrant`、同 requestId、`durationMs` |

响应原文：`live/responses/production-state--live-403.json`（HTTP 403 + 错误信封四字段）。

## 4. 六条只读路由响应原文（契约 22-1 §1 第 1–6 条）

| # | 路由 | HTTP | requestId | 字节 | 文件 |
| --- | --- | --- | --- | --- | --- |
| 1 | `/console/tasks` | 200 | `4130587e2b1c1ddc` | 359 | `routes/tasks.json` |
| 2 | `/console/tasks/{taskId}` | 200 | `e20e6f10c8b17a90` | 394 | `routes/taskDetail.json`（`task-a23-001`） |
| 3 | `/console/devices` | 200 | `85c12b7eb4966bf1` | 74 | `routes/devices.json` |
| 4 | `/console/facilities` | 200 | `00549ba39aec37ea` | 188 | `routes/facilities.json` |
| 5 | `/console/resources` | 200 | `5fadd061a210188f` | 24 | `routes/resources.json` |
| 6 | `/console/waiting-graph` | 200 | `71dfeb4e3bf6162e` | 133 | `routes/waiting-graph.json` |

- 每个路由的响应头单独存为 `routes/<name>.hdr`，摘要见 `routes/headers.txt`。
- `production-state`（第 7 条 / D18）不在此组，见 §2。
- 数据量说明：库内 1 条任务（采集夹具 `task-a23-001`）、0 条 `command_intents`；`devices/resources` 为空列表属真实响应，不是请求失败。

## 5. 隔离证据口径执行情况

| 主体 | 判定分支 | 实采结果 |
| --- | --- | --- |
| 运维 | 文件「已提供/未提供」+ 内容一致性 | `fence-evidence.json` 不存在 → `present=false`、无 error → 「未提供隔离证据」（`#pv-isolation`） |
| 调度员 | `redactedBlocks` 优先，整块打码 | 「无权限查看隔离证据」；**不显示 present=false**，也不显示「读取失败」 |

两侧都断言了「不得串台」：运维图不含「无权限查看隔离证据」，调度员图不含「未提供隔离证据」「读取失败」。

## 6. 证据缺口（不得当作已验证）

1. **隔离证据未落地文件**：`/tmp/b1b/gates/fence-evidence.json` 不存在，因此「库内/文件一致」只验证到 `present=false` 分支；一旦提供真实证据文件，需要重采运维侧一次（`present=true` + `contentJson` 与文件 sha256 比对）。
2. **无降级授权**：`degradation_grants` 为空，授权卡只验证到「无降级授权」空态；D-06 的 `degradedGrant.scopeJson` 打码路径仍由 fixture 用例 `c5` 覆盖，真环境未取证。
3. **`epoch` 策略行缺失**：`site_epoch_policies` 无记录，页面显示默认 `observe`；如需验证 `enforce` 徽标，需插入策略行后重采。
4. **`/ops/status`、`/ops/audit` 用控制台令牌返回 401**（管理令牌与控制台令牌分离，属既有设计）；takeover 页在 401 下仍正常渲染，未影响七卡断言，但页面顶部运行态徽章不可用。
5. **任务数据为夹具行**：`task-a23-001` 是本次为「六条路由非空」插入的最小任务，不是真实业务数据。

## 7. 与既有清单的偏差（实现侧，未改代码，仅登记）

> 契约类结论一律从**提交对象**取数（`git show <ref>:<path>`），并对文件本身先做哈希/行数/blob 校验；原因是本仓库工作区 HEAD 在 `trae/*` 分支，其 `22-1` 为 478 行旧版本（`686d958b…`），`bb806fe` 版本为 530 行（`c7098750…`）。直接用工作区文件 grep 会得出「§9.2 不存在」的错误结论。

| 编号 | 偏差 | 处置 |
| --- | --- | --- |
| DEV-1 | `writeState()`（#36）口径由「只看 ingress」改为 **ingress 与 dispatch 同时批准**；判定依据文案改为「模式/租约/两条门禁同时成立」、CLOSED 原因改为「…（停写以 dispatch 失效为准）」 | 已改断言并新增 `c8-write-dispatch-denied`；A23 清单 §4 需同步（见 §8） |
| DEV-2 | gates 卡 hint 改为「ingress / dispatch（write 由租约+代次+门禁派生）」；「两条文件门禁 + 一个派生写入态」只保留在 HA 未启用的空态卡 | 已改断言，`c1/c7` 均通过 |
| DEV-3 | gates 新增 `blockErrors` / `unavailableBlocks` 双口径与「未下发」占位、「门禁自身错误」合并提示 | 原清单未覆盖，新增 `c9/c10` 用例并通过 |
| DEV-4 | 契约补文档（#39）已入库 `rcs-runtime/doc/22-1D22运营态势只读接口契约.md`（`bb806fe` 版本 530 行、SHA-256 `c7098750…d47c9`、blob `41b7fb43a3`），§9.1 明确 15 条打码路径与三态、§9.2 明确 write 派生 | 原清单 Q4/Q5 关闭；`redactedFields` 实采 12（降级授权不存在，其 3 条未计入，属正常） |
| DEV-5 | ~~契约没有 §9.2~~ **撤回：取数锚点错误，不是契约缺失**。`22-1` 的 write 派生是三级标题 `### 9.2 写入态（write）派生`（第 447 行），挂在 `## 9.`（第 352 行）下；上一轮用 `^## 9.2` 匹配必然为 0 | 已改为 `^### 9\.2` 锚点复检通过，13 条断言 0 失败（`dev/contract-anchors.txt`）。契约 §9.2 OPEN 行明确要求 `gate=ingress` 与 `gate=dispatch` 的 `approved` 均为 true，与 #36 实现一致 |
| DEV-6 | ~~契约未定义 gates 读失败~~ **撤回：同样取数锚点错误**。`gates` 不在 `unavailableBlocks` 枚举列，但同表整句已写明「`gates` 读失败时两条门禁**照常完整下发**并各带 `error`，只登记一次 `blockErrors[block=gates]`，**不列入 `unavailableBlocks`**」 | 断言改为匹配该整句（`只登记一次 blockErrors[block=gates]` + `不列入 unavailableBlocks`），已通过；枚举串不含 `gates` 作为事实保留，不再是缺陷 |
| DEV-7 | **新发现（实现 vs 契约）**：契约 §9.1 三态表与 §9.2 UNKNOWN 行都规定「`gates[].error` 非空 → `write=UNKNOWN`」，但 `writeState()` 的 `gatesErr` 只取 `blockErrors[].block==='gates'`，不看 `gates[].error` | `c9`（仅 `unavailableBlocks` + `gates[].error`）实测 `write=OPEN`，与契约冲突；本轮按实测记录，未改前端，待产品/架构定口径 |

## 8. 复现

```bash
cd b1b-a23
./collect-a23.sh                        # 默认读 127.0.0.1:8080 / site-b1b / 本机 PG
REF=bb806fe ./run-a23.sh                # fixture 回归（不需要后端）
./check-contract-anchors.sh bb806fe     # 契约锚点复检（DEV-5/DEV-6），输出见 dev/contract-anchors.txt
```

- `collect-a23.sh` 不拉起服务，只采集；服务起法见 §1。
- 断言明细：`live/manifest.json`（`assertions[]`、`cases[]`、`summary`）。
- 契约锚点复检：`dev/contract-anchors.txt`（13 条断言 / 0 失败，含文件身份校验）。
- 全量文件哈希：`SHA256SUMS`。
