# 控制台分支最终版（e481e434）PostgreSQL 17.12 发布前确认报告

- 执行日期：2026-12-19（Asia/Shanghai）
- 验证分支：`origin/trae/agent-558c2fa24b0a4853` = `e481e434d5da4d2f1690bff0d2a6a70d4d65e9cf`（已核对一致）
- 方式：临时 worktree 只读验证；**未改代码、未提交、未 push**（worktree `git status` 为空）
- 结论：**可发布**。迁移 `0018→0022` 在 PG 17.12 逐条成功且可重复执行；console/migrate 集成、ha、全量 `go test ./...` 全部通过、零 SKIP；0022 的表/索引/bytea/advisory lock 在 17.12 行为符合预期。唯一一次 e2e 波动经两次重跑排除，与数据库版本无关（见第 7 节）。

## 1. 分支与环境

| 项 | 实际值 |
| --- | --- |
| 目标分支 | `origin/trae/agent-558c2fa24b0a4853` |
| 分支 tip | `e481e434d5da4d2f1690bff0d2a6a70d4d65e9cf` |
| 临时 worktree | `/tmp/rcs-final-e481e43`（detached，验证后已删除） |
| Go | go1.27.5（go.mod 要求，GOTOOLCHAIN 自动切换） |
| Node / npm | v22.23.4 / 10.9.9 |
| PG 生产口径 | `PostgreSQL 17.12`，`server_version_num = 170012` |
| PG 实例 | 外部实例 `postgres://postgres:postgres@127.0.0.1:55432/postgres`，数据目录 `/tmp/rcs-pg17-external` |
| PG 二进制来源 | embedded-postgres v1.31.0 固定 `17.12.0`（Maven `embedded-postgres-binaries-linux-amd64:17.12.0`） |
| 对照口径 | embedded-postgres `16.4.0`（进程内）+ 外部 16.4（端口 55433） |

说明：`origin` 的 fetch refspec 只映射 `master`，普通 `git fetch origin` 不会拉取该分支；本次用显式 refspec `git fetch origin refs/heads/trae/agent-558c2fa24b0a4853:refs/remotes/origin/trae/agent-558c2fa24b0a4853` 拉取后再建 worktree。前置 `bash scripts/build-web.sh` 通过（6.0s，产物 `web/map-editor/dist` 未入库）。

## 2. 迁移执行（PG 17.12）

先建空库 `rcs_final_probe`，跑 `0001–0017` 到"存量生产库"状态，再按 `0018 → 0019 → 0020 → 0021 → 0022` 逐条追加（每次 `cmd/migrate -dir` 指向分阶段目录），全部成功：

| 顺序 | 迁移 | applied_at | checksum 前缀 |
| --- | --- | --- | --- |
| 基线 | 0001–0017（17 条） | — | — |
| 1 | 0018_policy_config_operations.sql | 2026-12-19 23:06:24.333 | 5285e723cd66 |
| 2 | 0019_site_epoch_ha.sql | 2026-12-19 23:06:27.411 | 2efea1aead65 |
| 3 | 0020_site_epoch_scheduling_writes.sql | 2026-12-19 23:06:30.437 | 90fcf2304af5 |
| 4 | 0021_degraded_grant_protection_level.sql | 2026-12-19 23:06:33.451 | 674090926140 |
| 5 | 0022_console_ops.sql | 2026-12-19 23:06:36.454 | e1d7da9f7bfb |

- `rcs_meta.schema_migrations` 最终 core 22 条、map 5 条，记录完整、无重复。
- 幂等：全量 `cmd/migrate -domain core` 连续重跑 2 次、`-domain map` 重跑 2 次均返回成功且无 DDL 报错，记录数保持 core 22 / map 5，checksum 不变；再单独重跑一次 core 仍为 22。
- 升级路径等价于生产"已有 0021 的库补 0022"：分阶段目录保留旧记录，只追加新文件。

## 3. 0022 对象与 17.12 行为专项

| 检查项 | 结果 |
| --- | --- |
| 新增表 | `console_grants`、`console_operations`、`console_confirmation_tokens`、`callback_resend_operations`、`evidence_exports`、`dispatch_reevaluations` 6 张全部存在 |
| outbox 新列 | `manual_resend_count integer NOT NULL DEFAULT 0`、`last_http_status integer`、`last_error_code text` 均按要求建立 |
| `evidence_exports.artifact` | `bytea`；写入 `decode('00ff10','hex')` 后回读 `octet_length=3`、`encode(...,'hex')='00ff10'`，含 `0x00` 字节无损，`sha256` 可算 |
| 索引 | 9 个索引 `indisvalid/indisready` 全为 true；3 个部分索引谓词正确：`console_grants_lookup_idx … WHERE enabled`、`evidence_exports_expiry_idx … WHERE state IN ('READY','FAILED')`、`dispatch_reevaluations_active_idx … WHERE state IN ('PENDING','RUNNING')` |
| 活跃唯一部分索引语义 | 同 `(site_id,target_type,target_id)` 第二条 `PENDING` 插入报 `SQLSTATE 23505 duplicate key … dispatch_reevaluations_active_idx`；将首条改为 `SATISFIED` 后同目标 `PENDING` 可正常插入（谓词范围正确） |
| advisory lock（Q11 导出并发上限） | 17.12 实测：A 事务持锁 `true`，B 同键 `pg_try_advisory_xact_lock` 返回 `false`，A 提交后 B 同键返回 `true`；事务级锁随提交释放 |
| 锁键跨版本一致性 | `hashtext('rcs-console-export:site-1')` 在 17.12 与 16.4 均为 `1007821840`，滚动升级新旧二进制锁键不漂移 |

## 4. 测试结果（PG 17.12）

| 批次 | 命令（均带 `RCS_TEST_PG_URL` 指向 17.12） | 结果 | 耗时 |
| --- | --- | --- | --- |
| console/migrate 集成 | `go test ./tests/integration -run 'TestConsole\|TestMigrate' -v` | 24/24 PASS（19 Console + 5 Migrate），0 SKIP | 13.656s |
| 双机接管 | `go test ./tests/ha -v` | 8/8 PASS，0 SKIP | 10.120s |
| 集成全量 | `go test ./tests/integration -v` | 179/179 PASS，0 SKIP | 106.215s |
| 端到端 | `go test ./tests/e2e -v`（首轮）/ 重跑 1 / 重跑 2 | 7 项：首轮 6 PASS+1 FAIL（见第 7 节）；重跑 2 次 7/7 PASS | 50.099s / 50.286s |
| 全量 | `go test ./...` | EXIT=0，0 FAIL、0 SKIP；integration 108.422s、e2e 51.125s、ha 13.519s、contract 0.035s | 约 2 分钟 |

关键用例：`TestMigrateAdd0020ToExistingDatabase`（存量库补 0020）、`TestMigrateEmptyInit`、`TestMigrateUpgradeSample`、`TestMigrateDraftDocumentByteaUpgrade`、`TestMigrateNoPartialCommit`，以及 Console Q9（重投幂等/一次性令牌）、Q10（授权与越权）、Q11（证据导出并发上限/并发突发/制品摘要）、Q12（派发门禁复核）全部通过。

## 5. 静态门禁与可复现性

| 检查 | 结果 | 耗时 |
| --- | --- | --- |
| `gofmt -l`（全部已跟踪 `.go`） | 无输出 | — |
| `go vet ./...` | 通过 | 13.55s |
| `go build ./...` | 通过 | 10.06s |
| `bash scripts/check-generated.sh` | 通过：生成代码逐字节一致；前端两次构建哈希一致 `2c77487ef321…b7436` | 3.77s |

注：生成插件须用 go.mod 指定的 Go 1.27.5 构建（本次已确认 `protoc-gen-go` 构建版本为 go1.27.5）；用默认 go1.25.1 构建会在 oneof 注释插入空 `//` 行导致误报，与仓库代码无关。

## 6. 与 embedded 16.4 的差异

| 批次 | PG 17.12 | 16.4（embedded / 外部） | 差异 |
| --- | --- | --- | --- |
| console/migrate 集成 | 24 PASS / 0 SKIP，13.66s | 24 PASS / 0 SKIP，21.23s（embedded） | 用例与结果一致 |
| 集成全量 | 179 PASS / 0 SKIP，106.22s | 179 PASS / 0 SKIP，129.51s（embedded） | 一致 |
| ha | 8 PASS / 0 SKIP，10.12s | 8 PASS / 0 SKIP，18.78s（embedded） | 一致 |
| e2e | 7 PASS（重跑），50.1/50.3s | 7 PASS，51.44s（外部 16.4） | 一致 |
| 全量 `go test ./...` | EXIT=0，integration 108.42s / e2e 51.13s / ha 13.52s | EXIT=0，integration 135.19s / e2e 54.19s / ha 17.08s | 结果一致；17.12 单次耗时略低，属运行波动，非行为差异 |
| 迁移 | core 22 + map 5，0018–0022 | 同样 22 + 5（16.4 全量集成内部真实迁移） | 一致 |
| advisory lock 键 | `hashtext=1007821840` | 同值 | 一致 |

未发现任何 PG 版本相关的 SQL 语义差异、索引/bytea 行为差异或需要适配的写法。

## 7. 失败项与波动说明

- 唯一失败：2026-12-19 首轮 e2e `TestFourVehicleConcurrentScenarios/XQE201` 的 3 个子场景（丢回执、重复状态、乱序旧帧）超时 10s，报 "丢回执场景动作未执行 / 重复状态未按预期翻倍: 0 条 / 乱序场景未产生迟到状态"；同轮其它 3 台车全部通过，失败断言均与 MQTT/仿真时序相关，不涉及数据库。
- 判定为环境负载导致的偶发：该轮 e2e 总耗时 82.8s（正常约 50s），随后同 PG 17.12 连续重跑 2 次均 7/7 通过（50.1s、50.3s），16.4 对照轮也 7/7 通过。
- 除该次波动外：无 FAIL、无 SKIP；迁移无回滚/部分提交。

## 8. 发布证据清单

1. 分支 tip 核对：`origin/trae/agent-558c2fa24b0a4853` = `e481e434d5da4d2f1690bff0d2a6a70d4d65e9cf`。
2. PG 17.12 上 `0018→0022` 逐条 applied_at 记录（第 2 节表），checksum 齐全，`0022_console_ops.sql` = `e1d7da9f7bfb9fad26ce67b53de1239d`。
3. 幂等证据：core 全量重跑 2 次 + 单次复跑、map 重跑 2 次均成功，记录数 core 22 / map 5 不变。
4. 0022 对象证据：6 表 + 3 outbox 列 + 9 个有效索引（含 3 个部分索引）+ bytea 往返 + 唯一部分索引 23505 + advisory lock 互斥/释放/跨版本同键。
5. 测试证据：17.12 上 console/migrate 24 PASS、ha 8 PASS、集成全量 179 PASS 0 SKIP、e2e 重跑 2 次 7 PASS、`go test ./...` EXIT=0。
6. 静态门禁：gofmt 干净、vet/build 通过、check-generated 通过。
7. 代码零改动：worktree `git status` 为空，未提交、未 push。

## 9. 证据日志

- `/tmp/final-itest-console-pg1712.log`、`/tmp/final-itest-full-pg1712.log`、`/tmp/final-hatest-pg1712.log`
- `/tmp/final-e2e-pg1712.log`（首轮失败）、`/tmp/final-e2e-pg1712-rerun1.log`、`/tmp/final-e2e-pg1712-rerun2.log`
- `/tmp/final-gotest-all-pg1712.log`
- 16.4 对照：`/tmp/final-itest-console-pg164.log`、`/tmp/final-itest-full-pg164.log`、`/tmp/final-hatest-pg164.log`、`/tmp/final-e2e-pg164.log`、`/tmp/final-gotest-all-pg164.log`
- `/tmp/pg17-final.log`、`/tmp/pg164-final.log`（实例 `version()` 与 READY 标记）

临时目录日志随环境回收，关键结论与数值已固化在本报告。
