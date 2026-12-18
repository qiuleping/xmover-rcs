# Pacemaker + Corosync + STONITH 与 Stolon Keeper 技术对比

> 2026-12-15。面向 Ubuntu 24.04、PostgreSQL 17 的 RCS 自有部署。现场有两台业务服务器，目前无独立仲裁节点。本文件说明技术选型和验证要求，实施基线见 [04 高可用与故障切换](04高可用与故障切换.md)。

## 1. 两套方案各管什么

| 对象 | 解决的问题 | 最终控制的资源 |
| --- | --- | --- |
| Pacemaker + Corosync + STONITH | 成员故障后，先确定节点能否继续运行生产资源，再按依赖关系接管 | 可把 PG 主备、VIP、入口和调度启动/停止纳入同一资源编排。Redis、MQTT 和 Dapr 仍需分别定义恢复行为。 |
| Stolon Keeper | 在本机管理一个 PostgreSQL 实例，按 Stolon 集群状态收敛到主库或备库角色 | PG 实例和持久数据目录。完整数据库 HA 还依赖 Sentinel、Proxy 和具备多数派的集群状态存储。 |

**比较对象为整套 Pacemaker 集群与整套 Stolon。** Keeper 属于 Stolon 的数据库执行层，其职责接近 Pacemaker 中针对 PostgreSQL 的资源代理。以下 Keeper 指 [RCS-2000 评估](04高可用与故障切换.md) 中的 Stolon Keeper。 [Ubuntu HA 架构](https://ubuntu.com/server/docs/explanation/intro-to/high-availability/) · [Stolon 架构](https://github.com/sorintlab/stolon/blob/master/doc/architecture.md)

## 2. Pacemaker + Corosync + STONITH

### 2.1 组件与角色

| 组件 | 职责 | RCS 中的用法 |
| --- | --- | --- |
| Corosync | 集群通信、成员视图和投票。节点离开成员视图后，集群据此重新评估资源位置 | A/B 使用可测的业务或独立集群通信链路。可以配置两节点模式，并演练启动和分区行为。 |
| Pacemaker | 读取成员视图和资源状态，调度启动、停止、监测、晋升、降级。使用资源顺序、同置和位置约束 | 让 B 的 PG 先到达可写状态，再接管生产入口。调度派发服务还要等待任务、车辆与资源状态对账。 |
| STONITH | 通过 fence agent 执行并确认节点隔离。两机各自在业务网仍可向部分终端服务时，能够剥夺旧主的运行能力 | 优先验证两台机器的 BMC 隔离。管理网需独立于业务通信。若 BMC 会随目标机失电或需要同时切断两个 PSU，另配独立供电的受控 PDU 路径或保留人工隔离。 |
| Resource Agent | 对接具体资源，在节点上执行 `start`、`stop`、`monitor`，可提升资源还执行 `promote`、`demote` | VIP 可使用 `ocf:heartbeat:IPaddr2`。PG 可评估 `ocf:heartbeat:pgsql` 或经验证的等效代理。现有 Docker 服务需要有可靠的容器生命周期和实际角色检查。 |
| `pcs` / `pcsd` | 管理集群配置、资源和隔离设备，排查资源状态 | Ubuntu 站点用已审定版本安装。日常检查可用 `pcs status --full`、`pcs resource config`、`pcs stonith config` 和 `corosync-quorumtool -s`。 |

[Pacemaker 资源约束](https://clusterlabs.org/projects/pacemaker/doc/2.1/Pacemaker_Explained/html/constraints.html) · [Ubuntu 资源代理](https://ubuntu.com/server/docs/explanation/high-availability/pacemaker-resource-agents/) · [Ubuntu 隔离代理](https://ubuntu.com/server/docs/explanation/high-availability/pacemaker-fence-agents/)

```mermaid
flowchart LR
    A[A 生产节点] <-->|Corosync 成员与通信| B[B 待命节点]
    P[Pacemaker 资源编排] --> F[STONITH 隔离并确认旧主失去运行能力]
    F --> DB[提升合格的 PG 备库]
    DB --> GW[VIP 与业务接入]
    GW --> R[任务与车辆对账]
    R --> D[开放唯一调度派发]
```

### 2.2 正常、故障和回切

1. **正常运行。** A 拥有当前 PG 主库、生产 VIP 和核心调度派发权。B 的本地 PG 备库持续回放 WAL，B 可运行待命探针。使用可提升资源管理 PG，辅以角色监控。入口与可写 PG 同置并按先 PG 后入口启动。B 的待命进程不能绕过入口和派发门禁。
2. **应用或单条链路故障。** 优先确认故障发生在哪个资源和路径。单个可恢复进程可在本机按策略重启。网络通信丢失触发成员重评估，再依据资源与隔离策略决定是否接管。现有 RCS 应用的生产就绪检查还需覆盖 MQTT、Dapr 和设备侧依赖。
3. **旧主断电或 A/B 分区。** 在两节点模式下，能继续工作的节点仍要通过成功的 fence 操作确认对端无法运行生产资源。随后校验备库复制状态，执行 PG 晋升，开启 VIP、入口和接入对账。隔离超时或返回结果无法证明旧主已停机时，停止接管。双向隔离测试需覆盖两边可能同时尝试隔离对方，优先级或隔离延迟只能降低双向隔离概率，现场仍须验证。 [Corosync 两节点模式](https://github.com/corosync/corosync/blob/main/man/votequorum.5) · [STONITH 原理与隔离延迟](https://clusterlabs.org/projects/pacemaker/doc/2.1/Pacemaker_Explained/html/fencing.html)
4. **物理隔离设备故障。** IPMI/iDRAC/iLO 代理必须匹配真实硬件。Canonical 文档提示 `fence_ipmilan` 某些情况下可能比主机关机更早报告成功，因此需在实际设备上校验电源状态和业务端口，同时演练 BMC 与主机共同失电。更换隔离方式后应重新跑全场景验证。 [Ubuntu fence_ipmilan 说明](https://ubuntu.com/server/docs/explanation/high-availability/pacemaker-fence-agents/)
5. **旧主恢复。** A 恢复后通过 PG 副本重建或 `pg_rewind` 加回集群。B 继续承担生产，维护窗口再计划回切。双机同时冷启动时核查 `wait_for_all` 行为。Corosync 上游说明启用 `two_node` 同时默认启用此选项，通常要等配置节点都至少互相发现一次才能首次取得该启动条件。保留经过验证的冷启动与单机恢复预案。 [Corosync 启动投票行为](https://github.com/corosync/corosync/blob/main/man/votequorum.5) · [pg_rewind](https://www.postgresql.org/docs/17/app-pgrewind.html)

### 2.3 对当前部署的改动和风险

- **数据层。** 沿用 PG 原生 WAL 流复制，复制强度、备库晋升候选和备份恢复仍要配置。Pacemaker 负责编排角色和依赖。原生 `pgsql` 代理使用 `pg_ctl` 等节点本地接口，采用 Docker 时先确定由受支持的节点部署方式管理 PG，或实现并验收容器适配代理。代理要覆盖主备监测、晋升、降级、停止、重启和异常超时。 [pgsql 资源代理源码](https://github.com/ClusterLabs/resource-agents/blob/main/heartbeat/pgsql)
- **入口。** 第 04 章现有脚本将 VIP 交由人工授权的 systemd 单元。切换到 Pacemaker 时，在维护窗口明确交接 VIP 和 PG 的控制权。Pacemaker、现有脚本、Docker 自动拉起策略和其他 HA 控制器都应服从同一生产角色，避免独立抢占。
- **派发。** 硬件隔离解决旧主持续运行。新主能否安全派发仍由持久任务 ID、设备回执、处理不明命令的规则和派发门禁决定。设备/队列积压和地图状态恢复纳入 RTO。
- **储存与隔离。** A/B 可各用本地盘和 PG 流复制，不需要为了启用 Pacemaker 增加共享 SAN。普通共享卷方案须另行评估存储隔离。BMC 只是隔离路径的一环，值得优先核对的是管理网络、电源路径与实际关断证据。 [ClusterLabs 隔离路径设计](https://clusterlabs.org/projects/pacemaker/doc/2.1/Pacemaker_Explained/html/fencing.html)

## 3. Stolon Keeper 与完整数据库集群

### 3.1 四个部分

| 组件 | 职责 | 持有的状态 |
| --- | --- | --- |
| `stolon-keeper` | 在所在节点管理 PG，报告状态，按集群视图初始化、跟随、启动或晋升该实例 | PG 持久数据及 Keeper UID。每个 Keeper 使用不同 UID，UID 要与相应数据目录保持一致。 |
| `stolon-sentinel` | 观测 Keeper 与 Proxy 并通过选出的 Sentinel 计算集群目标视图，决定当前主库和复制拓扑 | 报告与决策保存在集群存储。它是 Stolon 组件。 |
| `stolon-proxy` | 接收数据库连接，读取集群视图，并将连接转向当前主库。主库变化时断开旧连接 | 依赖能持续、一致地读取集群视图。客户端需重连并处理提交结果未知。 |
| 集群状态存储 | 支持 etcd、Consul 或 Kubernetes API，保存集群视图并支持选举 | 需要可用的持久存储与多数派，生产状态存储应跨独立故障域部署。PG 业务数据在各 Keeper 管理的 PG 中。 |

[Stolon 架构与存储](https://github.com/sorintlab/stolon/blob/master/doc/architecture.md) · [Keeper 参数](https://github.com/sorintlab/stolon/blob/master/doc/commands/stolon-keeper.md)

```mermaid
flowchart LR
    APP[RCS 数据库客户端] --> PX[Stolon Proxy]
    PX --> K1[Keeper A 与 PostgreSQL 主库]
    K1 -->|WAL 流复制| K2[Keeper B 与 PostgreSQL 备库]
    S[Sentinel 计算集群视图] <--> KV[多副本集群状态存储]
    K1 <-->|状态与目标角色| KV
    K2 <-->|状态与目标角色| KV
    PX -->|读取当前主库| KV
```

### 3.2 选主、故障和数据一致性

1. **正常。** 每个 Keeper 管理本地 PG 并上报状态。Leader Sentinel 计算目标状态并写入集群存储。各 Keeper 根据视图管理本地 PG，Proxy 将写连接导向当前主库。RCS 的数据库客户端经 Proxy 接入，节点实体 IP 上的 PG 端口仅允许受控的复制、代理和管理流量。
2. **数据库主机故障。** 具备多数派的集群状态存储使 Sentinel 能更新集群视图。Sentinel 按复制策略筛选候选，候选 Keeper 在本地晋升，Proxy 按新视图切换连接。旧连接断开后，客户端按业务 ID 查询最终状态，对可能已经提交的请求按幂等规则处理。旧主恢复后服从集群视图，重新验证角色和数据目录。 [Stolon 架构](https://github.com/sorintlab/stolon/blob/master/doc/architecture.md)
3. **控制面分区。** 无法进行一致读写的组件持续重试。Stolon 文档明确指出 Proxy 在无法读取可靠的集群状态时会断开连接，避免把请求继续送至可能已失去角色的主库。这一机制约束通过 Proxy 的数据库访问。绕过 Proxy 的直连路径、Redis、MQTT 与车辆派发仍须独立控制。Keeper 与 Proxy 的职责中不包含 BMC 断电。 [Stolon 控制面分区行为](https://github.com/sorintlab/stolon/blob/master/doc/architecture.md)
4. **异步复制。** `maxStandbyLag` 按最后记录的主库状态和 WAL 字节差限制异步候选，实际还须测量业务时间窗口和数据缺口。阈值配置提供晋升条件，端到端 RPO 仍以连续探针、任务记录和故障验收为准。 [Stolon 集群配置](https://github.com/sorintlab/stolon/blob/master/doc/cluster_spec.md)
5. **同步复制。** 配置 `synchronousReplication`、`minSynchronousStandbys`、`maxSynchronousStandbys`。当最小同步备库数要求至少一台、实际无合格副本时，Stolon 可通过 `synchronous_standby_names` 保持等待，依赖同步确认的事务会阻塞。最小值设为 0 则允许同步备库缺失时继续提交，代价是相应写入失去同步副本保护。一主一备只剩一个数据节点时，应显式决定暂停关键写入还是批准降级。持续确认关键写入且保持同步保护，通常需要第三个独立 PG 数据副本以及正确的候选和同步配置。 [Stolon 同步模式](https://github.com/sorintlab/stolon/blob/master/doc/syncrepl.md) · [PostgreSQL 同步复制](https://www.postgresql.org/docs/17/warm-standby.html)

### 3.3 两台机器、版本与灾备边界

- **两个 PG 实例可以各用一个 Keeper。** 状态存储是另一层。以 etcd 为例，两投票成员的多数派为 2，任何一台主机故障均会使其失去多数派。把三份投票进程分散到两台宿主机，其中一台一旦携带两票同时失效，仍会丢多数派。用既有独立 Kubernetes 控制面或跨三个故障域的高可用存储可单独补齐这一条件。当前站点未具备该依赖。 [etcd 多数派](https://etcd.io/docs/v3.6/faq/#why-an-odd-number-of-cluster-members)
- **核对 PostgreSQL 17 兼容性。** 截至 2026-12-15，上游 README 的受支持数据库列表最高列到 PostgreSQL 15。采用海康定制版本或内部构建时，应凭明确的软件版本、维护方支持、备库重建与升降级测试确认 PG 17 兼容性。 [Stolon 公开支持列表](https://github.com/sorintlab/stolon#requirements)
- **计划控制面灾备。** PostgreSQL 数据备份与状态存储故障应分别处理。上游提示状态存储永久丢失时，恢复陈旧的 Stolon 集群视图可能选回旧主。应按当前 PG 拓扑和上游应急流程恢复，演练新旧时间线与客户端连接确认。 [Stolon 存储灾备](https://github.com/sorintlab/stolon/blob/master/doc/architecture.md) · [PostgreSQL 时间点恢复](https://www.postgresql.org/docs/17/continuous-archiving.html)

## 4. 横向比较

| 维度 | Pacemaker + Corosync + STONITH | Stolon（包含 Keeper） |
| --- | --- | --- |
| 管理范围 | 节点与可注册的任意集群资源。适合 PG、VIP、应用接管依赖 | PostgreSQL 管理和数据库连接接管。RCS 入口、MQTT、Redis 和核心派发另行实现 |
| 选主依据 | Corosync 成员与投票状态、资源状态和依赖、隔离结果及资源代理的备库适任条件 | Leader Sentinel 计算集群视图，Store 的一致性保证、Keeper 候选状态与复制配置 |
| 分区与旧主 | 可通过 BMC、独立受控 PDU 等对旧主做实际节点隔离。隔离失败时不接管受保护资源 | 通过一致的 Store 状态约束控制面，Proxy 在失去可靠视图时关闭连接。对绕过 Proxy 的写入路径需另行限制 |
| PostgreSQL 写端点 | VIP 与可提升的 PG 资源同置，或由受控的角色感知代理提供写端点 | Stolon Proxy 感知当前主库，旧连接断开后由应用重连 |
| 两节点限制 | 可用两节点模式，前提是隔离、开机行为和分区竞争都能在本现场验收 | 两个 Keeper 可运行；仅两台机器承载 Store 无法对两种单机故障均保有多数派 |
| 数据保证 | 由 PG 复制配置、晋升条件、隔离和业务应答窗口共同决定 | 同样取决于 PG 复制与业务确认。Stolon 通过候选和最小同步备库约束组织晋升 |
| 实施与运维 | 重点是 Corosync 链路、资源代理、顺序同置、BMC/PDU 与实际服务门禁 | 重点是 Store、三种 Stolon 进程、代理入口、PG 分叉修复和版本兼容 |
| 首选使用条件 | 希望在本现场编排整套业务，且有可验证的带外隔离 | 已有独立可靠的 Store 或 Kubernetes 控制面，主要目标是 PG 专项自动故障转移 |

## 5. RCS 选型与验收

**RCS 终版采用双机热备、隔离确认后受控接管。** BMC/PDU 隔离、PG 晋升、VIP、MQTT、设备回执对账与派发门禁纳入同一套验收。Pacemaker + Corosync + STONITH 和 Stolon 在本文作为技术选型对比。 [终版部署与接管](../../rcs-architecture/06部署恢复监控与验收.md)

| 必测场景 | 通过条件 |
| --- | --- |
| A 断电、业务网分区、隔离路径不可达 | 覆盖 BMC 可达与不可达、单向和双向分区。只有确认隔离后才转移写入与派发。隔离未知时禁止提升 B 的生产角色，记录停机时间。 |
| PG 异步落后与同步备库故障 | 校验候选适任、WAL 位置、确认业务 ID 与重复执行数。记录严格同步等待或经批准降级的结果。 |
| VIP/Proxy 切换与客户端超时 | 验证现有连接断开、WMS 与车辆及设施重连、幂等重试和任务状态对账。通过正式入口完成 WMS 提交、RCS 派发与交接、结果回传。 |
| 旧主复电、双机复电、计划回切 | 唯一 VIP、唯一 PG 可写节点和唯一派发者；旧主以副本重新加入，不凭陈旧配置抢占。 |
| Stolon Store 丢多数派或恢复旧视图 | 仅在评估 Stolon 时执行。核验代理断开、禁止旁路写入、恢复当前时间线，确认数据库与应用行为。 |

常规验收沿用 [数据库选型](02数据库选型.md) 的 **RPO ≤ 5 分钟、RTO ≤ 10 分钟**。RTO 记录从故障注入至首个稳定业务闭环的时间，包含隔离、PG 晋升、地址接管、客户端重连和在途任务对账。RPO 用已确认业务 ID 和可恢复数据点核验。涉及隔离或控制面不可用时，验收首先确认数据唯一写入和车辆唯一派发，再记录恢复用时。

## 6. 开源许可证与源码阅读入口

这套方案的组件和设备代理都有开源实现。STONITH 是 Pacemaker 执行节点隔离的机制。Pacemaker 仓库包含隔离框架和守护进程，Fence Agents 仓库包含调用实际隔离设备的代理。

| 对象 | 职责 | 上游许可证 |
| --- | --- | --- |
| Pacemaker | 根据成员视图和资源监控结果决定资源放在哪台机器，执行启动、停止、晋升、降级和依赖编排 | 程序通常为 GPL-2.0-or-later，头文件、库和翻译通常为 LGPL-2.1-or-later。文档和启动脚本另有条款，以文件声明为准。 [Pacemaker COPYING](https://github.com/ClusterLabs/pacemaker/blob/main/COPYING) |
| Corosync | 在节点之间传递集群消息、更新成员视图、计算投票状态。应用进程是否健康由 Pacemaker 的资源代理监测 | 主体为 BSD 3-Clause，两份发行辅助脚本为 GPL-3.0-or-later。 [Corosync LICENSE](https://github.com/corosync/corosync/blob/main/LICENSE) |
| STONITH / Fence Agents | Pacemaker 通过 Fence Agent 调用 BMC、管理型 PDU 等设备，获得隔离结果后才允许资源接管 | Pacemaker 内的隔离框架沿用 Pacemaker 对应文件的许可证。Fence Agents 主包列出 GPL-2.0-or-later 与 LGPL-2.0-or-later，全量代理包另列 Apache-2.0，具体代理和库按文件声明。 [Fence Agents 打包许可证](https://github.com/ClusterLabs/fence-agents/blob/main/fence-agents.spec.in) |

按 RCS 主机故障场景阅读，先看 Corosync 如何判断 A 离开成员视图，再看 Pacemaker 如何选择和调用隔离代理，最后看设备代理如何确认电源状态。隔离成功后才接着读 PG 晋升、VIP 接管和应用顺序约束。该链路中，**通信丢失是故障现象，电源或等效路径的隔离结果才是接管依据**。 [Pacemaker 节点隔离](https://clusterlabs.org/projects/pacemaker/doc/2.1/Pacemaker_Explained/html/fencing.html)

### 6.1 本地源码

三个官方仓库已克隆至 `scheduling-design/upstream/`。均检出上游 `main`，保留完整 Git 历史，适合作为阅读与评估基线。Ubuntu 上线应另按发行版支持和验收结果锁定版本。

| 仓库 | 本次检出的提交 | 建议先读 |
| --- | --- | --- |
| [Pacemaker](../upstream/pacemaker/README.markdown) | `7c72b7b677700438880d862315d0ae1246b51fe1` | [Corosync 对接](../upstream/pacemaker/daemons/controld/controld_corosync.c)、[调度排序](../upstream/pacemaker/lib/pacemaker/pcmk_sched_ordering.c)、[隔离守护进程](../upstream/pacemaker/daemons/fenced/pacemaker-fenced.c) |
| [Corosync](../upstream/corosync/LICENSE) | `fdfc5d557623104bb4112e932ff5ee02bce5c292` | [两节点与仲裁选项](../upstream/corosync/man/votequorum.5)、[投票实现](../upstream/corosync/exec/votequorum.c) |
| [Fence Agents](../upstream/fence-agents/README.md) | `c6e2a920de9c3221d02d2e159b0a78436bdb6778` | [IPMI 代理](../upstream/fence-agents/agents/ipmilan/fence_ipmilan.py)、[公共隔离处理库](../upstream/fence-agents/lib/fencing.py.py) |
