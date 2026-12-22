# 任务详情「第二段现场确认」改真查询（对接 PR #73 只读路由）

日期：2026-12-22 ｜ 角色：前端 ｜ 状态：源码改动已本地验证，**未提交、未推送**

## 1. 结论

任务详情处置区的「未收尾接管工单」不再读本机 `localStorage`，改为按 taskId 调
`GET /api/v1/sites/{siteId}/console/tasks/{taskId}/takeovers`（PR #73，`task.read`）。
刷新页面、换人进入、换终端都能看到同一份服务端工单事实；签发人、有效期倒计时、
确认人与确认时间全部来自响应字段。403 / 404 / 503 各给独立文案，不再静默失败。
四动作使能矩阵与双人确认流程一行未改，只替换数据来源。

## 2. 前置确认：origin/master 已含 #73

```
$ git log --oneline -1 origin/master
ac0614d Merge pull request #73 from qiuleping/feat/d23-d24-takeover-query

$ git ls-tree -r origin/master --name-only | grep -i takeover
rcs-runtime/internal/api/takeover_read.go
rcs-runtime/internal/core/takeover_read.go
rcs-runtime/migrations/core/0034_manual_takeovers.sql
rcs-runtime/tests/integration/d23d24_takeover_query_test.go
rcs-runtime/web/console/static/assets/pages/takeover.js
```

工作分支基于含 #73 的 master，本次只在工作区改文件，未 `git add`/`commit`/`push`。

## 3. 改动范围（3 个文件，均为原生 JS，无构建步骤）

| 文件 | 改动 |
| --- | --- |
| `rcs-runtime/web/console/static/assets/api.js` | `consoleReadApi.taskTakeovers(taskId)` 新只读端点；`explain()` 补 `CONSOLE_TAKEOVER_READ_DISABLED` / `CONSOLE_TAKEOVER_READ_FAILED` 两条稳定码说明 |
| `rcs-runtime/web/console/static/assets/pages/task-detail.js` | 处置区工单卡改服务端查询：加载态 → 表格（签发人 / 有效期倒计时 / 确认人+确认时间）→ 空态 / 403 / 404 / 503 错误态；`mount` 内独立 `loadTakeovers()`、1 s 倒计时定时器、确认后随 `loadDetail` 重新查询；接口映射面板补该 GET |
| `rcs-runtime/web/console/static/assets/actions.js` | `openTakeoverConfirm` 增可选 `takeover` 行参数（弹窗展示类型/状态/创建人/签发人/有效期/货物位置/原因）；删除本机 `localStorage` 工单表（`rememberTakeover` / `localTakeovers` / `rcs-console-takeovers`） |

关键位置：
- `api.js#L229` `taskTakeovers`
- `task-detail.js#L282` 工单卡插槽；`#L300-L437` 渲染与错误文案；`#L704-L760` 查询与倒计时；`#L811-L821` 现场确认按钮委托
- `actions.js#L916` `openTakeoverConfirm` 新签名

## 4. 字段与展示口径

| 响应字段 | 界面 |
| --- | --- |
| `takeoverId` / `createdBy` | 工单号列（第二行「谁创建」） |
| `kind` / `forced` / `cargoId` / `positionNode` | 类型列：`FORCED` 强制接管、`ASSIST` 常规协助、`CARGO_DROP` 载货取消开单；`forced=true` 单独标注；有货物时显示 `cargoId @ positionNode` |
| `state` | 状态列：`PENDING`（待现场确认，可点「现场确认」）/ `ACKNOWLEDGED`（已确认，第三段走任务恢复） |
| `issuedBy` | 签发人列；`null` 显示「无令牌（常规协助）」 |
| `issuedAt` / `expiresAt` | 有效期列：签发时刻 + `剩 mm:ss` 倒计时，到点变「已过期」 |
| `confirmedBy` / `confirmedAt` | 确认人 / 确认时间列；未确认显示「未确认」 |
| `createdAt` | 创建时间列 |

口径说明（写进卡片脚注，避免误读）：
- **只列未收尾工单**：`PENDING` / `ACKNOWLEDGED`；`SETTLED` / `CANCELED` 不展示，只给一行「另有 N 张已收尾工单」计数。
- **有效期是历史信息**：`expiresAt` 来自创建时消费的双人确认令牌，只用于追溯当时的授权窗口，
  **工单本身不会因该时间失效**，所以倒计时到点不会置灰「现场确认」按钮（不改原有使能矩阵）。

## 5. 错误文案矩阵（不静默）

| 场景 | 识别 | 标题 | 关键文案 |
| --- | --- | --- | --- |
| 403 缺 `task.read` | `status=403`，`reason=ACTION_ACCESS_DENIED` | 无权限查询接管工单（403） | 令牌缺少 `task.read`，去 `console_grants` 补授权；本条查询未读取、未写入任何工单 |
| 403 站点不符 | `reason=SITE_ACCESS_DENIED` | 无权限查询接管工单（403） | 令牌站点与路径站点不一致，接入层拒绝，未读取工单 |
| 404 | `reason=TASK_NOT_FOUND` | 任务不存在，无法查询工单（404） | 不返回工单列表，页面也不伪造空列表 |
| 503 环境未开启 | `reason=CONSOLE_TAKEOVER_READ_DISABLED` | 本环境未开启接管查询（503） | 服务端未配置 `RCS_CONSOLE_TAKEOVER_DSN`；其它只读子块与接管写入口不受影响，需运维配只读 DSN |
| 503 其它依赖 | 其余 503 | 接管查询依赖暂不可用（503） | 站点非生产/核心不可达属临时故障，不展示推测数据 |
| 未发出请求 | `status=0` | 接管工单查询未发出 | 缺站点/令牌或网络不可达 |

每种错误都带 `HTTP 状态 · reason · requestId` 与「重试查询」按钮；失败只降级这张卡，
任务概要/步骤/载荷/交接等子块照常展示。注：服务端 503 会把 `msg` 统一替换成通用文案
（`internal/api/admin.go` 的 `safeUnavailableMessage`），所以前端按 `reason` 判定，不靠 `msg`。

## 6. 明确未改的部分

- 四动作使能矩阵（`actionRows`：取消/暂停/恢复/改派 + 发起接管）、阶段判定 `stageOf` 未动。
- 双人确认流程（`openDualConfirm`、`task-action-tokens`、`DUAL_CONFIRMATION_*` 处理）未动。
- 接管创建/现场确认两条写路由与回执弹窗逻辑未动（仅确认弹窗多显示服务端已查到的工单行）。
- 未新增依赖、未新增文件、未改 Go/proto/迁移；`web/map-editor` 与构建脚本未触碰。

## 7. 验证

1. **语法**：`node --check` 全量通过（18 个模块，含改动 3 个），见 `evidence/node-check.txt`。
2. **真实渲染联调**（本机 Chrome 157 headless + CDP，静态服务 + 按真实信封形状的 mock API），
   逐场景读 DOM 文本，见 `evidence/evidence-scenarios.txt`：
   - 正常：2 张未收尾（FORCED/PENDING 带签发人 bob、倒计时；ASSIST/ACKNOWLEDGED 带确认人 carol + 确认时间），
     另 1 张 SETTLED 只计数不展示。
   - 倒计时：`剩 07:29 → 剩 07:27`（2 s 实测递减）。
   - 现场确认弹窗：显示类型/状态、创建人、签发人、令牌有效期、货物位置、发起原因。
   - 确认后刷新：回执弹窗 →「刷新任务详情」→ 列表重新查询，工单转 `ACKNOWLEDGED`、确认人/时间来自服务端。
   - 空态 / 403 / 404 / 503（`CONSOLE_TAKEOVER_READ_DISABLED`）/ 503（`DEPENDENCY_UNAVAILABLE`）文案各自独立。
3. 截图：`evidence/ev-pending.png`（PENDING 行有「现场确认」）、`evidence/ev-503.png`、`evidence/ev-empty.png`。
4. 全程无 JS 控制台异常/报错输出（脚本已监听 `Runtime.exceptionThrown` 与 `console.error`）。

## 8. 风险与遗留

- **未接真库联调**：验证用的是按 #73 响应形状构造的 mock（含 `null` 字段），未连真实 PostgreSQL；
  建议测试工程师在配了 `RCS_CONSOLE_TAKEOVER_DSN` 的环境跑一遍创建 → 查询 → 确认 → 再查询。
- 若 `RCS_CONSOLE_TAKEOVER_DSN` 未配置，本卡固定 503 文案（预期行为）；同环境下任务其它子块正常。
- 老版本遗留的本机键 `rcs-console-takeovers` 已不再读写，残留在用户浏览器里无功能影响，可按需清理。
- 「人工接管」独立页面（`pages/takeover.js`）仍是 V1.1 缺口页，本次未接只读查询（不在本任务范围）。
- 每次切换「包含载荷」都会重拉任务详情，工单卡随之重新查询一次（沿用既有 `loadDetail` 流程）。

## 9. 集成与回滚

- 集成：把 `bundle/web/...` 三个文件覆盖回仓库同路径（或应用 `bundle/console-takeover-query.patch`）；
  控制台是源码即产物（`go:embed`，无 npm/无打包），无需构建步骤。
- 回滚：`git checkout -- rcs-runtime/web/console/static/assets`（三文件均为前端源码改动，无迁移/接口/生成物影响）。
- 按团队约定，本改动涉及代码但未推送；需要时再走 PR。
