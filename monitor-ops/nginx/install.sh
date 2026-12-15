#!/bin/bash

cd "$(dirname "${BASH_SOURCE[0]}")"
echo "当前目录：$(pwd)"

mkdir -p /etc/nginx-ui/
cp -r nginx-ui/* /etc/nginx-ui/

docker load -i nginx-ui-3.1.0.tar
docker images
echo '=> Load done to nginx-ui image!'

docker-compose -f docker-compose.yml up -d
echo '=> Done to run nginx-ui image!'

sleep 5s

# 各模块的配置文件统一放到 /etc/nginx/conf.d/ 目录下，集中管理与维护
mkdir -p /etc/nginx/conf.d/
cp -r nginx/* /etc/nginx/conf.d/
sudo docker exec nginx-ui nginx -s reload
