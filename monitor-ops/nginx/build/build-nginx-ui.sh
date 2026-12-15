#!/bin/bash
# nginx-ui 3.x build script (runs inside WSL Ubuntu-18.04)
# Builds frontend (bun) + backend (Go, CGO) and assembles the official Docker image.
set -euo pipefail

SRC="$HOME/nginx-ui-build/src"
BUILD_DIR="$HOME/nginx-ui-build/dist"
IMG_NAME="nginx-ui-3.1.0"
IMG_TAG="$IMG_NAME:latest"

# ~/.docker is root-owned on this host; point the docker CLI config to a writable path
export DOCKER_CONFIG="$HOME/docker-config"
mkdir -p "$DOCKER_CONFIG"
docker info >/dev/null 2>&1 || exit 1

echo "==> [1/5] Frontend: install deps"
docker run --rm -v "$SRC:/build" -w /build oven/bun:1.4.5 bun ci

echo "==> [2/5] Frontend: build app (vite)"
docker run --rm -v "$SRC:/build" -w /build oven/bun:1.4.5 bun --filter nginx-ui-app-next build

echo "==> [3/5] Backend: generate version + compile (CGO)"
docker run --rm -v "$SRC:/build" -v nginxui-gomod:/go/pkg/mod -v nginxui-gobuild:/root/.cache/go-build -w /build golang:1.27-bookworm bash -c "
apt-get update -qq && apt-get install -y -qq gcc >/dev/null 2>&1
git config --global --add safe.directory /build
go generate cmd/version/generate.go
CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -trimpath -tags=jsoniter \
  -ldflags \"-w -X 'github.com/0xJacky/Nginx-UI/settings.buildTime=\$(date +%s)'\" \
  -o nginx-ui-linux-amd64/nginx-ui -v main.go
"
test -x "$SRC/nginx-ui-linux-amd64/nginx-ui" && echo "binary OK: $(ls -lh $SRC/nginx-ui-linux-amd64/nginx-ui | awk '{print $5}')"

echo "==> [4/5] Fetch bundled DNS-01 plugin (optional; empty dir fallback)"
mkdir -p "$SRC/plugins/linux-amd64"
docker run --rm -v "$SRC:/build" -v nginxui-gomod:/go/pkg/mod -w /build golang:1.27-bookworm bash -c "
touch /tmp/app.ini
./nginx-ui-linux-amd64/nginx-ui --config /tmp/app.ini plugin fetch com.nginxui.dns01 \
  --platform linux-amd64 --out /build/plugins/linux-amd64 2>/dev/null || echo 'plugin fetch skipped'
" || true

echo "==> [5/5] Assemble official Docker image"
rm -rf "$BUILD_DIR"
mkdir -p "$BUILD_DIR"
cp "$SRC/Dockerfile" "$BUILD_DIR/"
cp -rp "$SRC/resources" "$BUILD_DIR/"
cp -rp "$SRC/plugins" "$BUILD_DIR/"
mkdir -p "$BUILD_DIR/nginx-ui-linux-amd64"
cp "$SRC/nginx-ui-linux-amd64/nginx-ui" "$BUILD_DIR/nginx-ui-linux-amd64/nginx-ui"
chmod +x "$BUILD_DIR/nginx-ui-linux-amd64/nginx-ui"

# Normalize CRLF -> LF (Windows git checkout adds \r; breaks s6 run-script shebangs)
find "$BUILD_DIR" -type f \( -name '*.sh' -o -name '*.run' -o -name '*.up' -o -name '*.conf' -o -name 'Dockerfile' \) -exec sed -i 's/\r$//' {} +

docker build -f "$BUILD_DIR/Dockerfile" -t "$IMG_TAG" "$BUILD_DIR"

echo "==> Save image tar"
docker save -o "$HOME/nginx-ui-build/$IMG_NAME.tar" "$IMG_TAG"
ls -lh "$HOME/nginx-ui-build/$IMG_NAME.tar"

echo "==> ALL DONE. Image: $IMG_TAG"
