package maps

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxLayoutBody 限制布局请求体大小（布局含完整路网与库位，按实际联调放大）。
const maxLayoutBody = 64 << 20 // 64 MiB

// Handler 是 rcs-map 的 HTTP 入口：布局接收路由与健康/就绪探针。
// 布局接收路由由布局生成服务调用（00布局结果接收接口.md）；Q04 起支持可选
// 布局令牌（RCS_MAP_LAYOUT_TOKEN）：配置后 Bearer 鉴权，无令牌调用拒绝
// （未配置保持明文兼容既有部署）。
type Handler struct {
	receiver    *LayoutReceiver
	logger      *slog.Logger
	layoutToken string
}

// NewHandler 组装布局接收路由与探针；layoutToken 为空时不启用令牌鉴权。
func NewHandler(receiver *LayoutReceiver, logger *slog.Logger, layoutToken string) http.Handler {
	h := &Handler{receiver: receiver, logger: logger, layoutToken: layoutToken}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/warehouse/layouts/generate", h.layoutGenerate)
	mux.HandleFunc("GET /healthz", h.health)
	mux.HandleFunc("GET /readyz", h.ready)
	return mux
}

// checkLayoutIdentity 校验布局调用方身份：配置令牌后必须携带匹配的 Bearer 令牌，
// 无身份或令牌不符返回 401（Q04 无身份布局调用拒绝）。
func (h *Handler) checkLayoutIdentity(r *http.Request) error {
	if h.layoutToken == "" {
		return nil
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(auth) <= len(prefix) || auth[:len(prefix)] != prefix ||
		auth[len(prefix):] != h.layoutToken {
		return status.Error(codes.Unauthenticated, "AUTHENTICATION_REQUIRED: 缺少或非法布局令牌")
	}
	return nil
}

// layoutGenerate 接收布局生成结果：请求体为原响应 data 对象，响应只有 code/msg。
func (h *Handler) layoutGenerate(w http.ResponseWriter, r *http.Request) {
	if err := h.checkLayoutIdentity(r); err != nil {
		h.respond(w, http.StatusUnauthorized, -1, err.Error())
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxLayoutBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		h.respond(w, http.StatusBadRequest, -1, "布局结果不可用: 请求体过大或读取失败")
		return
	}
	result := h.receiver.Receive(r.Context(), body)
	h.respond(w, result.HTTPStatus, result.Code, result.Msg)
	h.logger.Info("layout received", "status", result.HTTPStatus, "code", result.Code)
}

// respond 写 code/msg 信封（00布局结果接收接口.md §2）。
func (h *Handler) respond(w http.ResponseWriter, httpStatus, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "msg": msg})
}

// health 与 readyz 探针（service 固定为 rcs-map）。
func (h *Handler) health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"service": "rcs-map", "status": "ok"})
}

func (h *Handler) ready(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"service": "rcs-map", "status": "ready"})
}
