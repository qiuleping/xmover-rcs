package api

// 控制台嵌入页入口测试：static 资源可读、未知前端路由回退 index.html、
// 且 /console/ 不需要管理令牌即可取到外壳（数据接口仍需 Bearer）。

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newConsoleTestHandler 构造仅含静态外壳的处理器（不依赖外部 gRPC 客户端）。
func newConsoleTestHandler() http.Handler {
	return NewAdminHandler(Config{SiteID: "site-a"}, nil, nil, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// TestConsoleUI 验证入口、静态资源与 SPA 回退。
func TestConsoleUI(t *testing.T) {
	h := newConsoleTestHandler()

	// 入口页带控制台外壳标记（版本值由前端维护，这里只断言标记名），且不需要 Authorization。
	code, body := getMapUI(t, h, "/console/")
	if code != http.StatusOK || !strings.Contains(body, `name="rcs-console"`) {
		t.Fatalf("/console/ 应返回控制台外壳，实际 %d", code)
	}

	// 模块脚本按扩展名返回可执行 JS。
	code, body = getMapUI(t, h, "/console/assets/app.js")
	if code != http.StatusOK || !strings.Contains(body, "parseHash") {
		t.Fatalf("/console/assets/app.js 应可读，实际 %d", code)
	}

	// 未知前端路由回退 index.html（由前端路由表决定页面或 404 页）。
	code, body = getMapUI(t, h, "/console/tasks/T-20261218-0007")
	if code != http.StatusOK || !strings.Contains(body, `name="rcs-console"`) {
		t.Fatalf("未知路由应回退 index.html，实际 %d", code)
	}

	// 前缀之外不命中该处理器。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/consolex", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("/consolex 不应命中控制台路由，实际 %d", rec.Code)
	}
}
