# 证据索引（master `bb806fe`）

- 被测提交：`bb806fe4e1f0c8d199b2122ab224a63415ad12fa`
- 采集时间：2026-12-22 13:30–13:36（UTC+08:00）
- 断言：真环境 74 条 / fixture 回归 203 条 / 契约锚点 13 条 / fixture 补采 25 条 —— **失败 0**
- 结论文档：[report.md](report.md)；全量哈希：[SHA256SUMS](SHA256SUMS)

## 目录

| 目录/文件 | 内容 | 对应 A23 取证点 |
| --- | --- | --- |
| `live/` | 整页 3 张（运维/调度员/403）、`meta--*.png` 读取时间与 requestId、七卡分卡图 14 张、`manifest.json`、`run.log` | A23-2/3/4/6/8 |
| `live/responses/` | `production-state` 响应原文（含 `x-request-id` 与完整 body，3 份） | A23-4/6/8 |
| `routes/` | 六条只读路由响应原文 + 响应头（`*.json` / `*.hdr` / `headers.txt`） | A23-6（G-16 路线组） |
| `denied/` | 403 三件套之审计行、访问日志行、`summary.txt` | A23-4（越权可追） |
| `db/` | 生产状态/代次/策略/租约/降级授权/授权/任务计数快照 | A23-5/9（库内一致） |
| `gates/` | 门禁文件 SHA-256 与权限位（`0600`）、`fence-evidence.json` 缺失说明 | A23-3/5 |
| `fixture/` | `c8/c9/c10` 三条 #36 口径用例的截图与响应（25 条断言） | A23-2（write 派生三态） |
| `dev/contract-anchors.txt` | 契约取数锚点复检（文件哈希 + 三级标题锚点 + gates 整句） | DEV-5 / DEV-6 |

## DEV-5 / DEV-6 结论（已修正）

| 编号 | 结论 | 证据 |
| --- | --- | --- |
| DEV-5 | **撤回「契约缺失 §9.2」**。write 派生是三级标题 `### 9.2 写入态（write）派生`（契约第 447 行，挂在 `## 9.` 第 352 行下）。上一轮用 `^## 9.2` 匹配，且工作区 HEAD 在 `trae/*` 分支（该文件 478 行旧版），两点共同导致误判 | `dev/contract-anchors.txt` 第 0–1 组；契约 `bb806fe` 版本 530 行、SHA-256 `c70987500e637d625f70ca2091cb4d9143a2a4adbabe3c673826221fb66d47c9`、blob `41b7fb43a3` |
| DEV-6 | **撤回「契约未定义 gates 读失败」**。`gates` 确实不在 `unavailableBlocks` 枚举列，但同一行整句写明「照常完整下发并各带 `error`，只登记一次 `blockErrors[block=gates]`，不列入 `unavailableBlocks`」，断言改为匹配该整句 | `dev/contract-anchors.txt` 第 2 组（枚举列不含 `gates` 作为事实保留） |
| DEV-7 | **新增**：契约 §9.1/§9.2 规定 `gates[].error` 非空 → `write=UNKNOWN`，而 `writeState()` 只看 `blockErrors[].block=gates`；`fixture` 的 `c9` 实测 `write=OPEN` | `fixture/shots/c9-gates-unavailable-only.png`、`fixture/manifest.json` |

## 复现

```bash
./collect-a23.sh                     # 真环境采集（服务需先按 report.md §1 拉起）
./check-contract-anchors.sh bb806fe  # 契约锚点复检
REF=bb806fe ./run-a23.sh --only=c8-write-dispatch-denied,c9-gates-unavailable-only,c10-gates-block-error
```
