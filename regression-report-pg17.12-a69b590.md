# xmover-rcs master（a69b590）PostgreSQL 17.12 回归报告

- 执行日期：2026-12-19（Asia/Shanghai）
- 验证对象：`origin/master` = `a69b5908b203245c77489caf6c982052ababe008`（Merge PR #9 `fix/d18-ensure-epoch-pool`）
- 方式：只读验证；临时 worktree 检出，未提交、未 push，未改业务代码
- 结论：**通过**。三套真库测试全量通过、零 SKIP；迁移 `0018→0019→0020→0021` 在 PG 17.12 上真实执行；静态门禁全部通过（`check-generated.sh` 首次因本机 Go 工具链选择问题失败，按 go.mod 口径重装生成插件后通过，详见第 6 节）

## 1. 实际环境与版本

| 项 | 实际值 |
| --- | --- |
| master tip | `a69b5908b203245c77489caf6c982052ababe008` |
| 临时 worktree | `/tmp/rcs-regress-a69b590`（detached，验证后已删除） |
| Go | go1.27.5（rcs-runtime/go.mod 要求 1.27.5，GOTOOLCHAIN 自动切换） |
| Node / npm | v22.23.4 / 10.9.9 |
| embedded-postgres | `github.com/fergusstrange/embedded-postgres v1.31.0` |
| PG 二进制来源 | Maven `io.zonky.test.postgres:embedded-postgres-binaries-linux-amd64:17.12.0`，缓存 `/tmp/rcs-embedded-pg-cache-17.12/embedded-postgres-binaries-linux-amd64-17.12.0.txz` |
| 实际 PG 版本（集成/ha） | `PostgreSQL 17.12 on x86_64-pc-linux-gnu`（进程内 embedded-postgres，随机端口 + 临时数据目录） |
| 实际 PG 版本（e2e） | `PostgreSQL 17.12`，外部实例 `postgres://postgres:postgres@127.0.0.1:55432/postgres`，数据目录 `/tmp/rcs-pg17-external`，经 `RCS_TEST_PG_URL` 注入 |
| 对照基线 | 同一代码、embedded-postgres 16.4.0 + 外部 16.4（端口 55433） |

说明：仓库测试引导默认使用 embedded-postgres 的 `V16`（16.4.0）。本次仅在临时 worktree 的测试引导中固定版本并隔离缓存目录（不提交）：

```diff
--- a/rcs-runtime/tests/integration/pg_embedded_test.go
+++ b/rcs-runtime/tests/integration/pg_embedded_test.go
-		cache := filepath.Join(os.TempDir(), "rcs-embedded-pg-cache")
+		cache := filepath.Join(os.TempDir(), "rcs-embedded-pg-cache-17.12")
 		db := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
+			Version(embeddedpostgres.PostgresVersion("17.12.0")).
 			Port(uint32(port)).
```

`tests/ha/pg_test.go` 同样改法（缓存目录 `rcs-embedded-pg-cache-ha-17.12`）。`tests/e2e` 本身只认真库，无法用进程内实例，故按约定注入 `RCS_TEST_PG_URL`。

## 2. 执行步骤

1. `git fetch origin`；确认 `origin/master` = `a69b5908b2…`；
2. `git worktree add /tmp/rcs-regress-a69b590 origin/master --detach`；
3. `bash scripts/build-web.sh`：`npm ci`（87 包）+ `vue-tsc --noEmit` + `vite build` 成功，产出 `web/map-editor/dist`（`index.html` 0.45 kB、CSS 12.01 kB、JS 214.16 kB），耗时约 6.0s；产物未入库；
4. 固定 embedded-postgres 17.12.0 并隔离缓存；另起外部 PG 17.12 供 e2e；
5. 依次执行集成、ha、e2e、静态门禁；
6. 同代码复跑 16.4 基线做差异对照。

## 3. 测试结果（PG 17.12）

| 批次 | 命令 | 结果 | 耗时 | SKIP |
| --- | --- | --- | --- | --- |
| 集成 | `go test ./tests/integration -count=1` | 160/160 PASS | 96.412s | 0 |
| 双机接管 | `go test ./tests/ha -count=1` | 8/8 PASS | 16.080s | 0 |
| 端到端 | `RCS_TEST_PG_URL=…55432 go test ./tests/e2e -count=1` | 7/7 PASS | 52.046s | 0 |

`tests/ha` 8 项逐条通过（零 SKIP）：D18-06 幂等代次分配 5.83s、D18-12 提交响应丢失 0.48s、D18-14 降级授权到期 2.17s、D18-15 审批与门禁矩阵 5.74s、D18-16 旧代次拒绝 0.43s、D18-17 断连后结果未知 0.44s、D18-18 Outbox 旧租约确认 0.42s、D18-19 设备重连旧会话 0.43s。

全部用例均连真 PostgreSQL 执行（进程内启动日志可见 `starting PostgreSQL 17.12`），无任何 `embedded-postgres 启动失败…跳过` 或 `未设置 RCS_TEST_PG_URL…跳过` 记录。

## 4. 迁移执行情况（PG 17.12）

在独立空库 `rcs_migrate_probe` 上执行 `cmd/migrate -domain core`（4.46s）与 `-domain map`（3.18s），查询 `rcs_meta.schema_migrations`：

- `server_version = 17.12`，`server_version_num = 170012`；
- core 域 21 条迁移全部落库，含 `0018_policy_config_operations.sql`、`0019_site_epoch_ha.sql`、`0020_site_epoch_scheduling_writes.sql`、`0021_degraded_grant_protection_level.sql`；
- map 域 5 条迁移全部落库（`0001_init` → `0005_draft_documents_bytea`）。

集成套件内部亦按用例建一次性临时库并跑真实 core+map 迁移，等价覆盖 `0018→0021` 的 DDL 在 PG 17.12 上可执行、可重复。

## 5. 静态门禁

| 检查 | 结果 | 耗时 |
| --- | --- | --- |
| `gofmt -l`（全部已跟踪 `.go`，含 `internal/gen`） | 无输出（干净） | — |
| `go vet ./...` | 通过 | 12.42s |
| `go build ./...` | 通过 | 10.29s |
| `bash scripts/check-generated.sh` | 通过（生成代码逐字节一致；前端两次构建哈希一致 `2c77487ef321…b7436`） | 3.75s |

## 6. 失败与跳过

- 测试套件：无失败、无跳过。
- `check-generated.sh` 首次运行失败，差异仅为 oneof 注释块多出空 `//` 行（6 处，如 `workflow.pb.go` 中 `// Types that are assignable to Intent:` 与 `*EvaluateNextStepReply_Action` 之间）。原因定位为本机默认 `go` 是 1.25.1，`go install` 生成的 `protoc-gen-go v1.34.2` 由 1.25.1 编译，其 go/format 文档注释格式化会插入空注释行；改用与 go.mod 一致的 `GOTOOLCHAIN=go1.27.5` 重装 `protoc-gen-go v1.34.2` / `protoc-gen-go-grpc 1.6.1` 后，`check-generated.sh` 通过。属**环境工具链选择问题，非仓库缺陷**；CI 用 `setup-go` 按 go.mod 安装 Go 1.27.5，不受影响。
- `web/map-editor/dist` 为构建产物，未入库（已确认 `git status` 无除测试引导外的改动，验证后 worktree 已删除）。

## 7. 与 16.4 口径的差异

同一提交、同一命令、仅 PG 版本不同（16.4.0）：

| 批次 | 17.12 | 16.4 | 差异 |
| --- | --- | --- | --- |
| integration | 160 PASS / 0 SKIP，96.41s | 160 PASS / 0 SKIP，117.35s | 用例集与结果一致；耗时差异属单次运行波动 |
| ha | 8 PASS / 0 SKIP，16.08s | 8 PASS / 0 SKIP，18.52s | 一致 |
| e2e | 7 PASS / 0 SKIP，52.05s | 7 PASS / 0 SKIP，51.09s | 一致 |
| 迁移 | core 21 + map 5，含 0018–0021 | core 21 + map 5，含 0018–0021 | 一致 |

结论：PG 17.12 与 16.4 在本提交上行为一致，未发现版本相关失败、语义变化或需要适配的 SQL；现有迁移与查询在 17.12 无告警性错误。

## 8. 遗留风险与建议

1. 测试引导里 PG 版本仍是硬编码默认 16.4，无法通过环境变量选择版本；建议增加 `RCS_TEST_PG_VERSION` 之类的开关（默认保持 16.4），让 17.x 回归可复现，而不必改测试代码。
2. `check-generated.sh` 对生成插件所用 Go 版本敏感（go/format 注释格式化差异）。建议 CI 或文档明确「插件必须用 go.mod 指定的 Go 版本构建」，或在脚本内打印插件构建 Go 版本以便排障。
3. 本次为单次执行，e2e/ha 含并发与故障注入场景，偶发失败需以多次重跑确认；本次未观察到 flake。
4. 未覆盖项：`scripts/test-integration.sh` / `test-e2e.sh` 的 Docker Compose 健康门禁（本环境无 Docker daemon），本次以真 PG 直连方式等价覆盖数据库侧；Redis 相关能力当前代码未接入，不涉及。

## 9. 证据文件

- `/tmp/itest-pg1712.log`、`/tmp/hatest-pg1712.log`、`/tmp/e2etest-pg1712.log`（17.12 全量 `-v` 日志）
- `/tmp/itest-pg164.log`、`/tmp/hatest-pg164.log`、`/tmp/e2etest-pg164.log`（16.4 基线日志）
- `/tmp/pg17boot/run.log`、`/tmp/pg164.log`（外部实例 `version()` 输出与 READY 标记）

以上日志位于临时目录，随环境回收；关键结论已固化在本报告。
