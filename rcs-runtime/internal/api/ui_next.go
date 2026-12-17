package api

// D16-2 地图编辑器新版入口：把 Vue 3 + TypeScript + Vite 构建产物（经 go:embed
// 编入二进制）挂载到 /ui/next/，并由 RCS_MAP_UI 三态开关控制 /ui/ 的指向。
// 本期只提供入口骨架与静态资源服务，不实现编辑器业务界面。
//
// 路由语义：
//   - legacy（默认）：/ui/ 为旧单页，/ui/next/ 返回 404 并说明开关状态；
//   - new：/ui/ 与 /ui/next/ 均指向新版产物；
//   - both：/ui/ 保留旧单页，/ui/next/ 指向新版产物。
//
// 静态资源按嵌入式文件系统提供，未知前端路由回退 index.html（SPA 兜底）。

import (
	"errors"
	"io/fs"
	"net/http"
	"path"
	"strings"

	mapeditor "rcs.local/runtime/web/map-editor"
)

// mapUIHandler 提供新版地图编辑器静态产物，兼容 /ui/ 与 /ui/next/ 两种挂载前缀。
type mapUIHandler struct {
	files  fs.FS
	server http.Handler
}

// newMapUIHandler 以 dist/ 子目录构造处理器；go:embed 保证构建期产物存在。
func newMapUIHandler() http.Handler {
	dist, err := fs.Sub(mapeditor.DistFS, "dist")
	if err != nil {
		// 仅在嵌入布局被改动时触发，属编译期契约错误。
		panic("map editor dist 嵌入失败: " + err.Error())
	}
	return &mapUIHandler{files: dist, server: http.FileServerFS(dist)}
}

// ServeHTTP 把 /ui/ 或 /ui/next/ 前缀映射到产物根目录，未知路径回退 index.html。
func (h *mapUIHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/ui/next")
	rel = strings.TrimPrefix(rel, "/ui")
	rel = strings.TrimPrefix(path.Clean("/"+rel), "/")
	if rel == "" || rel == "." {
		rel = "index.html"
	}
	// FileServer 会把 /index.html 重定向到 ./；这里统一落到根路径直接返回首页。
	target := "/" + rel
	if info, err := fs.Stat(h.files, rel); err != nil || info.IsDir() {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "地图编辑器静态资源不可用", http.StatusInternalServerError)
			return
		}
		target = "/"
	} else if rel == "index.html" {
		target = "/"
	}
	cloned := r.Clone(r.Context())
	cloned.URL.Path = target
	h.server.ServeHTTP(w, cloned)
}

// mapEditorNextDisabled 在 legacy 模式下明确拒绝新版入口（而非误返回旧单页）。
func mapEditorNextDisabled(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "地图编辑器新版未启用（RCS_MAP_UI=legacy）", http.StatusNotFound)
}
