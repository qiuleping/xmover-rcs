# Q1 分支 `fix/q1-p0` 独立复核报告（R02/R03/R04/R05/R08）

- 复核对象：远端分支 `origin/fix/q1-p0`，tip `87730e0`（单提交，父提交 `d2673e6`）。
- 基线：`master` @ `d2673e6`；红灯基线 `origin/test/q0-t0-red` @ `b99b9af`。
- 复核性质：只做验证，未修改任何生产代码，未 push。
- 复核时间：2026-12-21（Asia/Shanghai）。

---

## 0. 结论摘要

| 问题 | 结论 |
| --- | --- |
| 分支是否存在 | **存在**。远端 `refs/heads/fix/q1-p0` = `87730e00eda3…`，`git merge-base --is-ancestor d2673e6 fix/q1-p0` 成立 |
| 7 条断言是否放宽 | **未放宽**（6 条 T0 用例 + 1 条既有断言纠正）。R04 断言改写有实证支持，见 §2、§3 |
| 后端自测 | **通过**，且在 **PostgreSQL 17.12** 实跑（integration 130.5s / ha 18.4s / e2e 69.6s / contract 0.03s 全 ok，0 skip） |
| 门禁 | gofmt / go vet / go build / semantic-lint / coverage / G2 / G3 **通过**；`check-generated.sh` **失败但与 master 完全一致（非 Q1 引入）**；`baseline-race.sh` 本环境**无法执行**（无 gcc/cgo） |
| 迁移 0023–0026 | 顺序、执行器幂等、SQL 级幂等、数据修正、CHECK、回滚 **通过**；0026 重复执行会累加备份行（P3） |
| 生成物 | `internal/gen/rcsv1` 与 `scripts/rcs-v1.pb` 与 master **逐字节一致**，未手改 |
| 可开 PR | **可以**（建议附带 §7 的 P2 条件） |
| 可进入验收放行 | **暂不建议**：`check-generated.sh` 红灯阻断 CI/B2；R05 的 `enforce` 分支零覆盖且默认 `observe`；0026 越出声明范围 |

---

## 1. 分支与环境事实

```
$ git fetch origin 'refs/heads/fix/q1-p0:refs/remotes/origin/fix/q1-p0' \
                   'refs/heads/test/q0-t0-red:refs/remotes/origin/test/q0-t0-red'
 * [新分支] fix/q1-p0      -> origin/fix/q1-p0
 * [新分支] test/q0-t0-red -> origin/test/q0-t0-red
$ git log --oneline -1 origin/fix/q1-p0
87730e0 fix(q1): 质量审计 P0 修复 R02/R03/R04/R05/R08 并转绿 Q0 T0 红用例
$ git merge-base --is-ancestor d2673e6 origin/fix/q1-p0 && echo YES
YES
```

> 备注（复核方法学）：本仓库 `remote.origin.fetch` 只配置了 `+refs/heads/master:...`，`git fetch --all` 不会带下其它分支，必须显式 fetch。这是我第一次 fetch 看不到分支的原因，不是远端缺分支。

**重要发现（不影响 Q1 结论，但影响红灯基线的可信度）**：`test/q0-t0-red` 与 `master` **没有共同祖先**（`git merge-base --all d2673e6 origin/test/q0-t0-red` 退出码 1；master 是压缩成单根提交 `d2673e6` 的历史）。因此"T0 红灯基线"并不是 master 的直接前置，两分支只能做文件级对比。我改用「把 Q1 的 3 个 T0 测试文件放到 master 代码上跑」来取得真正的"修复前红灯"证据（§3.1），证据更直接。

复跑环境（本任务实际取得的能力）：

| 依赖 | 要求 | 本环境实际情况 |
| --- | --- | --- |
| Go | 1.27.5 | `go1.25.1` + `GOTOOLCHAIN=auto` 自动拉取 1.27.5 模块工具链，构建通过 |
| PostgreSQL | 17.12 | **实跑 17.12**（zonky 制品 `embedded-postgres-binaries-linux-amd64-17.12.0`，`postgres --version` = 17.12） |
| protoc | 25.1 | 自行安装 `protoc 25.1` + `protoc-gen-go v1.34.2` + `protoc-gen-go-grpc 1.6.1` |
| Node | 22 LTS | `v22.23.4`，`scripts/build-web.sh` 产物已生成（`go:embed` 必需） |
| gcc（`-race`） | 需要 cgo | **缺失**，`-race` 无法执行 |

> 集成/HA 测试默认走 `embedded-postgres`，其缺省版本是 **16.4.0**，不是 17.12。因此"默认 `go test ./...` 绿"只代表 PG 16.4；17.12 的结论来自我显式设置 `RCS_TEST_PG_URL` 的复跑。

---

## 2. 断言逐条对比（test/q0-t0-red → fix/q1-p0）

T0 用例实际为 **6 个测试函数**（3 个文件）+ **1 条既有断言纠正**，合计 7 条断言面：

| # | 用例 / 断言 | 文件 | 与 t0-red 的差异 | 是否放宽 | 结论 |
| --- | --- | --- | --- | --- | --- |
| 1 | T0-01 R04 订单只来自授权路径 | `tests/integration/q0_t0_01_order_authenticity_test.go` | 仅改伪边判定：`strings.HasPrefix(edgeId,"E-")` → `!registered[edgeId]`（调度图登记边集合）；其余 4 类断言（授权边白名单、禁节点 C、节点序列 [A B]、目标坐标非 0,0）逐字未动 | **否**（见 §3 四象限） | PASS |
| 2 | T0-01 R02 缺证据不得判成功 | 同上 | 无差异（逐字相同） | 否 | PASS |
| 3 | T0-02 R03 无离开证据不释放 | `tests/integration/q0_t0_02_occupancy_resend_test.go` | **整个文件与 t0-red 逐字节相同**（`diff` 无输出） | 否 | PASS |
| 4 | T0-02 R05 无去重不重发 | 同上 | 同上（逐字节相同） | 否 | PASS |
| 5 | T0-05 R06 当前代次放行一次 | `tests/ha/q0_t0_05_epoch_fence_test.go` | 仅**新增夹具**：登记授权边 `E-A-P01`、新增 `reportPositionedState` 上报带位姿快照；断言（rejects=0、permits=1、无"缺少 dispatchEpoch"台账）未改 | 否 | PASS |
| 6 | T0-05 R08 旧代次终态零写 | 同上 | 断言未改（拒绝、非 SUCCEEDED、无 finished 回传） | 否 | PASS |
| 7 | `TestInferExecutionState`（既有断言纠正） | `internal/vda5050/vda5050_test.go` | `SUCCEEDED` → `UNKNOWN`（停车无证据不得成功），符合 PA §8「先纠正再新增」 | 否，**收紧** | PASS |

补充核查：

- 3 个 T0 文件内**没有** `t.Skip`（不存在用跳过掩盖红灯）。
- Q1 **未删除任何测试文件**：`comm` 比对 master 与 Q1 的 `tests/**/*_test.go` 清单，删除集合为空，新增仅上述 3 个 T0 文件。
- `go.mod` / `go.sum` 未改动。

---

## 3. R04 断言改写：能否捕获原始 bug（实证）

### 3.1 修复前红灯（把 Q1 的 T0 测试放到 **master 代码**上跑）

6 条用例全部失败，且失败点正是各用例的目标断言（`q1-review-evidence/RED-master-new.log`）：

```
R04：订单出现调度图未登记的伪边 "E-A-C"（禁止构造 E-起终点）
R04：订单包含未授权边 "E-A-C"（仅授权 E-A-B）
R04：订单包含未授权目标节点 C，节点=[A C]
R04：订单节点应为 [A B]，实际 [A C]
R04：目标节点坐标被默认成 0,0: mapId:"map-lab"
R02：缺少终点/边/动作证据时不得判成功，期望 UNKNOWN，实际 EXECUTION_SUCCEEDED
R03：任务失败后无离开证据，RZ-1 预约必须保持 OCCUPIED/UNKNOWN，实际 "RELEASED"
R03：RZ-1 容量必须继续保持占用 1，实际有效预约 0
R03：无离开证据时资源父行不得置 RELEASED
R05：去重能力未签收且结果未知时禁止重发，实际 SendCommand 次数=1
R05：未知结果不得登记第二次发送尝试，实际 2 次
R06：enforce 下当前代次发令被拒 1 次，期望 0 次
R08：代次已推进到 2，旧主提交终态必须被栅栏拒绝，实际成功
R08：旧主不得写 WMS finished 回传，实际 1 条
```

### 3.2 四象限矩阵（临时回退 R04 修复，仅在 /tmp 副本中，未留任何改动）

| 代码状态 | 旧断言（`E-` 前缀） | 新断言（调度图登记边集合） |
| --- | --- | --- |
| **修复后** | **FAIL**（`R04：订单出现伪边 "E-A-B"`）——合法授权边被误杀 | **PASS** |
| **回退修复（原始 bug）** | FAIL（`E-A-C`） | **FAIL**（`R04：订单出现调度图未登记的伪边 "E-A-C"` + 另外 3 条） |

证据：`q1-review-evidence/C-fixed-old.log`、`A-fixed-new.log`、`B-buggy-new.log`、`D-buggy-old.log`。

**判定**：
1. 新断言**能捕获原始 bug**（缺陷形态 `E-起终点` 伪边 → 未登记集合 → 命中），与旧断言在捕获能力上等价；
2. 旧断言在修复后仍然失败——因为本夹具唯一合法授权边的 ID 就是 `E-A-B`，前缀判断与"只发授权边"自相矛盾，**任何正确实现都无法通过**，这是测试缺陷而非安全语义；
3. 新断言比旧断言**多覆盖**"非 `E-` 前缀但未登记的边"，不存在被放宽的安全语义；
4. **残余盲区（可接受但应记录）**：若缺陷实现伪造出的边 ID 恰好等于某条真实登记边 ID，该子断言不会命中；此场景仍会被同用例的 `authorizedEdges` 白名单与节点集合断言兜住。

---

## 4. 五项缺陷的独立验证

| 项 | 独立验证方式 | 结果 | 关键证据 |
| --- | --- | --- | --- |
| **R02** 空证据 → `EXECUTION_UNKNOWN` | 代码核对 + 真实 MQTT 入站用例（AGV-NEG 只发 `driving=false`、`actionStates=[]`），并核对协议层无开关分流 | **PASS**。`inferOrderState` 依次要求：订单匹配→失败态优先→期望终点序号已声明且 `lastNodeSequenceId ≥ 期望`→已释放边全在 `edgeStates(released)`→动作全 `FINISHED`→位姿新鲜且地图/终点节点匹配；任一不满足返回 UNKNOWN。`normalize.go:262-341` | `internal/vda5050/normalize.go:262-341`、A-fixed-new.log |
| **R03** 未知占用不提前释放 | 真 PG 事务用例（V-1 在 RZ-1 置 OCCUPIED → `CompleteTaskExecution(succeeded=false)`）断言预约仍 OCCUPIED/UNKNOWN、`activeReservationsOn=1`、父行未 RELEASED；并核对 `settleOccupancy` 逐行判定 | **PASS**。`RESERVED`→直接释放；成功收敛→`task-terminal-evidence`；失败/取消→仅 `occupancy=clear` 才释放，否则写 `protection_reason`（`DEPARTURE_UNPROVEN`/`OCCUPANCY_UNKNOWN`）并保留行 | `internal/core/worker_store.go:267-360`、A-fixed-new.log |
| **R04** 未授权路径拒绝 | 消息级：只登记 A→B、目标 C，断言订单不含 C、边只能 `E-A-B`；另做 §3.2 回退矩阵；代码核对 `nextAuthorizedHop` 只沿有向边 BFS，取不到即 `NO_AUTHORIZED_SEGMENT` 拒绝，起点定位未知/过期/无地图/0 坐标 → `START_POSITION_UNKNOWN`/`POSITION_UNKNOWN` | **PASS** | `internal/core/order.go:112-240`、B/C 矩阵日志 |
| **R05** 无去重不重发 | `noDedupRobotAdapter`（`CanDeduplicate=false`）+ 适配器重启不认识命令 + 宽限期已过，观察 600ms 断言 `SendCommand=0`、`send_attempts=1`；代码核对 `reconcilePendingIntent` 在 `adapterUnknown` 时先查 `deviceDedupCapability`，`!query || !dedup` 时**两种模式都不重发** | **PASS（安全底线）**，但 `enforce` 分支零覆盖，见缺陷 P2-1 | `internal/core/worker.go:885-910`、A-fixed-new.log |
| **R08** 旧代次终态零写 | 真 PG + HA：`EnsureSiteEpoch(timeline 2)` 推进代次后用 `WithRequestEpoch(g=1)` 调 `CompleteTaskExecution`，断言返回错误、任务非 SUCCEEDED、outbox 无 finished；并核对无显式代次时 `resolveEpochFenceTx` 仍用「本进程 guard 代次 vs 库内 current 代次」拒绝旧主 | **PASS**。另有 `requireLeaseTx` 前置；拒绝台账在事务回滚后补写（避免连接池自锁） | `internal/core/worker_store.go:182-201`、`internal/core/site_epoch.go:782-834`、A-fixed-new.log |

针对题目指出的第二处偏离（`orderContractMode` 的边界）核实结论：**属实**。`inferOrderState`（协议层成功判定）完全不含模式判断，无条件收紧；`orderContractMode` 只出现在 `reconcilePendingIntent` 的 `adapterUnknown` 分支，影响"是否登记冻结结果并转对账（enforce）"还是"仅记录判定（observe）"，**两者都不重发**。

---

## 5. 迁移 0023–0026 核查（PG 17.12 实跑）

证据：`q1-review-evidence/migrations-pg17.log`

| 检查项 | 结果 | 说明 |
| --- | --- | --- |
| 顺序 | **PASS** | 执行器按文件名排序，`rcs_meta.schema_migrations` 记录顺序为 …0023→0024→0025→0026 |
| 执行器幂等 | **PASS** | 二次执行按 `domain+name` 跳过；每个迁移与版本记录同事务，失败整体回滚 |
| SQL 级幂等 | **PASS** | 0023 `ADD COLUMN IF NOT EXISTS`；0024 `CREATE TABLE/INDEX IF NOT EXISTS`；0025 `ADD COLUMN IF NOT EXISTS` + `COALESCE` 回填（重跑不覆盖） |
| 0026 数据修正 | **PASS** | 脏行 `predecessor_type='task' + batch_id + task_id=''` 被修正为 `batch`；备份先写 `task_dependencies_bak_0026` |
| 0026 CHECK | **PASS** | `predecessor_type='bogus'` 被拒；现网代码只写 `'task'`（`internal/core/store.go:431`），兼容 |
| 回滚 | **PASS** | 文档所述"删约束 + 备份回写 + 删备份表"可执行（脚本幂等由 `IF EXISTS` 保证） |
| 数据兼容 | **PASS（有前提）** | 0023/0025 只加可空列，旧二进制忽略即旧语义；0024 为新表；**0026 会加 CHECK 约束**，旧二进制若写入 `task/batch` 以外取值将失败（当前代码不会） |
| 生成物未手改 | **PASS** | `diff -r internal/gen/rcsv1` 与 master **完全一致**；`cmp scripts/rcs-v1.pb` 一致 |
| 文档登记 | **PASS** | 4 个迁移、6 个 gates 脚本、3 个 T0 用例均已登记 `rcs-runtime/doc/00代码描述.md` |

---

## 6. 门禁与套件复跑结果

| 项 | 命令 | 结果 |
| --- | --- | --- |
| gofmt | `gofmt -l $(git ls-files '*.go')` | **PASS**（无输出） |
| go vet | `go vet ./...` | **PASS** |
| go build | `go build ./...`、`go build ./cmd/...` | **PASS**（需先 `scripts/build-web.sh` 生成 `web/map-editor/dist`，仓库本就不含该产物） |
| `check-generated.sh` | `bash scripts/check-generated.sh` | **FAIL**（退出 1）。差异仅为重新生成文件多出 14 行空注释 `//`；**master 上同样失败且差异内容逐行一致**（`diff <(grep '^[<>]' master.log) <(q1.log)` 无输出）→ 属**已存在的生成物/工具链口径问题，不由 Q1 引入**，但会让 CI 变红 |
| 7 条 T0（6 用例） | `go test -run 'TestQ0T00' ./tests/integration/ ./tests/ha/ -v` | **PASS**（6/6，0.5–1.3s） |
| `go test ./...` | 默认（embedded PG **16.4.0**） | **PASS**（integration 157.3s、ha 23.6s、e2e 22.8s 全 ok，skip=0） |
| PG **17.12** 实跑 | `RCS_TEST_PG_URL=postgres://…:55437/… go test ./tests/integration/ ./tests/ha/ ./tests/e2e/ ./tests/contract/` | **PASS**（130.5s / 18.4s / 69.6s / 0.03s 全 ok） |
| G2（HA 0-skip） | `bash scripts/gates/g2-ha-zero-skip.sh` | **PASS**（packages=1, tests=24, skips=0, fails=0）；embedded PG 与 PG 17.12 两种配置均通过 |
| G3（跨套件 skip 台账） | `bash scripts/gates/g3-skip-ledger.sh` | 不设 `RCS_TEST_PG_URL`：**FAIL**（512 用例中仅 `tests/e2e TestSixServiceClosedLoopE2E` 因"未设置 RCS_TEST_PG_URL"被 skip，按 skip=fail 判负）；设 PG 17.12：**PASS**（skips=2，均属 `internal/maps` 基准夹具，不计入关键门禁） |
| semantic-lint | `bash scripts/gates/baseline-semantic-lint.sh` | **PASS**（当前命中 1 条 = 基线 1 条 = R13，无新增；gofmt/vet 硬门禁通过） |
| coverage | `bash scripts/gates/baseline-coverage.sh` | **PASS**（当前 21.0%，基线 21.0%，下限 20.5%） |
| race | `bash scripts/gates/baseline-race.sh` | **无法执行**：`go: -race requires cgo`，本环境无 `gcc`（`CGO_ENABLED=1` 亦失败）。**未取得该项证据，不能标 PASS** |
| e2e | 见上（PG 17.12） | **PASS** |
| integration / HA | 见上（PG 17.12） | **PASS** |

---

## 7. 缺陷与风险清单（含文件行号）

### P2-1 `enforce` 分支零覆盖 + 默认 `observe`，R05「冻结对账」缺省不生效

- 位置：`internal/core/worker.go:885-910`；`internal/core/worker.go:187-189`（默认 `OrderContractObserve`）；`cmd/rcs-core/main.go:314-319`。
- 事实：全部 T0 用例都未设置 `OrderContractMode`（`grep -rn "OrderContractMode" *_test.go` 无命中），因此只覆盖 `observe` 分支；`enforce` 分支 `freezeUnknownResult` 无任何用例。默认值 `observe` 下，未知结果只写日志、**不登记冻结结果、不转对账**，命令意图长期停在 `attempted`。
- 影响：安全底线（不重发）成立；但"冻结并转对账"这一 R05 期望语义在缺省部署中不可见，且该分支未被测试固定，后续改动可能悄悄破坏。
- 建议：补 1 条 `enforce` 用例（断言 `result_state` 落 unknown / 转对账），并由产品+架构确认默认值是否应为 `enforce`。

### P2-2 `check-generated.sh` 红灯（预存在，阻断 CI 与 B2 门禁）

- 位置：`scripts/check-generated.sh`；差异在 `internal/gen/rcsv1/{core,device,release,workflow}.pb.go` 各文件多 14 行空注释 `//`。
- 事实：master 与 Q1 失败方式与差异内容**逐行一致** ⇒ 非 Q1 引入；Q1 未改动 `internal/gen/rcsv1`、`scripts/rcs-v1.pb`、`rcs-architecture/proto`。
- 影响：GitHub Actions `check-generated` 步骤必红；按 PA §0.7 属"环境缺失/门禁未过"，不能作放行依据。
- 建议：由 Q0/工具链负责人单独修（生成物与新工具链口径对齐），不要塞进 Q1。

### P3-1 T0-05 夹具重复插入同一段 SQL

- 位置：`tests/ha/q0_t0_05_epoch_fence_test.go:58-64` 与 `:66-72`（`INSERT INTO rcs_core.scheduling_graph … E-A-P01` 及其上方注释**完全重复两份**）。
- 影响：因 `ON CONFLICT DO NOTHING` 幂等，功能无影响；属复制粘贴残留，会误导后续维护者以为需要两次登记。

### P3-2 `vda5050.Service.orderContractMode` 只赋值不读取（死字段）

- 位置：`internal/vda5050/adapter.go:124-126`（字段）、`:160-163`（赋值）；全仓 `grep` 无读取点。另有 `internal/vda5050/config.go:71-83` 与 `internal/core/worker.go:107-119` **两份重复的 `ParseOrderContractMode`**。
- 影响：`RCS_ORDER_CONTRACT_MODE` 在 `rcs-vda5050` 进程内解析后无任何作用，易误以为协议层会按模式分流（实际不会，这正是"协议层无条件收紧"的正面结果，但冗余配置项会造成误解）。

### P3-3 0026 备份 INSERT 无幂等保护

- 位置：`migrations/core/0026_dependency_type_fix.sql:19-24`。
- 实测：对同一库重复执行 0026 后 `task_dependencies_bak_0026` 行数 1 → 2。
- 影响：正常升级路径（执行器按名跳过）不触发；仅在人工重放 SQL 时累加备份行。建议加 `WHERE NOT EXISTS` 或先 `TRUNCATE` 语义声明。

### P3-4 0026 越出 Q1 声明范围（R09 数据修正 + 新增 CHECK 约束）

- 位置：`migrations/core/0026_dependency_type_fix.sql`；Q1 声明范围为 R02/R03/R04/R05/R08。
- 影响：给 `task_dependencies` 引入 CHECK 约束属 schema 语义变更，且带"存量脏数据修正"，需要架构/数据负责人确认可回滚窗口与影响面（当前代码只写 `task`，风险低）。

### P3-5 提交信息口径与事实不符（"断言不变"）

- 位置：`87730e0` 提交信息 "测试与门禁" 段落："并入 test/q0-t0-red 的 T0 用例与 scripts/gates 门禁脚本（**断言不变**）"，但同一提交又写"修正 T0-01 伪边断言"。
- 影响：非代码缺陷；交付评审若只读第一条会误判。建议 PR 描述里把 T0-01 断言改写、T0-05 夹具新增显式列为"夹具/断言变更"。

### P3-6 legacy 设备身份校验收紧（行为变化，未见说明）

- 位置：`internal/vda5050/adapter.go:336-358`（`stateBinding` 合成 legacy 绑定）+ `internal/vda5050/gateway/profile.go:494-521`（`ResolveSerial` 要求 `serialNum` 别名显式允许）。
- 事实：旧 `checkInboundIdentity` 对 legacy 设备只要 `serialNum` 与配置序列号**相等**即放行；新路径经 `ResolveSerial`，非 EP 车型未开启别名时**拒绝** `serialNum`-only 报文。属收紧（fail-closed），对标准 VDA 报文无影响，但未在提交说明中提及。

### 说明：不是缺陷但需记录

- 集成/HA 缺省用的是 embedded PostgreSQL **16.4.0**，与 PA §0.4 E3 要求的 17.12 不符；要拿 E3 证据必须显式提供 `RCS_TEST_PG_URL`（本次已补做）。
- `baseline-race.sh` 与 `scripts/gates/*`（G2/G3/coverage/semantic-lint）都是本分支新增的门禁资产，`-race` 在无 gcc 的沙箱不可执行，CI 需保证 runner 有 gcc。

---

## 8. PR / 验收建议

**可开 PR：是。** 分支基于 `d2673e6`、单提交、无删除测试、无生成物改动、`go.mod` 未变、doc 已登记；5 个缺陷修复有红→绿与回退矩阵双重证据，安全语义未被放宽。

**进入验收放行：暂不建议**，需先闭环以下 3 条：

1. `check-generated.sh` 必须转绿（或由架构明确本版本豁免并以书面形式记录），否则 B2 放行材料不完整（PA §0.7-2/§0.5）。
2. R05 的 `enforce` 分支补用例，并由产品+架构确认 `RCS_ORDER_CONTRACT_MODE` 缺省值（当前 `observe` 使"冻结转对账"默认不可见）。
3. `0026`（R09 数据修正 + CHECK 约束）与 Q1 声明范围不符，需架构/数据负责人签字，或从本 PR 拆出。

补证要求（可由我后续执行）：`-race` 需要在有 gcc 的环境补跑；`check-generated` 修复后需在 Q1 上重跑。

**未做**：未 push、未建 PR、未修改任何生产代码；所有回退实验均在 `/tmp` 副本中进行，`fix/q1-p0` 工作树最终 `git status` 干净。

---

## 9. 证据索引

工作目录 `/workspace/xmover-rcs-c8waxzhl/q1-review-evidence/`：

| 文件 | 内容 |
| --- | --- |
| `A-fixed-new.log` | 矩阵 A：修复后 + 新断言 → 6 PASS |
| `B-buggy-new.log` | 矩阵 B：回退 R04 + 新断言 → FAIL（命中 `E-A-C`） |
| `C-fixed-old.log` | 矩阵 C：修复后 + 旧前缀断言 → FAIL（误杀 `E-A-B`） |
| `D-buggy-old.log` | 矩阵 D：回退 R04 + 旧前缀断言 → FAIL |
| `RED-master-new.log` | 修复前红灯：master 代码 + Q1 的 T0 测试 → 6 FAIL |
| `t0-q1-v.log` | Q1 上 6 条 T0 用例逐条 PASS 明细 |
| `gotest-q1.log` | `go test ./...`（embedded PG 16.4.0）全绿 |
| `pg17-suites.log` | PostgreSQL **17.12** 上 integration/ha/e2e/contract 全绿 |
| `g2-pg17.log` / `g3-pg17.log` / `g3.log` | G2 通过；G3 在 PG17 通过、无 PG URL 时因 e2e skip 失败 |
| `coverage.log` / `race.log` | 覆盖率 21.0% 通过；race 因无 cgo 无法执行 |
| `checkgen-q1.log` / `checkgen-master.log` | 生成检查在 Q1 与 master 上同样失败、差异逐行一致 |
| `migrations-pg17.log` | 0023–0026 顺序/幂等/数据修正/CHECK/回滚实测输出 |

关键代码位置（分支 `87730e0`）：

- R04 订单编译与授权：`rcs-runtime/internal/core/order.go:124-227`（`robotOrderForIntent`）、`:342-410`（`outgoingHops`/`reachableNextHops`）
- R02 成功判定：`rcs-runtime/internal/vda5050/normalize.go:275-341`（`inferOrderState`）
- R03 占用结算 / R08 终态栅栏：`rcs-runtime/internal/core/worker_store.go:177-201`、`:273-342`（`settleOccupancy`）
- R05 去重分流：`rcs-runtime/internal/core/worker.go:239-292`（`deviceDedupCapability`/`freezeUnknownResult`）、`:834-910`（`reconcilePendingIntent`）
- 迁移：`rcs-runtime/migrations/core/0023…0026`
- 断言改写及自述理由：`rcs-runtime/tests/integration/q0_t0_01_order_authenticity_test.go:138-156`
