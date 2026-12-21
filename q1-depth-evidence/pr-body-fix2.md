# Q1 测试深度补齐：帧级时序、释放再授权与四配置矩阵

只新增测试，不改生产代码。分支 `test/q1-depth-gaps`，tip `675a3ae1a4531d78d7138ca7a932278e9e5c605d`，基于 `origin/master` = `07cd8a4b2009c9e8b5bdccab06e8f13ccd1ad92f`（`8682a84` + 修正提交 `6e262ec` + 修正提交 `675a3ae`）。

## 新增用例（8 顶层 / 18 子例）

| 验收项 | 文件:行 | 用例 | 断言要点 |
| --- | --- | --- | --- |
| R02-S3 | `rcs-runtime/tests/integration/q1_depth_r02s3_frame_timing_test.go:63` | `TestQ1ACCR02S3FrameTimingRevisionMismatch` | 同一段连续两帧：旧 hash 帧（`0f1e2d3c4b5a6978`）保持 `EXECUTION_UNKNOWN` 且 faults 含 `MAP_REVISION_MISMATCH`；新 hash 帧（`a1b2c3d4e5f60718`）才判段 SUCCEEDED；顺序敏感 |
| R03-00 | `rcs-runtime/tests/e2e/q1_depth_r0300_release_reauth_e2e_test.go:84` | `TestSixServiceReleaseReauthorizationE2E` | 三态断言 + 授权组合：**证据释放** = 预约 `state=RELEASED`、`released_at` 非空、`released_by_evidence ∈ {position-departed, occupancy=clear, never-entered}`（实测 `never-entered`）、`protection_reason`/`protected_since` 均为 NULL；窄道水位归零且授权父行 `state=RELEASED`（版本 2→3）；容量归零后第二台车重新持有窄道授权（父行回到派发态 `RESERVED`，版本 3→4）并真实下发推进（任务 state=5）；SQL 只读不造 |
| R03-00 | `rcs-runtime/tests/ha/q1_depth_r0303_stale_epoch_release_test.go:179` | `TestQ1ACCR0300ReleaseEvidenceStates`（2 子例） | 另两态：**未获证据**（车辆离线 + 设施从未上报）= 行仍在占用态 `OCCUPIED`、`protection_reason` 非空（实测 `NO_DEPARTURE_EVIDENCE`）、`protected_since` 非空、`released_at`/`released_by_evidence` 均为 NULL、容量水位不降；**非证据释放（超窗撤销）** = `state=RELEASED`、`released_at` 非空且 `released_by_evidence IS NULL`（撤销不得伪造离开证据） |
| R03-03 | `rcs-runtime/tests/ha/q1_depth_r0303_stale_epoch_release_test.go:42` | `TestQ1ACCR0303OldEpochReleaseFenced` | 旧代次调用释放被 `STALE_EPOCH` 栅栏拒绝；预约/授权/任务/outbox 零业务行写入，并断言释放审计三列零写（`released_by_evidence`/`protection_reason` 均为空、`released_at` 为空），父行 `state`/版本不变 |
| R04-04 | `rcs-runtime/tests/integration/q1_depth_r0404_matrix_test.go:130` | `TestQ1ACCR0404FourConditionMatrix`（5 子例） | 车型不匹配 + 边通行不含 + 错 topic + 工位 `mapId` 缺失并列，与四个单因素对照均 `REJECTED_BEFORE_SEND`、零外发、零 `send_attempts`；拒绝码分别点名 `NO_AUTHORIZED_SEGMENT` / `DEVICE_NOT_CONFIGURED` / 能力 pick / `POSE_GEOMETRY_UNAVAILABLE` |
| R08-01 | `rcs-runtime/tests/integration/q1_depth_r0801_permit_test.go:66` | `TestQ1ACCR0801PermitMissingOrUnreachable`（3 子例） | 许可缺 `permittedUntil`（窗口为负）/ 不可达 / 过期：零报文、转对账台账、任务不 FAILED、`result_state≠failed` |
| R08-02 | `rcs-runtime/tests/integration/q1_depth_r0802_pause_fence_test.go:43` | `TestQ1ACCR0802PauseBlocksPublishAndDuplicateTerminal` | 暂停期间 MQTT 零发布、零 attempt；RESUME 后恰发 1 次；并发两次终态只生效一次（`task_version` 仅 +1、WMS `finished` 仅 1 条） |
| R08-04 | `rcs-runtime/tests/ha/q1_depth_r0804_config_reject_test.go:125` | `TestQ1ACCR0804ConfigRejectsWithoutResend`（4 子例） | 缺 epoch / 时钟偏差为负 / 租约 0 / 设备未登记，均为配置类拒绝（`InvalidArgument`/`FailedPrecondition`），零 attempt、零 `SendCommand`、不落「结果未知」因而**不触发重发** |

子例分布：R04-04 = 5，R08-04 = 4，R08-01 = 3，R03-00（HA 三态）= 2，其余各 1，合计 **18**。

## 变异验证（6/7，临时改动均 `git checkout -- .` 放弃，未提交）

| 变异点 | 变红的用例与失败信息 |
| --- | --- |
| 去掉 `normalize` 中 mapRevision 比对 | R02-S3：「旧版本帧不得判段成功，实际 SUCCEEDED」 |
| 去掉 `CompleteTaskExecution` 的 `commitFenceTx` | R03-03：「旧代次释放必须被栅栏拒绝，实际成功」 |
| 去掉 `RegisterSendAttempt` 的 `expires_at` 校验 | R08-01 / 窗口为负：「PERMIT_EXPIRED」 |
| 去掉终态幂等守卫 | R08-02：「task_version 只应 +1」 |
| enforce 下缺代次放行 | R08-04 / 缺 epoch：「应落代次拒绝台账（含 dispatchEpoch）」 |
| 去掉边 `machine_type` 过滤 | R04-04 / 边通行不含：「拒绝原因应点名 NO_AUTHORIZED_SEGMENT」 |

R03-00 的变异验证需要整套 e2e 重跑，本轮未做；其余六项已覆盖判别力。

## 套件结果（PostgreSQL 17.12 实跑）

| 套件 | 结果 | 耗时 | FAIL | SKIP |
| --- | --- | --- | --- | --- |
| `go test ./internal/...` | exit 0 | — | 0 | 0 |
| 全量 `./tests/integration/` | exit 0 | 230.9s | 0 | 0 |
| e2e `-run 'TestSixService'`（`RCS_E2E_RELEASE_GATE=1`） | exit 0 | 125s | 0 | **0** |
| `./tests/ha/` | exit 0 | 20.6s | 0 | 0 |

另：`gofmt -l` 对新增文件无输出；`go vet ./...` exit 0。

## 修正提交 `6e262ec`（占用权威口径纠正，本轮复跑）

只改测试断言口径：R03-00/R03-03 改按「`resource_reservations.{state, released_at}` + `resource_authorizations.state`」组合断言，删除对 `released_by_evidence` 的依赖；不触碰生产代码。
（**该前提经架构复核实为错误**：三列确实存在且在生效，已由 `675a3ae` 正式补回，见下一节。）

| 套件 | 结果 | 耗时 | PASS | FAIL | SKIP |
| --- | --- | --- | --- | --- | --- |
| R03-00 `-run 'TestSixServiceReleaseReauthorizationE2E' -v ./tests/e2e/` | exit 0 | 53s（用例 45.6s） | 1 | 0 | 0 |
| `./tests/ha/` | exit 0 | 30s（测试 20.1s） | 16 | 0 | 0 |
| 全量 `./tests/integration/` | exit 0 | 249s（测试 230.6s） | 261 | 0 | 0 |

日志：`q1-depth-evidence/fix-r0300-e2e.log`、`fix-ha.log`、`fix-integration.log`；`gofmt -l` 对改动文件无输出。

## 修正提交 `675a3ae`（释放审计三列正式补回，本轮复跑）

架构复核确认 `released_by_evidence` **确实存在且在生效**：`migrations/core/0025_occupancy_protection.sql:20-22` 三列纯 add-only（`protection_reason`/`protected_since`/`released_by_evidence`）；`worker_store.go` 的 `releaseReservation` 在释放语句里同写 `state='RELEASED'`、`released_at=now()`、`released_by_evidence=$3` 并清空保护两列，未获证据时只写 `protection_reason`（不释放）。本轮把三态断言正式补回，并删除注释中「不假定该列存在」的表述；只改测试。

| 套件 | 结果 | 耗时 | PASS | FAIL | SKIP |
| --- | --- | --- | --- | --- | --- |
| R03-00 `-run 'TestSixServiceReleaseReauthorizationE2E' -v ./tests/e2e/`（`RCS_E2E_RELEASE_GATE=1`） | exit 0 | 53s（用例 44.5s） | 1 | 0 | **0** |
| `./tests/ha/` | exit 0 | 28s（测试 20.5s） | 17 | 0 | **0** |

日志：`q1-depth-evidence/fix2-r0300-e2e.log`、`fix2-ha.log`；`gofmt -l tests/` 无输出、`go vet ./tests/e2e/ ./tests/ha/` exit 0。新增子例实测取值：未获证据 `protection_reason=NO_DEPARTURE_EVIDENCE` 且行仍 `OCCUPIED`；超窗撤销 `state=RELEASED` 而 `released_by_evidence` 为空。

## 观察（不阻塞，建议后续确认）

1. **无 `resource_occupancy` 表**：站点级物理占用的权威在 `rcs_core.resource_authorizations.state`（`OCCUPIED`/`UNKNOWN`/`FROZEN`）；`rcs_core.resource_reservations` 是任务级许可，并承载释放审计三列 `protection_reason` / `protected_since` / `released_by_evidence`（迁移 `0025` 纯 add-only，add-only 不做数据回填）。
   R03-00 因此按「三列取值 + `resource_authorizations.state`」组合断言：证据释放必须 `released_by_evidence` 属三要素且保护两列被清空，未获证据只落 `protection_reason`、未证据撤销（超窗）`released_by_evidence IS NULL`。
   （实测：释放后父行 `state=RELEASED` 且版本递增；不是 `UNKNOWN`。）
2. **适配器不拒绝「许可缺 `permittedUntil`」**：`internal/vda5050/adapter.go` 仅在 `until != nil` 时校验，窗口缺失会放行（依赖核心登记期兜底）。R08-01 因此改由核心登记门禁 + 窗口过期两处取证，未伪造绿色。
   **待后端实现**：适配器补拒绝码 `PERMIT_WINDOW_MISSING`（当前无此码）。
3. **R08-02 短暂停语义**：PAUSE 只接受等待态（READY）任务；恢复后需调度重新派车才发令。用例按真实链路补了「恢复后解绑 → 重派」。
4. **许可不可达时快速重试**：约 1.2s 内产生 20+ 次 `send_attempts`（每 tick 新 attempt），无失败终态但**无退避**，建议核查限流/退避策略。
   **待后端实现**：许可不可达需退避（失败计数 + 指数退避，不得每 tick 新建 attempt）。
5. **R08-01 待后端修复后追加零发布断言**：上面两条后端项（`PERMIT_WINDOW_MISSING` 拒绝码、许可不可达退避）落地后，R08-01 需补「零 MQTT 报文」的发布侧断言，本轮未伪造绿色。

## 复跑命令

```bash
export RCS_TEST_PG_URL='postgres://postgres@127.0.0.1:55437/postgres?sslmode=disable'
cd rcs-runtime
go test ./internal/...
go test ./tests/integration/
RCS_E2E_RELEASE_GATE=1 go test -run 'TestSixService' -v ./tests/e2e/
go test ./tests/ha/
```
