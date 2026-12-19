package api

// 调度运营工作台（控制台）嵌入页入口：把 web/console 的静态站点挂载到 /console/。
//
// 与地图编辑器一致走 go:embed 体系，但控制台无构建产物（源码即产物），
// 因此不参与 scripts/build-web.sh 与 check-generated.sh 的前端哈希校验。
// 未知前端路径回退 index.html（hash 路由的 SPA 兜底），静态资源按扩展名给 MIME。

import (
	"errors"
	"io/fs"
	"net/http"
	"path"
	"strings"

	console "rcs.local/runtime/web/console"
)

// consoleUIHandler 提供控制台静态站点，挂载前缀固定为 /console/。
type consoleUIHandler struct {
	files  fs.FS
	server http.Handler
}

// newConsoleUIHandler 以 static/ 子目录构造处理器；go:embed 保证构建期文件存在。
func newConsoleUIHandler() http.Handler {
	static, err := fs.Sub(console.StaticFS, "static")
	if err != nil {
		// 仅在嵌入布局被改动时触发，属编译期契约错误。
		panic("控制台静态资源嵌入失败: " + err.Error())
	}
	return &consoleUIHandler{files: static, server: http.FileServerFS(static)}
}

// ServeHTTP 把 /console/ 前缀映射到站点根目录，未知路径回退 index.html。
func (h *consoleUIHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/console")
	rel = strings.TrimPrefix(path.Clean("/"+rel), "/")
	if rel == "" || rel == "." {
		rel = "index.html"
	}
	// 控制台骨架仍在迭代：统一禁止缓存，避免浏览器持有旧模块。
	w.Header().Set("Cache-Control", "no-cache")
	target := "/" + rel
	if info, err := fs.Stat(h.files, rel); err != nil || info.IsDir() {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "控制台静态资源不可用", http.StatusInternalServerError)
			return
		}
		// 未命中的前端路由交给 index.html，由前端路由表决定页面或 404 页。
		target = "/"
	} else if rel == "index.html" {
		target = "/"
	}
	cloned := r.Clone(r.Context())
	cloned.URL.Path = target
	h.server.ServeHTTP(w, cloned)
}
