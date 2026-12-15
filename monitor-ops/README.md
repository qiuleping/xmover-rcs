# 服务器监控和运维工具（monitor-ops）

服务器监控和运维工具的统一开发目录，包含三个服务模块：**nginx 管理工具**、**远程运维与代理工具**、**系统监控工具**。

统一开发语言为 **Go**，统一前端界面（沿用 Nginx UI 的 Vue 3 + TypeScript 技术栈），三个模块分别部署在独立的服务节点，人员与 AI 的请求从同一公网 HTTPS 端口进入。

## 目录结构

```
monitor-ops/
├── doc/                        # 项目文档
│   ├── 00需求文档.md            # 需求文档
│   ├── 01开发方案.md            # 开发方案（总体架构、接口与实现流程）
│   ├── 02开发计划.md            # 实现现状与开发计划
│   └── 03Nginx配置模板与发布流程.md
├── nginx/                      # nginx 管理工具模块
│   ├── nginx-ui-source/        # Nginx UI v3.1.0 源码（复用基线）
│   ├── build/                  # 编译打包脚本
│   ├── nginx/                  # 部署配置模板（复制到 /etc/nginx/conf.d/）
│   ├── nginx-ui/               # 程序配置
│   ├── templates/              # 配置模板
│   ├── docker-compose.yml      # 容器编排
│   ├── install.sh / uninstall.sh
│   ├── nginx-ui-3.1.0.tar      # 编译生成的 Docker 镜像
│   └── README.md               # 模块部署说明
├── remote-ops/                 # 远程运维与代理工具模块
│   ├── frp-source/             # frp v0.72.1 源码（反向中继，Apache-2.0）
│   └── keyway-source/          # Keyway v0.4.0 源码（SSH/SFTP，MIT）
└── monitor/                    # 系统监控工具模块
    └── beszel-source/          # Beszel v0.21.2 源码（资源监控 Agent 与 Hub，MIT）
```

## 模块说明

### nginx 管理工具（`nginx/`）

- 基于 [Nginx UI](https://github.com/0xJacky/nginx-ui) v3.1.0 开发，管理目标 Nginx 的配置、版本快照、发布与回滚。
- 各模块配置文件统一放在 `/etc/nginx/conf.d/`，集中管理，不分散配置。
- 当前已有项目级部署包（Compose、安装脚本、镜像 tar），详见 [nginx/README.md](nginx/README.md)。

### 远程运维与代理工具（`remote-ops/`）

- **Keyway**（MIT）：浏览器 SSH/SFTP 后端源码基线，复用 SSH 会话、WebSocket 断线重接、主机密钥校验和 SFTP 流式文件操作。
- **frp**（Apache-2.0）：反向中继，复用 WSS 和 STCP，供内网目标机经同一公网 443 接入。
- 接入时验证人员或 AI 身份，按授权控制访问和操作范围，并记录调用方、时间、目标模块和操作结果。

### 系统监控工具（`monitor/`）

- **Beszel**（MIT）：系统资源监控源码基线（CPU、内存、磁盘、网络、容器指标）。
- 在 Beszel 采集方案基础上，加独立 Go 运维适配层，覆盖：
  - 系统资源监控（CPU、内存、磁盘、网络等）
  - 服务版本管理（nginx、调度系统等应用）
  - 系统服务管理（docker、deb 等）
  - 系统日志监控（syslog、/var/log/* 等）
  - 系统定时任务（定时执行脚本）

## 开发状态

当前只有 **nginx 管理工具有项目级部署包**；远程运维具备 Keyway 与 frp 源码基础，系统监控具备 Beszel 源码基础。统一前端、三个服务的联调编排、以及同一公网 443 上的身份、授权和审计闭环尚待开发。

详细差距分析与实施顺序见 [doc/02开发计划.md](doc/02开发计划.md)。

## 文档索引

| 文档 | 说明 |
| --- | --- |
| [doc/00需求文档.md](doc/00需求文档.md) | 需求文档 |
| [doc/01开发方案.md](doc/01开发方案.md) | 总体架构、接口契约与实现流程 |
| [doc/02开发计划.md](doc/02开发计划.md) | 实现现状、差距与开发计划 |
| [doc/03Nginx配置模板与发布流程.md](doc/03Nginx配置模板与发布流程.md) | Nginx 配置模板与发布流程 |
| [nginx/README.md](nginx/README.md) | nginx 模块部署说明 |
