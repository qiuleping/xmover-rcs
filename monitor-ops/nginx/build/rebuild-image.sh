#!/bin/bash
# Rebuild image only (assume frontend+backend already built). Fixes CRLF in resources.
set -euo pipefail
export DOCKER_CONFIG="$HOME/docker-config"
SRC="$HOME/nginx-ui-build/src"
BUILD_DIR="$HOME/nginx-ui-build/dist"
IMG_TAG="nginx-ui-3.1.0:latest"

rm -rf "$BUILD_DIR"
mkdir -p "$BUILD_DIR"
cp "$SRC/Dockerfile" "$BUILD_DIR/"
cp -rp "$SRC/resources" "$BUILD_DIR/"
cp -rp "$SRC/plugins" "$BUILD_DIR/"
mkdir -p "$BUILD_DIR/nginx-ui-linux-amd64"
cp "$SRC/nginx-ui-linux-amd64/nginx-ui" "$BUILD_DIR/nginx-ui-linux-amd64/nginx-ui"
chmod +x "$BUILD_DIR/nginx-ui-linux-amd64/nginx-ui"

find "$BUILD_DIR" -type f \( -name '*.sh' -o -name '*.run' -o -name '*.up' -o -name '*.conf' -o -name 'Dockerfile' \) -exec sed -i 's/\r$//' {} +

docker build -f "$BUILD_DIR/Dockerfile" -t "$IMG_TAG" "$BUILD_DIR" 2>&1 | tail -8

docker save -o "$HOME/nginx-ui-build/nginx-ui-3.1.0.tar" "$IMG_TAG"
ls -lh "$HOME/nginx-ui-build/nginx-ui-3.1.0.tar"
echo "==> image rebuilt"
