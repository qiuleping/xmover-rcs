package api

// 22 契约：503 错误必须带稳定 reason，且不得透出内部 gRPC 地址/端口；
// 列表分页兼容 limit 参数名。

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

func newTestAdminHandler() *AdminHandler {
	return &AdminHandler{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestWriteErrSanitizesUnavailable(t *testing.T) {
	h := newTestAdminHandler()
	rec := httptest.NewRecorder()
	h.writeErr(rec, status.Error(codes.Unavailable,
		`connection error: desc = "transport: Error while dialing dial tcp 127.0.0.1:9000"`))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("应为 503，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "127.0.0.1") || strings.Contains(body, "9000") {
		t.Fatalf("503 不应透出内部地址/端口: %s", body)
	}
	if !strings.Contains(body, `"reason":"DEPENDENCY_UNAVAILABLE"`) {
		t.Fatalf("503 必须带稳定 reason: %s", body)
	}
	if !strings.Contains(body, "依赖服务暂不可用") {
		t.Fatalf("503 应使用可对外的说明: %s", body)
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Fatalf("应回显 X-Request-Id")
	}
}

func TestWriteErrKeepsSiteNotReadyReason(t *testing.T) {
	h := newTestAdminHandler()
	st := status.New(codes.Unavailable, "SITE_NOT_READY: 站点处于 WRITE_PAUSED")
	withDetail, err := st.WithDetails(&rcsv1.ErrorDetail{Reason: "SITE_NOT_READY"})
	if err != nil {
		t.Fatalf("构造错误失败: %v", err)
	}
	rec := httptest.NewRecorder()
	h.writeErr(rec, withDetail.Err())
	body := rec.Body.String()
	if !strings.Contains(body, `"reason":"SITE_NOT_READY"`) ||
		!strings.Contains(body, "站点当前状态暂不可用") {
		t.Fatalf("应保留 SITE_NOT_READY 并给对外说明: %s", body)
	}
}

func TestConsolePageSizeLimitAlias(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sites/s/callback-events?limit=7", nil)
	size, err := consolePageSizeFromQuery(req)
	if err != nil || size != 7 {
		t.Fatalf("limit 应作为 pageSize 别名: size=%d err=%v", size, err)
	}
}
