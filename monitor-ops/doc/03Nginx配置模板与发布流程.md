# Nginx 统一配置模板与发布流程

运维入口使用一个公网 HTTPS `443`。入口 Nginx 把网页、模块 API 和 SSH 终端转给 Go 网关，把 frp 接入转给私网 `frps`。Go 网关负责人员和 AI 的身份验证、资产和操作授权、业务模块转发与审计。按本项目[开发方案](01开发方案.md)复用现有 Nginx 部署布局。

## 1. 模板与模块对应关系

| 模板 | 用途 | 复制后的配置名 |
| --- | --- | --- |
| [统一运维入口模板](../nginx/templates/ops-gateway.conf.example) | 公网 `443`，包含统一前端、登录、Nginx 管理、远程运维、监控、审计和 frp 接入 | `ops-gateway.conf`，部署在入口节点 |
| [私网 HTTP / WebSocket 模板](../nginx/templates/service-http.conf.example) | 给需要单独代理的内部 HTTP 服务或 WebSocket 服务使用，如私网管理界面 | `<服务名>.conf`，部署在该服务的内网代理节点 |
| [私网 gRPC 模板](../nginx/templates/service-grpc.conf.example) | 按 Protobuf 的完整服务名转发 gRPC，示例使用回环地址上的明文 HTTP/2 | `<服务名>-grpc.conf`，部署在该服务的内网代理节点 |

所有生效文件放在目标实例的 `/etc/nginx/conf.d/`，由主配置的 `http` 块包含 `conf.d/*.conf`。同一入口的三类运维模块集中写在 `ops-gateway.conf`。原有业务配置可在现有文件中继续维护，包内的 `nginx-ui.conf` 管理旧入口，`frontend.conf` 管理 `10000` 上的业务前端和 HTTP 代理，`grpc.conf` 管理 `10004`、`10100` 上的 gRPC。迁移旧入口时，在关闭旧管理路径前验证实际使用方及其网络可达范围。[现有安装说明](../nginx/README.md) · [现有配置目录](../nginx/nginx/)

### 公网 `443` 的转发规则

| 路径 | Nginx 上游 | 对接要求 |
| --- | --- | --- |
| `/`、`/api/v1/auth/` | Go 网关 | 前端及人员登录、AI 请求的鉴权入口。OIDC 回调地址与身份服务登记一致。 |
| `/api/v1/nginx/` | Go 网关转到 Nginx 管理服务 | 按资产区分配置查看、校验、发布和回退。 |
| `/api/v1/monitor/` | Go 网关转到系统监控服务 | 按资产区分指标与日志查询、服务操作。 |
| `/api/v1/remote/` | Go 网关内的远程运维服务 | 会话 API 和网页 SFTP；模板关闭请求与响应缓冲，上传示例限额为 `256m`，应用按实际策略另行校验。 |
| `/ws/ssh/` | Go 网关内的终端 WebSocket | 同一入口完成授权和会话归属校验。后端心跳应短于模板的 `120s` 空闲读超时。 |
| `/api/v1/audit/` | Go 网关的审计服务 | 审计查询独立授权，支持用 `X-Request-ID` 关联入口和实际操作结果。 |
| `/~!frp` | 私网 `frps` 的 `bindPort` | 固定路径原样转发到 `frps`，由 `frpc` 用 WSS 连入。frp 使用自己的机器凭据，入口不向这一段转发浏览器 Cookie 和 Authorization。 |

使用前填写域名、证书路径、日志目录和私网地址，并确认所有后端已按表实现路径。示例把网关和 `frps` 放在入口节点的 `127.0.0.1:18080`、`127.0.0.1:7000`。如果组件在不同容器网络命名空间，改用从入口可达的私网地址或服务 DNS。公共 API 的 `proxy_pass` 保留原始路径前缀。复制私网模板时给监听地址、端口和 `upstream`、`map` 的名称分配唯一值。gRPC 示例要求支持 `http2 on` 的 Nginx，并加载 HTTP/2 与 gRPC 模块，按实际 `.proto` 修改路径。已用 TLS 的 gRPC 上游应配置 `grpcs://` 和上游证书校验。[HTTP 代理文档](https://nginx.org/en/docs/http/ngx_http_proxy_module.html#proxy_pass) · [HTTP/2 文档](https://nginx.org/en/docs/http/ngx_http_v2_module.html#http2) · [gRPC 文档](https://nginx.org/en/docs/http/ngx_http_grpc_module.html) · [frp WSS 文档](https://gofrp.org/zh-cn/docs/features/common/network/network-websocket/)

入口日志记录时间、路径、状态和请求 ID，网关与业务模块记录实际调用方、资产、动作和执行结果。入口生成请求 ID 并覆盖外部同名请求头。真实调用方由网关校验后送入私网，三个服务通过签名调用上下文和服务间身份校验建立信任。

## 1.1 配置模板原文

以下三个模板直接引用自部署包 [../nginx/templates](../nginx/templates/)，新建模块配置时以此为底稿修改。

### 统一运维入口模板（ops-gateway.conf.example）

```nginx
# Load once from nginx.conf's http context as /etc/nginx/conf.d/ops-gateway.conf.
# Replace the hostname, certificate paths and private upstreams before use.

map $http_upgrade $ops_connection_upgrade {
    default upgrade;
    ''      '';
}

log_format ops_access_json escape=json
    '{"time":"$time_iso8601","request_id":"$request_id","peer":"$remote_addr",'
    '"method":"$request_method","path":"$uri","status":"$status",'
    '"upstream_status":"$upstream_status","duration":"$request_time"}';

upstream ops_gateway_backend {
    server 127.0.0.1:18080;
    keepalive 16;
}

upstream ops_frps_backend {
    server 127.0.0.1:7000;
}

server {
    listen 443 ssl;
    server_name ops.example.com;

    ssl_certificate     /etc/nginx/tls/ops.example.com/fullchain.pem;
    ssl_certificate_key /etc/nginx/tls/ops.example.com/privkey.pem;

    access_log /var/log/nginx/ops-access.log ops_access_json;
    error_log  /var/log/nginx/ops-error.log warn;

    client_max_body_size 16m;
    proxy_http_version 1.1;
    proxy_connect_timeout 5s;
    proxy_send_timeout 60s;
    proxy_read_timeout 60s;

    proxy_set_header Host $host;
    proxy_set_header X-Real-IP $remote_addr;
    proxy_set_header X-Forwarded-For $remote_addr;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Request-ID $request_id;
    proxy_set_header X-Ops-Actor '';
    proxy_set_header X-Ops-Context '';
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $ops_connection_upgrade;

    proxy_hide_header X-Request-ID;
    add_header X-Request-ID $request_id always;

    # The Go gateway authenticates callers and routes requests to the private nodes.
    location ^~ /api/v1/auth/ {
        proxy_pass http://ops_gateway_backend;
    }
    location ^~ /api/v1/nginx/ {
        proxy_pass http://ops_gateway_backend;
    }
    location ^~ /api/v1/monitor/ {
        proxy_pass http://ops_gateway_backend;
    }
    location ^~ /api/v1/audit/ {
        proxy_pass http://ops_gateway_backend;
    }
    location ^~ /api/v1/remote/ {
        client_max_body_size 256m;
        proxy_request_buffering off;
        proxy_buffering off;
        proxy_read_timeout 300s;
        proxy_send_timeout 300s;
        proxy_pass http://ops_gateway_backend;
    }
    location ^~ /ws/ssh/ {
        proxy_read_timeout 120s;
        proxy_send_timeout 120s;
        proxy_pass http://ops_gateway_backend;
    }

    # frpc uses its own machine credential. Preserve the original WebSocket path.
    location = /~!frp {
        proxy_set_header Host $host;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $ops_connection_upgrade;
        proxy_set_header X-Request-ID $request_id;
        proxy_set_header Cookie '';
        proxy_set_header Authorization '';
        proxy_set_header X-Ops-Actor '';
        proxy_set_header X-Ops-Context '';
        proxy_read_timeout 300s;
        proxy_send_timeout 300s;
        proxy_pass http://ops_frps_backend;
    }

    # Unknown API and WebSocket prefixes should never fall through to the SPA.
    location ^~ /api/ {
        return 404;
    }
    location ^~ /ws/ {
        return 404;
    }
    location / {
        proxy_pass http://ops_gateway_backend;
    }
}
```

### 私网 HTTP / WebSocket 模板（service-http.conf.example）

```nginx
# Private HTTP/WebSocket service. Replace the example name and both addresses.
# Use a unique prefix for upstream and map names in each copy.

map $http_upgrade $example_http_connection_upgrade {
    default upgrade;
    ''      '';
}

upstream example_http_backend {
    server 127.0.0.1:19280;
    keepalive 8;
}

server {
    listen 127.0.0.1:19180;
    server_name _;

    client_max_body_size 16m;
    proxy_http_version 1.1;
    proxy_connect_timeout 5s;
    proxy_send_timeout 60s;
    proxy_read_timeout 60s;

    proxy_set_header Host $host;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $example_http_connection_upgrade;

    location ^~ /ws/ {
        proxy_read_timeout 120s;
        proxy_send_timeout 120s;
        proxy_pass http://example_http_backend;
    }
    location / {
        proxy_pass http://example_http_backend;
    }
}
```

### 私网 gRPC 模板（service-grpc.conf.example）

```nginx
# Private h2c listener. Requires ngx_http_v2_module and ngx_http_grpc_module.
# Replace addresses and the location prefix with the service name in the proto.

upstream example_grpc_backend {
    server 127.0.0.1:19551;
}

server {
    listen 127.0.0.1:19443;
    http2 on;
    server_name _;

    grpc_connect_timeout 5s;
    grpc_send_timeout 120s;
    grpc_read_timeout 120s;

    location ^~ /example.inventory.v1.InventoryService/ {
        grpc_pass grpc://example_grpc_backend;
    }
    location / {
        return 404;
    }
}
```

## 2. 新增服务流程

1. **登记服务。** 记录负责团队、目标地址和协议、域名与路径、健康检查、权限、超时和上传限额。确认路由、`server_name`、监听端口及配置文件名在目标实例上唯一。
2. **生成候选配置。** 新的运维模块在 `ops-gateway.conf` 增加路由，同时在 Go 网关登记模块和访问策略。独立私网服务从相应模板生成模块配置，在接入前先启动后端并验证私网可达性。
3. **按发布流程上线。** 从实际调用端验证域名、TLS、协议、路由和返回内容。运维模块额外验证有效身份可访问、越权被拒、一次真实失败有审计记录。WebSocket 测试建立会话与空闲心跳，gRPC 调用真实方法或探针。登记新增前该配置是否存在，便于撤销首次发布。

```mermaid
flowchart TD
    A[登记服务、目标协议、权限和健康检查] --> B{接入统一运维入口?}
    B -->|是| C[登记 Go 网关模块和策略<br/>在 ops-gateway.conf 添加路由]
    B -->|独立私网服务| D[使用 HTTP 或 gRPC 模板生成模块配置]
    C --> E[检查路由冲突和后端连通性]
    D --> E
    E --> F{检查通过?}
    F -->|否| G[修正候选配置]
    G --> E
    F -->|是| H[执行配置发布流程]
    H --> I{端到端验收通过?}
    I -->|是| J[登记活动版本和验收结果]
    I -->|否| K[执行回退流程]
```

## 3. 配置变更流程

1. **领锁和基线复核。** 按 Nginx 实例锁定发布，锁覆盖准备、校验、重载、探针与回退。核对当前活动版本和文件哈希，发现有人发布了更新版本时，刷新差异后重新提交。在 `/var/lib/ops-nginx/releases/<变更ID>/` 保存旧文件、文件是否原先存在、权限归属、哈希和变更记录。备份目录位于活动 include 目录之外。
2. **检查候选配置。** 在与目标配置布局、include、证书和模块一致的环境检查候选。发布时，在同一文件系统写入临时文件并替换目标文件。临时文件名避开 `*.conf`。多个文件作为同一批次记录，全部就绪后再用实际运行实例的配置执行 `nginx -t`。检查失败时立即恢复旧文件，已有 worker 继续使用原配置。
3. **平滑重载并验收。** 通过检查后重载。在宿主上的 systemd 实例使用 `systemctl reload nginx`，在当前部署包的容器内则使用 `docker exec nginx-ui nginx -s reload`。重载命令返回成功后，继续核对错误日志和新配置路径，验证本次变更的业务、TLS 与转发结果，以及受影响的既有入口。都通过后才更新活动版本。重载或探针失败时执行回退。
4. **记录最终结果。** 保存操作人、变更 ID、目标实例、前后版本、检查结果、探针结果、回退状态和时间。发布进程意外终止后，依据变更记录和当前文件版本恢复一致状态，再接受下一个发布。

```mermaid
flowchart TD
    A[获取实例变更锁并复核基线] --> B[记录旧文件和哈希，保存快照]
    B --> C[准备候选配置并检查]
    C --> D{候选校验通过?}
    D -->|否| E[记录检查失败，结束发布]
    D -->|是| F[替换目标文件并在实际实例执行 nginx -t]
    F --> G{实际检查通过?}
    G -->|否| H[恢复文件并检查旧配置]
    G -->|是| I[平滑重载并执行业务探针]
    I --> J{重载与探针通过?}
    J -->|是| K[登记活动版本和发布成功]
    J -->|否| L[执行回退流程并记录结果]
```

以容器部署为例，检查和重载必须在同一个运行实例内执行。宿主部署则换成对应实例的 `nginx -t` 与 `systemctl reload nginx`。以下命令属于流程中的检查与重载步骤，执行前应已备份并装入候选文件。[Nginx 命令行参数](https://nginx.org/en/docs/switches.html) · [平滑重载](https://nginx.org/en/docs/control.html)

```bash
docker exec nginx-ui nginx -t && docker exec nginx-ui nginx -s reload
```

## 4. 回退流程

1. **选版本。** 发布失败时选择本次变更前的快照。手动回退时选择最近一次已验证版本并记录原因。继续沿用原发布锁，或在手动回退时重新获取同一实例锁。保留当前失败配置用于排查。
2. **恢复文件。** 按清单还原原有文件及权限。首次新增且变更前不存在的文件，移出 `conf.d` 并归档。多文件变更恢复完整批次。若证书、上游地址或服务版本也曾变化，先验证旧配置引用的资源和后端仍可用。
3. **先检查后恢复流量。** 用同一目标实例执行 `nginx -t`。如果失败发生在首次重载前且仍由旧 worker 服务，只需恢复文件并确认旧路径正常。若已尝试重载，恢复旧文件后平滑重载并复查业务探针。回退检查、重载或探针失败时，标记回退失败并保留日志，交由值守人员处理当前实例状态。
4. **记录回退结果。** 将回退事件关联原变更 ID。保留失败版本和恢复后的活动版本，回退成功以旧路径和必要业务探针都通过为准。

```mermaid
flowchart TD
    A[发布失败或申请手动回退] --> B[锁定实例并选择上次验证通过的版本]
    B --> C[归档现状并恢复该版本的完整配置]
    C --> D{nginx -t 通过?}
    D -->|否| H[标记回退失败并交给值守人员]
    D -->|是| E{是否已经尝试加载新配置?}
    E -->|是| F[重载旧版本并执行业务探针]
    E -->|否| G[检查仍在运行的旧配置路径]
    F --> I{旧服务验证通过?}
    G --> I
    I -->|是| J[登记恢复后的活动版本和回退成功]
    I -->|否| H
```

发布前至少在测试节点走完三种情况。新增模块正常接入，错误配置在重载前被拦截，以及重载后业务探针失败时能恢复到上一版。现有 `80`、`10000`、`10004`、`10100` 中仍在使用的业务入口均应纳入回归检查。
