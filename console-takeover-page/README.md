# 控制台「人工接管」独立页交付说明

## 结论

`rcs-runtime/web/console/static/assets/pages/takeover.js` 已从缺口占位页改为可用页：

- 按任务号查询 `GET /console/tasks/{taskId}` 与 `GET /console/tasks/{taskId}/takeovers`；
- 工单列表支持状态（PENDING / ACKNOWLEDGED / SETTLED / CANCELED）与类型（FORCED / ASSIST / CARGO_DROP）客户端过滤；
- 详情展示签发人、签发时间、双人确认令牌有效期倒计时、确认人、确认时间、确认备注、货物/位置快照；
- 创建（`takeover.create`）、现场确认（`takeover.confirm`）、强制恢复（`takeover.recover`）三个动作接真实写路由；
- 双人确认按服务端真实语义实现：A 发起（无令牌）→ 服务端 409 `DUAL_CONFIRMATION_REQUIRED` → B 用自己的控制台令牌签发一次性令牌 → A 带令牌重新提交；
- 错误提示按稳定 `reason` 分支，`reason` 缺失时只从 `msg` 前缀提取稳定码，不按中文 `msg` 猜业务。

## 基线

- base：`origin/master`（`e86c18263bcf2d6e4305fcb969319c54adad13dc`）
- 工作分支：`trae/agent-b0301322aa545046`
- 未推送、未开 PR。

## 改动文件

| 文件 | 改动 |
| --- | --- |
| `rcs-runtime/web/console/static/assets/pages/takeover.js` | 占位页重写为可用页（列表/详情/三动作/双人确认/错误码/倒计时） |
| `rcs-runtime/web/console/static/assets/api.js` | 新增 `consoleActionApi.recoverTakeover`（`POST /console/takeovers/{takeoverId}/recover`） |
| `rcs-runtime/web/console/static/assets/roles.js` | 补 `takeover.recover` 权限码（原仅有 create/confirm） |

未引入 npm、未新增构建流程；样式全部复用 `styles.css` 现有类（`card` / `table.data` / `badge` / `kv` / `notice` / `flow` / `field` / `checkline` / `form-error` / `overlay` / `drawer` 等）。

## 后端路由与字段依据

以仓库现有实现为准，未新造接口：

| 方法 | 路径 | 依据 |
| --- | --- | --- |
| GET | `/api/v1/sites/{siteId}/console/tasks/{taskId}` | `internal/api/console_read.go`，`task.read`，返回 `TaskDetailView.summary` |
| GET | `/api/v1/sites/{siteId}/console/tasks/{taskId}/takeovers` | `internal/api/takeover_read.go`，`task.read`，返回 `{taskId, items[]}` |
| POST | `/api/v1/sites/{siteId}/console/takeovers` | `internal/api/console_write.go`，`takeover.create`，body `{operationId, taskId, reason?, forced?, confirmationToken?}` |
| POST | `/api/v1/sites/{siteId}/console/takeovers/{takeoverId}/confirm` | `internal/api/console_write.go`，`takeover.confirm`，body `{operationId, confirmNote?}` |
| POST | `/api/v1/sites/{siteId}/console/takeovers/{takeoverId}/recover` | `internal/api/console_write.go`，`takeover.recover`，body `{operationId, forceNote, evidenceRefs?, expectedTaskVersion?, confirmationToken?}` |
| POST | `/api/v1/sites/{siteId}/console/task-action-tokens` | `internal/api/console_write.go`，body `{operationId, action, targetKind, targetId}` |

字段口径：

- 工单列表的 `issuedBy / issuedAt / expiresAt` 来自 `internal/core/takeover_read.go` 对创建时消费令牌的回填，仅 FORCED 工单有；页面明确标注「有效期指双人确认令牌窗口，不是工单有效期」。
- 写响应 `TakeoverView`（`proto rcs/v1/console.proto`）不含 `issuedBy/expiresAt/confirmedAt`，所以创建/确认/恢复成功后页面重新调用按任务查询，以只读结果为准（确认后重查）。
- `TakeoverView` 的 `forced=false`、空字符串等零值在 protojson 中会省略，页面按缺省值展示。

## 使能矩阵（与服务端拒绝码对齐）

| 动作 | 前端可用条件 | 双人确认 | 主要拒绝码 |
| --- | --- | --- | --- |
| 创建 `takeover.create` | 任务非终态；无 PENDING/ACKNOWLEDGED 工单；站点开启在途控制 | FORCED 需要；ASSIST 单人实名 | `ACTION_ACCESS_DENIED` / `TASK_NOT_FOUND` / `TASK_STATE_CONFLICT` / `TAKEOVER_ALREADY_OPEN` / `TAKEOVER_DISABLED` / `DUAL_CONFIRMATION_*` |
| 确认 `takeover.confirm` | 工单 `state=PENDING` | 不需要（单人实名 + 审计） | `ACTION_ACCESS_DENIED` / `TAKEOVER_NOT_FOUND` / `TAKEOVER_STATE_CONFLICT` / `TAKEOVER_DISABLED` |
| 恢复 `takeover.recover` | `kind=FORCED ∧ state=ACKNOWLEDGED`；任务非终态/非对账/非取消处理中；`forceNote` 去空白 ≥ 8 | 恒需（令牌 + 第二操作者） | `TAKEOVER_NOT_ACKNOWLEDGED` / `FORCED_RECOVERY_NOT_APPLICABLE` / `FORCED_RECOVERY_DISABLED` / `FORCE_NOTE_REQUIRED` / `FREEZE_INFLIGHT_PENDING` / `TASK_VERSION_CONFLICT` / `TASK_STATE_CONFLICT` / `TASK_IN_RECONCILIATION` |

说明：前端置灰只做提前提示，最终判定仍在 rcs-core；即使本地角色预设缺少动作码，页面仍允许提交，用于拿到真实的 `403 ACTION_ACCESS_DENIED` 证据。

## 错误码独立文案

页面按 `err.reason` 优先判定；`reason` 缺失时用 `codeOf(err.msg)` 取 `CODE:` 前缀，不读中文正文。已覆盖：

- 权限/站点/身份：`ACTION_ACCESS_DENIED`、`SITE_ACCESS_DENIED`、`UNAUTHORIZED`、`CONSOLE_DISABLED`、`AUTH_STORE_UNAVAILABLE`；
- 依赖/站点态：`DEPENDENCY_UNAVAILABLE`、`NOT_PRODUCER`、`SITE_NOT_READY`；
- 任务/工单：`TASK_NOT_FOUND`、`TAKEOVER_NOT_FOUND`、`TAKEOVER_DISABLED`、`TAKEOVER_STATE_CONFLICT`、`TAKEOVER_ALREADY_OPEN`、`TAKEOVER_NOT_ACKNOWLEDGED`；
- 双人确认：`DUAL_CONFIRMATION_REQUIRED`、`DUAL_CONFIRMATION_INVALID`、`DUAL_CONFIRMATION_NOT_REQUIRED`；
- 强制恢复：`FORCED_RECOVERY_NOT_APPLICABLE`、`FORCED_RECOVERY_DISABLED`、`FORCE_NOTE_REQUIRED`、`FREEZE_INFLIGHT_PENDING`、`VEHICLE_REBOUND`、`AUTHORIZATION_EXPIRED`、`BINDING_VERSION_CHANGED`、`RESOURCE_PROTECTED`；
- 状态/版本：`TASK_STATE_CONFLICT`、`TASK_IN_RECONCILIATION`、`TASK_VERSION_CONFLICT`、`VERSION_CONFLICT`；
- 只读查询：`CONSOLE_TAKEOVER_READ_DISABLED`、`CONSOLE_TAKEOVER_READ_FAILED`；
- 报文/存储/传输：`INVALID_REQUEST`、`PAYLOAD_OVERRIDE_FORBIDDEN`、`IDEMPOTENCY_CONFLICT`、`UNKNOWN_TASK_ACTION`、`STORE_*`、`RESOURCE_EXHAUSTED`、`UNIMPLEMENTED`、`BAD_BODY`、`NETWORK`、`NOT_CONFIGURED`。

未收录码会原样展示稳定码并提示按 `requestId` 追查，不做模糊翻译。

## 验证

1. `node --check`：控制台全部 18 个 JS 文件通过，见 `node-check.txt`。
2. headless Chrome（`/opt/google/chrome/chrome --headless=new`）：
   - 本地 mock 服务按真实响应形状返回：
     - 任务详情为 protojson 风格（零值省略）；
     - 工单列表为 `takeover_read.go` 的 struct JSON（`issuedBy/expiresAt/confirmedBy` 等可为 null）；
     - 写响应为 `TaskActionReply` 形状；
     - 409/403/503/404 错误信封为 `{code, msg, reason?, requestId}`。
   - 覆盖：列表与过滤、详情抽屉、倒计时递减、三个动作按钮使能、现场确认后重查、FORCED 创建双人确认、强制恢复双人确认、`ACTION_ACCESS_DENIED`、`DUAL_CONFIRMATION_INVALID`、`CONSOLE_TAKEOVER_READ_DISABLED`、`TASK_NOT_FOUND`、未输入任务号。
   - 结果：**36 passed / 0 failed**，见 `evidence/headless-results.json`、`evidence/headless-run.log`。

证据截图（`evidence/`）：

- `01-takeover-list.png`：列表、过滤、倒计时、使能矩阵与置灰原因
- `02-takeover-detail.png`：详情抽屉（签发人/有效期/确认人）
- `03-confirm-recheck.png`：现场确认后重查
- `04-create-dual-confirm.png`：A 发起 → B 签发 → A 提交后创建成功并重查
- `05-recover-dual-confirm.png`：强制恢复成功、SETTLED 重查
- `06-error-access-denied.png`：`ACTION_ACCESS_DENIED`
- `07-error-dual-invalid.png`：`DUAL_CONFIRMATION_INVALID`
- `08-error-read-disabled.png`：`CONSOLE_TAKEOVER_READ_DISABLED`
- `09-error-task-not-found.png`：`TASK_NOT_FOUND`
- `10-empty-task.png`：未输入任务号

复现脚本：`tools/takeover-mock-server.js`、`tools/takeover-headless-test.js`。

## 遗留风险与建议

1. 服务端没有站点级工单列表/单工单 GET，页面必须先输入 taskId；后续若有列表接口，可在当前列表卡上直接替换数据源。
2. 双人确认要求第二操作者把「自己的控制台令牌」输入当前浏览器；这是既有 actions.js 的同一交互口径，令牌只在弹窗内存中使用，不写 sessionStorage。若后续支持 B 端在自己的会话签发、A 端粘贴令牌，需要新增短时令牌传递契约。
3. 前端角色预设只影响提示，不替代 `console_grants`；`takeover.recover` 已补进权限码表，但除管理员外的角色预设未授予该码，是否授予由产品/权限管理决定。
4. 任务详情页仍保留旧的「双人确认只限三类」文案（本次未改该页）；如需统一口径，可另开文档/文案修正。
