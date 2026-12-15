#!/bin/bash

docker stop nginx-ui
echo '=> stop nginx-ui service!'

docker rm nginx-ui
echo '=> remove nginx-ui container!'

docker rmi nginx-ui-3.1.0:latest
echo '=> remove nginx-ui-3.1.0 image!'

rm -rf /etc/nginx-ui

docker images
docker ps -a
