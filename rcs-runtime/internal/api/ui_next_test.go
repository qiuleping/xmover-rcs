package api

// D16-2 入口骨架测试：RCS_MAP_UI 三态开关下的 /ui/ 与 /ui/next/ 行为，
// 以及 SPA 未知路由回退 index.html。旧单页行为在 legacy/both 下保持不变。

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newMapUITestHandler 构造仅用于界面路由的处理器（不依赖外部 gRPC 客户端）。
func newMapUITestHandler(mode string) http.Handler {
	return NewAdminHandler(Config{SiteID: "site-a", MapUI: mode}, nil, nil, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// getMapUI 请求指定路径并返回状态码与响应体。
func getMapUI(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

// TestMapEditorUIStates 验证 legacy/new/both 三态下两条入口的指向。
func TestMapEditorUIStates(t *testing.T) {
	// 新版产物由 Vite 构建，index.html 带有区分标记；旧单页不含该标记。
	const nextMarker = `content="next"`

	t.Run("legacy 默认", func(t *testing.T) {
		h := newMapUITestHandler(mapUILegacy)
		if code, body := getMapUI(t, h, "/ui/"); code != http.StatusOK || strings.Contains(body, nextMarker) {
			t.Fatalf("legacy /ui/ 应返回旧单页，实际 %d", code)
		}
		if code, _ := getMapUI(t, h, "/ui/next/"); code != http.StatusNotFound {
			t.Fatalf("legacy /ui/next/ 应 404，实际 %d", code)
		}
	})

	t.Run("new 两条路径均指向新版", func(t *testing.T) {
		h := newMapUITestHandler(mapUINew)
		for _, path := range []string{"/ui/", "/ui/next/", "/ui/next/maps/F1"} {
			code, body := getMapUI(t, h, path)
			if code != http.StatusOK || !strings.Contains(body, nextMarker) {
				t.Fatalf("new %s 应返回新版 index.html，实际 %d", path, code)
			}
		}
	})

	t.Run("both 旧新并存", func(t *testing.T) {
		h := newMapUITestHandler(mapUIBoth)
		if code, body := getMapUI(t, h, "/ui/"); code != http.StatusOK || strings.Contains(body, nextMarker) {
			t.Fatalf("both /ui/ 应保留旧单页，实际 %d", code)
		}
		if code, body := getMapUI(t, h, "/ui/next/"); code != http.StatusOK || !strings.Contains(body, nextMarker) {
			t.Fatalf("both /ui/next/ 应返回新版，实际 %d", code)
		}
	})
}

// TestLoadConfigMapUI 验证 RCS_MAP_UI 缺省 legacy、合法值透传、非法值报错。
func TestLoadConfigMapUI(t *testing.T) {
	base := map[string]string{
		"RCS_SITE_ID":       "site-a",
		"RCS_WMS_CLIENT_ID": "wms-a",
		"RCS_CORE_ADDR":     "127.0.0.1:9000",
	}
	load := func(ui string) (Config, error) {
		return LoadConfig(func(key string) string {
			if key == "RCS_MAP_UI" {
				return ui
			}
			return base[key]
		})
	}
	if cfg, err := load(""); err != nil || cfg.MapUI != mapUILegacy {
		t.Fatalf("缺省应 legacy，实际 %q err=%v", cfg.MapUI, err)
	}
	for _, mode := range []string{mapUILegacy, mapUINew, mapUIBoth} {
		if cfg, err := load(mode); err != nil || cfg.MapUI != mode {
			t.Fatalf("%s 应透传，实际 %q err=%v", mode, cfg.MapUI, err)
		}
	}
	if _, err := load("v2"); err == nil {
		t.Fatal("非法 RCS_MAP_UI 应报错")
	}
}
