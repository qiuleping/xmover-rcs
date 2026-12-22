# fix(q1): 段末判定与订单编译共用同一车辆位置快照

## 1. 判定结论

**这是真实缺陷，不是观察窗过紧；但缺陷位置与日志里给出的根因不同。**

- CI 日志里的「根因 worker.go:1585 的段末判定只覆盖 stepPartial=true」是 `TestQ1NegStallNoRecompileAtSegmentEnd`
  自带诊断文案（断言失败时固定打印），**与代码实际不符**：`segmentEndReached` 按段行 `to_node` 判定，
  不区分 partial 与末段，末段（`stepPartial=false`）本来就命中。
- 真实缺陷：**段末判定与订单编译各自读一次车辆位置**（`segmentEndReached` 与
  `robotOrderForIntent` 各调一次 `vehiclePosition`）。车辆恰好在本轮走到段末时，判定读到起点 A、
  编单读到段末 B，同一订单键被编译成不同内容，撞 `SEGMENT_AUTHORIZATION_IMMUTABLE`。
  该交错窗口是亚毫秒级 —— CI 全量套件负载下命中 **1 次**（与日志「拒绝 1 次」完全吻合），单跑几乎命中不到。
- 因此处理方式是**改实现 + 补断言**，没有放大阈值、没有放宽任何断言（1500ms 观察窗、零拒绝、零新增外发全部保留）。

## 2. 证据链

| # | 证据 | 结果 |
| --- | --- | --- |
| 1 | `git diff d6d3e9d HEAD -- rcs-runtime/internal/core rcs-runtime/tests/integration` | 空 ⇒ 失败基线 `d6d3e9d`（Merge PR #45）与我修复前的代码逐字节相同，本地可复现 |
| 2 | 段末闸门是否漏末段：读 `segmentEndReached` | 只按 `to_node` 比较车辆位置，**无** `stepPartial` 过滤，末段已覆盖 ⇒ 日志根因不成立 |
| 3 | 反证闸门是否真的起作用：临时把 `if atEnd` 改成 `if atEnd && false` 跑原用例 | 断言失败，**拒绝 76 次**（每个 20ms tick 一次）。若 CI 基线真缺末段闸门，日志应是 ~70 次而不是 1 次 ⇒ CI 的 1 次另有原因 |
| 4 | 定位真实窗口：新增 `TestQ1NegStallNoRecompileUnderPoseJitter`（A/B 位姿 5ms 交替，把「判定读 A → 编单读 B」的窗口放大） | 修复前 **3/3 稳定红，拒绝 1/2/3 次**，与 CI 的「1 次」同一形态 |
| 5 | 修复后同用例 | 20/20 绿，拒绝 0 次 |

补充：同 run 的 `WARN stalled segment recovered ... stalledSeconds=0.315516 timeoutSeconds=0.3` 来自
`TestQ1StalledSegmentRecoveredAndRedispatched`（partial 段停摆恢复正例），是阈值 300ms 到了就该恢复的
**预期行为**，不是抖动；该用例本轮 20/20 绿。

## 3. 改动

| 文件 | 改动 |
| --- | --- |
| `rcs-runtime/internal/core/worker.go` | `driveIntent` 每轮只为机器人意图取一次车辆位置快照，同时供段末判定与订单编译使用；`segmentEndReached` 改为接收该快照（不再自己读位置） |
| `rcs-runtime/internal/core/order.go` | `robotOrderForIntent` 改为接收调用方传入的起点快照，去掉函数内第二次 `vehiclePosition` |
| `rcs-runtime/tests/integration/q1_neg_stall_last_segment_test.go` | 新增 `TestQ1NegStallNoRecompileUnderPoseJitter` 回归（位姿抖动放大交错窗口，断言零 `SEGMENT_AUTHORIZATION_IMMUTABLE`、零新增外发、段授权行唯一）；修正过时的「只覆盖 stepPartial」结论与失败文案 |
| `rcs-runtime/doc/00代码描述.md` | worker.go 条目补记「段末闸门与订单编译共用同一位置快照」约束 |

核心逻辑：`driveIntent` 取一次 `vehiclePosition` → 传给 `segmentEndReached`（判定）与
`robotOrderForIntent`（编单）。快照唯一后，「判定已到段末」与「按起点编单」不可能落在不同位置，
同一订单键内容不再变化；不可变护栏退回兜底角色，正常路径不再触发。

## 4. 验证

环境：本沙箱无 Docker，使用仓库内置 `embedded-postgres`（真实 PostgreSQL 16.4 进程）；CI 用的是
compose 的 PostgreSQL 17.12，版本略有差异，但均走真实 SQL 与真实事务。

- `go test -count=20 -v -run 'TestQ1NegStall|TestQ1StalledSegmentRecoveredAndRedispatched' ./tests/integration/`
  → **80 PASS / 0 FAIL**（4 个用例 × 20 次，169.088s）：
  - `TestQ1NegStallNoRecompileAtSegmentEnd` 20/20
  - `TestQ1NegStallNoRecompileUnderPoseJitter` 20/20（修复前 3/3 红）
  - `TestQ1NegStallRecoverySkipsLastSegment` 20/20
  - `TestQ1StalledSegmentRecoveredAndRedispatched` 20/20
- 全量集成套件 `go test -count=1 ./tests/integration/...` → **ok 303.226s**
- `go test ./...` → **EXIT=0**（含 `tests/integration` 311.749s、`tests/e2e` 19.390s、`tests/ha` 36.753s、`tests/contract`）
- `gofmt -l`（改动文件）无输出；`go vet ./...` 通过；`go build ./cmd/...` 通过；
  `go test ./internal/core/...` 通过

## 5. 兼容性、回滚与风险

- 无接口/契约/迁移变更，不改 proto，不改数据表；`order_authorization` 行内容与顺序不变。
- 行为差异：机器人意图在无 `commandID` 时也会多读一次车辆快照（原先只在编单时读），每 tick 多一次
  `device_states` 点查，量级可忽略；定位缺失/过期的处理语义不变（仍走 `POSITION_UNKNOWN` 拒绝）。
- 回滚：`git revert` 单个 commit 即可，无数据修复成本。
- 遗留风险：`recoverStalledSegment` 仍自行读一次位置（停摆恢复判定，不参与编单），与本缺陷无关，
  未一并改动，避免扩大改动面。

## 6. 交付信息

- 分支：`fix/q1-segment-end-single-snapshot`
- head SHA：`9fef8e6`（父提交 `244a94a`，即失败基线之后的 master 快照）
- 关联：Q1 段停摆恢复（契约 §11.19 / Q-23）、发令与执行证据（D13-1）；契约文本未变（本次只让实现与
  §11.19「已下发且已到段末的段不重编译」一致），`rcs-architecture/` 无改动
- bundle：`q1-stall-fix.bundle`（`244a94a..fix/q1-segment-end-single-snapshot`）
- patch：`0001-q1-segment-end-single-snapshot.patch`
- 验证日志：`q1-stall-count20.log`、`integration-full.log`、`go-test-all.log`
