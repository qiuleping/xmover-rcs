# nginx-ui 3.0 部署包（服务器监控和运维工具 / nginx 模块）

基于官方项目 https://github.com/0xJacky/nginx-ui（v3.1.0 源码，3.x 分支最新稳定版）克隆编译打包生成，
用于监控和管理 nginx 服务器。部署结构参考 `D:\workspace\deb\env\nginx\ep-nginx-linux`。

## 目录结构

```
nginx/
├── docker-compose.yml        # 容器编排（host 网络模式，挂载 /etc/nginx 等）
├── install.sh                # 安装脚本：加载镜像、启动容器、部署配置
├── uninstall.sh              # 卸载脚本
├── nginx-ui/
│   └── app.ini               # nginx-ui 程序配置（安装时复制到 /etc/nginx-ui/）
├── nginx/
│   ├── nginx-ui.conf         # nginx-ui 反向代理配置（安装时复制到 /etc/nginx/conf.d/）
│   ├── frontend.conf         # 前端页面/业务接口代理（10000 端口，参照 ep-nginx-linux）
│   └── grpc.conf             # gRPC 服务代理（10004/10100 端口，参照 ep-nginx-linux）
├── nginx-ui-3.1.0.tar        # 编译打包生成的 Docker 镜像文件
└── build/
    └── build-nginx-ui.sh     # 编译打包脚本（前端 bun + 后端 Go + 官方 Dockerfile）
```

## 配置集中管理说明

各模块的 nginx 配置文件统一放在 `/etc/nginx/conf.d/` 目录下，由 `install.sh` 自动复制，
便于集中管理和维护，不再把配置分散到多个目录/文件中。

- `nginx-ui.conf` → `/etc/nginx/conf.d/nginx-ui.conf`：nginx-ui Web 入口（80 端口代理到本机 10012）
- `frontend.conf` → `/etc/nginx/conf.d/frontend.conf`：前端页面与业务接口代理（监听 10000，服务 /opt/xmover/frontend/templates）
- `grpc.conf` → `/etc/nginx/conf.d/grpc.conf`：gRPC 服务代理（监听 10004/10100）
- `app.ini` → `/etc/nginx-ui/app.ini`：nginx-ui 服务端配置（监听 10012 端口）

> 说明：以上端口与配置均沿用参考部署 `ep-nginx-linux`，由 `install.sh` 统一复制到
> `/etc/nginx/conf.d/`，集中管理与维护。

## 构建方法（在 Linux / WSL 上执行）

```bash
cd build
bash build-nginx-ui.sh
```

构建产物：`nginx-ui-3.1.0.tar`（Docker 镜像）。

## 部署方法

```bash
cd nginx
bash install.sh
```

安装完成后访问 `http://<服务器IP>:10012` 进入 nginx-ui 管理界面，或通过 80 端口代理访问。

## 卸载

```bash
bash uninstall.sh
```
