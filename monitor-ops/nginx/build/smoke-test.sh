#!/bin/bash
# smoke test for nginx-ui image
docker exec nu-test sh -c 'curl -s -o /dev/null -w "nginx80:%{http_code} " http://127.0.0.1:80/ 2>&1'
docker exec nu-test sh -c 'curl -s -o /dev/null -w "backend9000:%{http_code}\n" http://127.0.0.1:9000/ 2>&1'
docker exec nu-test sh -c 'ps aux | grep -E "nginx|nginx-ui" | grep -v grep | head -8'
