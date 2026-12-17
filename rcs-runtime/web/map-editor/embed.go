// Package mapeditor 承载 D16-2 地图编辑器前端产物（Vue 3 + TypeScript + Vite）。
//
// 构建顺序：先执行 scripts/build-web.sh 生成 dist/，再由本文件经 go:embed 编入
// rcs-api 二进制。dist/ 与 node_modules/ 均不入库，产物随构建生成。
// dist/ 缺失时 go build 会在此处失败（pattern all:dist: no matching files found），
// 该失败即为“缺少前端产物”的明确提示，请先运行 scripts/build-web.sh。
package mapeditor

import "embed"

// DistFS 是前端构建产物根目录（含 index.html 与 assets/），由 internal/api 挂载。
//
//go:embed all:dist
var DistFS embed.FS
