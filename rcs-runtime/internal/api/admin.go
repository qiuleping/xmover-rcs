package api

// D16 地图编辑界面的站点授权管理路由：管理界面经 rcs-api 的站点授权路由访问
// rcs-map，路径相对 /api/v1/sites/{siteId}（08服务间接口契约.md §5）。
// Bearer 令牌鉴权（token:siteId 登记，RCS_API_ADMIN_TOKENS），路径站点必须等于
// 本服务站点；越权（无令牌/令牌站点不符）拒绝。路由代理 rcs-map 的 MapRelease
// gRPC，错误按 08契约 §8 映射为 HTTP 状态（保存冲突 409、校验 400、发布受理 202）。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
)

// maxAdminBody 限制管理路由请求体大小（地图文档含完整路网与库位）。
const maxAdminBody = 64 << 20

// AdminHandler 承载地图管理路由与运维只读路由（D16 管理界面，D17 运维接口）：
// 鉴权、MapRelease 代理、OpsStatus/诊断代理与错误映射。
type AdminHandler struct {
	cfg           Config
	mapClient     rcsv1.MapReleaseClient
	opsClient     rcsv1.OpsStatusClient
	periphClient  rcsv1.PeripheralAdapterClient
	policyClient  rcsv1.PolicyAdminClient
	consoleClient rcsv1.ConsoleOpsClient
	// takeoverReader 是按任务查接管工单的只读端口（未配置时该路由 503）。
	takeoverReader TakeoverReader
	logger         *slog.Logger
	// epoch 从 ingress 门禁读站点代次（发布激活等写操作携带，D18）。
	epoch ha.EpochSource
}

// NewAdminHandler 组装管理路由（rcs-map 未配置时返回依赖不可用；opsClient 用于
// 越权审计登记与运维查询，periphClient 配置后启用诊断路由）。
func NewAdminHandler(cfg Config, mapClient rcsv1.MapReleaseClient,
	opsClient rcsv1.OpsStatusClient, periphClient rcsv1.PeripheralAdapterClient,
	policyClient rcsv1.PolicyAdminClient, logger *slog.Logger) http.Handler {
	return NewAdminHandlerWithConsole(cfg, mapClient, opsClient, periphClient, policyClient, nil, logger)
}

// NewAdminHandlerWithConsole 额外挂载控制台处置路由（22 契约 Q9–Q12）。
// 控制台路由只依赖 consoleClient，不依赖 rcs-map 是否配置。
func NewAdminHandlerWithConsole(cfg Config, mapClient rcsv1.MapReleaseClient,
	opsClient rcsv1.OpsStatusClient, periphClient rcsv1.PeripheralAdapterClient,
	policyClient rcsv1.PolicyAdminClient, consoleClient rcsv1.ConsoleOpsClient,
	logger *slog.Logger) http.Handler {
	return NewAdminHandlerWithConsoleAndTakeoverRead(cfg, mapClient, opsClient, periphClient,
		policyClient, consoleClient, nil, logger)
}

// NewAdminHandlerWithConsoleAndTakeoverRead 在控制台路由基础上挂载接管工单只读查询。
// takeoverReader 为 nil 时该路由返回 503 CONSOLE_TAKEOVER_READ_DISABLED，其余路由不变。
func NewAdminHandlerWithConsoleAndTakeoverRead(cfg Config, mapClient rcsv1.MapReleaseClient,
	opsClient rcsv1.OpsStatusClient, periphClient rcsv1.PeripheralAdapterClient,
	policyClient rcsv1.PolicyAdminClient, consoleClient rcsv1.ConsoleOpsClient,
	takeoverReader TakeoverReader, logger *slog.Logger) http.Handler {
	h := &AdminHandler{cfg: cfg, mapClient: mapClient, opsClient: opsClient,
		periphClient: periphClient, policyClient: policyClient,
		consoleClient: consoleClient, takeoverReader: takeoverReader, logger: logger}
	if cfg.HAGateDir != "" {
		h.epoch = ha.NewGateEpochSource(cfg.HAGateDir, ha.GateIngress)
	}
	mux := http.NewServeMux()
	// 草稿与发布（08契约 §5 路由表）。
	mux.HandleFunc("POST /api/v1/sites/{siteId}/map-drafts", h.createDraft)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/map-drafts/{draftId}", h.getDraft)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/map-drafts/{draftId}/documents/{documentId}", h.getDocument)
	mux.HandleFunc("PUT /api/v1/sites/{siteId}/map-drafts/{draftId}/documents/{documentId}", h.putDocument)
	mux.HandleFunc("DELETE /api/v1/sites/{siteId}/map-drafts/{draftId}/documents/{documentId}", h.deleteDocument)
	mux.HandleFunc("POST /api/v1/sites/{siteId}/map-drafts/{draftId}/validate", h.validateDraft)
	mux.HandleFunc("POST /api/v1/sites/{siteId}/releases", h.requestRelease)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/releases/{activationId}", h.getRelease)
	// 地图编辑器扩展路由（D08/D09 地图侧，§5 RPC 与 HTTP 映射）。
	mux.HandleFunc("PATCH /api/v1/sites/{siteId}/map-drafts/{draftId}/documents", h.applyDraftChanges)
	mux.HandleFunc("POST /api/v1/sites/{siteId}/map-drafts/{draftId}/route-preview", h.previewRoute)
	mux.HandleFunc("POST /api/v1/sites/{siteId}/map-drafts/{draftId}/imports/preview", h.previewImport)
	mux.HandleFunc("POST /api/v1/sites/{siteId}/map-drafts/{draftId}/imports/{importId}/apply", h.applyImport)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/map-drafts/{draftId}/export", h.exportDraft)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/map-drafts/{draftId}/diff", h.draftDiff)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/releases", h.listReleases)
	// 运维只读路由（D17：监控链路/回传积压/诊断缺样/业务影响/按 ID 审计）。
	mux.HandleFunc("GET /api/v1/sites/{siteId}/ops/status", h.opsStatus)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/ops/outbox-backlog", h.opsOutboxBacklog)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/ops/diagnostics", h.opsDiagnostics)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/ops/audit", h.opsAudit)
	// 策略配置生产入口（20 提案 §11）：写入/移除与按版本读取（独立策略令牌鉴权）。
	mux.HandleFunc("PUT /api/v1/sites/{siteId}/policy-configs/{kind}", h.setPolicyConfig)
	mux.HandleFunc("GET /api/v1/sites/{siteId}/policy-config", h.getPolicyConfig)
	// 调度运营工作台（控制台骨架，嵌入页；/console/ 只提供静态外壳，数据走 /api/）。
	mux.Handle("GET /console/", newConsoleUIHandler())
	// 控制台处置路由（22 契约 Q9–Q12）：只接受 RCS_API_CONSOLE_TOKENS。
	h.registerConsoleRoutes(mux)
	// 地图编辑器静态界面（D16 前端；D16-2 增加 RCS_MAP_UI 三态开关）。
	// legacy：旧 /ui/ 单页，/ui/next/ 明确 404；new：两条路径均指向 Vue 产物；
	// both：旧单页与新入口并存。
	mapUI := newMapUIHandler()
	switch h.cfg.mapUIMode() {
	case mapUINew:
		mux.Handle("GET /ui/", mapUI)
		mux.Handle("GET /ui/next/", mapUI)
	case mapUIBoth:
		mux.HandleFunc("GET /ui/", h.mapEditorUI)
		mux.Handle("GET /ui/next/", mapUI)
	default:
		mux.HandleFunc("GET /ui/", h.mapEditorUI)
		mux.HandleFunc("GET /ui/next/", mapEditorNextDisabled)
	}
	return mux
}

// authorize 校验 Bearer 令牌与路径站点：未登记令牌 401，令牌站点或路径站点与
// 本服务站点不符 403（08契约 §1 站点授权）。越权失败记录 denied 审计（D17：
// 越权调用失败并可按请求 ID 审计），登记经核心 OpsStatus.RecordAudit 落库。
func (h *AdminHandler) authorize(r *http.Request, siteID string) (string, error) {
	if h.mapClient == nil {
		h.recordDeniedAudit(r, siteID, "", "error:DEPENDENCY_UNAVAILABLE")
		return "", status.Error(codes.Unavailable, "DEPENDENCY_UNAVAILABLE: 未配置 rcs-map 地址")
	}
	if siteID != h.cfg.SiteID {
		h.recordDeniedAudit(r, siteID, "", "denied:SITE_ACCESS_DENIED")
		return "", status.Error(codes.PermissionDenied, "SITE_ACCESS_DENIED: 路径站点与网关站点不符")
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		h.recordDeniedAudit(r, siteID, "", "denied:UNAUTHORIZED")
		return "", status.Error(codes.Unauthenticated, "UNAUTHORIZED: 缺少管理令牌")
	}
	token := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	registered, ok := h.cfg.AdminTokens[token]
	if !ok {
		h.recordDeniedAudit(r, siteID, operatorID(token), "denied:UNAUTHORIZED")
		return "", status.Error(codes.Unauthenticated, "UNAUTHORIZED: 管理令牌未登记")
	}
	if registered != siteID {
		h.recordDeniedAudit(r, siteID, operatorID(token), "denied:FORBIDDEN")
		return "", status.Error(codes.PermissionDenied, "FORBIDDEN: 令牌站点与路径站点不符")
	}
	return token, nil
}

// recordDeniedAudit 尽力而为地登记越权审计（核心 OpsStatus 落库，失败仅记录日志）。
func (h *AdminHandler) recordDeniedAudit(r *http.Request, siteID, principal, result string) {
	if h.opsClient == nil {
		return
	}
	reqID := r.Header.Get("X-Request-Id")
	if reqID == "" {
		reqID = adminRequestID()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if _, err := h.opsClient.RecordAudit(ctx, &rcsv1.RecordAuditRequest{
		Context: &rcsv1.RequestContext{SiteId: siteID, RequestId: reqID},
		Record: &rcsv1.AuditRecord{
			RequestId: reqID, PrincipalId: principal, Action: "admin.access",
			ObjectKey: r.URL.Path, Result: result,
		},
	}); err != nil {
		h.logger.Warn("admin denied audit failed", "path", r.URL.Path, "error", err)
	}
}

// operatorID 从管理令牌派生稳定的非机密操作者标识（哈希前缀，不落原始令牌）。
func operatorID(token string) string {
	if token == "" {
		return "admin:unknown"
	}
	sum := sha256.Sum256([]byte(token))
	return "admin:" + hex.EncodeToString(sum[:8])
}

// reqContext 构造内部请求上下文与操作身份（principalId 用令牌派生标识，D17 防凭据泄漏）。
func (h *AdminHandler) reqContext(siteID, token string, r *http.Request) (*rcsv1.RequestContext, *rcsv1.BusinessActor) {
	requestID := r.Header.Get("X-Request-Id")
	if requestID == "" {
		requestID = adminRequestID()
	}
	reqCtx := &rcsv1.RequestContext{SiteId: siteID, RequestId: requestID}
	if h.epoch != nil {
		// D18：发布激活等写操作按 ingress 门禁声明的站点代次提交。
		reqCtx.DispatchEpoch = h.epoch()
	}
	return reqCtx,
		&rcsv1.BusinessActor{PrincipalId: operatorID(token)}
}

// adminRequestID 生成管理请求流水号（审计与幂等关联）。
func adminRequestID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	return hex.EncodeToString(b)
}

// ---------- 草稿与文档 ----------

// createDraft 创建草稿：body {operationId, baseReleaseId?}；返回 DraftView。
func (h *AdminHandler) createDraft(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	body, err := readBody(w, r)
	if err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: "+err.Error()))
		return
	}
	var in struct {
		OperationId   string `json:"operationId"`
		BaseReleaseId string `json:"baseReleaseId"`
	}
	if err := json.Unmarshal(body, &in); err != nil || in.OperationId == "" {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 operationId"))
		return
	}
	req := &rcsv1.CreateDraftRequest{Context: reqCtx, Actor: actor, OperationId: in.OperationId}
	if in.BaseReleaseId != "" {
		req.BaseReleaseId = &in.BaseReleaseId
	}
	view, err := h.mapClient.CreateDraft(r.Context(), req)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.logger.Info("admin draft created", "siteId", siteID, "draftId", view.GetDraftId())
	h.writeJSON(w, http.StatusCreated, view)
}

// getDraft 返回草稿视图（前端刷新持久化加载入口）。
func (h *AdminHandler) getDraft(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, _ := h.reqContext(siteID, token, r)
	view, err := h.mapClient.GetDraft(r.Context(), &rcsv1.GetDraftRequest{
		Context: reqCtx, DraftId: r.PathValue("draftId"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeJSON(w, http.StatusOK, view)
}

// getDocument 按草稿版本返回文档内容（?revision=N，缺省用 0 表示未知版本由服务端处理）。
func (h *AdminHandler) getDocument(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, _ := h.reqContext(siteID, token, r)
	revision, _ := strconv.ParseUint(r.URL.Query().Get("revision"), 10, 64)
	doc, err := h.mapClient.GetDraftDocument(r.Context(), &rcsv1.GetDraftDocumentRequest{
		Context: reqCtx, DraftId: r.PathValue("draftId"),
		DraftRevision: revision, DocumentId: r.PathValue("documentId"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeJSON(w, http.StatusOK, doc)
}

// putDocument 保存/覆盖文档：body {operationId, expectedDraftRevision, document}，
// document 为 MapDocument JSON；版本不匹配返回 409（保存冲突）。
func (h *AdminHandler) putDocument(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	body, err := readBody(w, r)
	if err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: "+err.Error()))
		return
	}
	var in struct {
		OperationId           string          `json:"operationId"`
		ExpectedDraftRevision uint64          `json:"expectedDraftRevision"`
		Document              json.RawMessage `json:"document"`
		WriterSchemaVersion   string          `json:"writerSchemaVersion"`
	}
	if err := json.Unmarshal(body, &in); err != nil || in.OperationId == "" || len(in.Document) == 0 {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 operationId 或 document"))
		return
	}
	var md rcsv1.MapDocument
	if err := protojson.Unmarshal(in.Document, &md); err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 文档解析失败: "+err.Error()))
		return
	}
	doc := &rcsv1.DraftDocument{
		DocumentId: r.PathValue("documentId"),
		Content:    &rcsv1.DraftDocument_MapDocument{MapDocument: &md},
	}
	view, err := h.mapClient.UpdateDraftDocument(r.Context(), &rcsv1.UpdateDraftDocumentRequest{
		Context: reqCtx, Actor: actor, OperationId: in.OperationId, DraftId: r.PathValue("draftId"),
		ExpectedDraftRevision: in.ExpectedDraftRevision,
		Change:                &rcsv1.UpdateDraftDocumentRequest_PutDocument{PutDocument: doc},
		WriterSchemaVersion:   in.WriterSchemaVersion,
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.logger.Info("admin document saved", "siteId", siteID, "draftId", r.PathValue("draftId"),
		"revision", view.GetDraftRevision())
	h.writeJSON(w, http.StatusOK, view)
}

// deleteDocument 删除文档：query operationId/expectedDraftRevision。
func (h *AdminHandler) deleteDocument(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	expected, _ := strconv.ParseUint(r.URL.Query().Get("expectedDraftRevision"), 10, 64)
	view, err := h.mapClient.UpdateDraftDocument(r.Context(), &rcsv1.UpdateDraftDocumentRequest{
		Context: reqCtx, Actor: actor, OperationId: r.URL.Query().Get("operationId"),
		DraftId: r.PathValue("draftId"), ExpectedDraftRevision: expected,
		Change: &rcsv1.UpdateDraftDocumentRequest_RemoveDocumentId{
			RemoveDocumentId: r.PathValue("documentId"),
		},
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeJSON(w, http.StatusOK, view)
}

// validateDraft 校验指定草稿版本：body {draftRevision}；返回报告与定位问题。
func (h *AdminHandler) validateDraft(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	body, err := readBody(w, r)
	if err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: "+err.Error()))
		return
	}
	var in struct {
		DraftRevision uint64 `json:"draftRevision"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 draftRevision"))
		return
	}
	report, err := h.mapClient.ValidateDraft(r.Context(), &rcsv1.ValidateDraftRequest{
		Context: reqCtx, Actor: actor, DraftId: r.PathValue("draftId"), DraftRevision: in.DraftRevision,
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	// 校验未通过按 422 返回报告（前端展示定位问题）。
	statusCode := http.StatusOK
	if !report.GetPassed() {
		statusCode = http.StatusUnprocessableEntity
	}
	h.writeJSON(w, statusCode, report)
}

// ---------- 发布与回退 ----------

// requestRelease 发布（引用草稿）或回退（rollbackReleaseId）；body 二选一。
// 受理成功返回 202 + ReleaseView，后续按原 activationId 查询最终状态。
func (h *AdminHandler) requestRelease(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	body, err := readBody(w, r)
	if err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: "+err.Error()))
		return
	}
	var in struct {
		OperationId                string `json:"operationId"`
		DraftId                    string `json:"draftId"`
		DraftRevision              uint64 `json:"draftRevision"`
		RollbackReleaseId          string `json:"rollbackReleaseId"`
		ExpectedActiveActivationId string `json:"expectedActiveActivationId"`
	}
	if err := json.Unmarshal(body, &in); err != nil || in.OperationId == "" {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 operationId"))
		return
	}
	req := &rcsv1.RequestReleaseRequest{
		Context: reqCtx, Actor: actor, OperationId: in.OperationId,
	}
	if in.ExpectedActiveActivationId != "" {
		req.ExpectedActiveActivationId = &in.ExpectedActiveActivationId
	}
	switch {
	case in.RollbackReleaseId != "":
		req.Target = &rcsv1.RequestReleaseRequest_RollbackReleaseId{RollbackReleaseId: in.RollbackReleaseId}
	case in.DraftId != "":
		req.Target = &rcsv1.RequestReleaseRequest_Draft{
			Draft: &rcsv1.DraftRevision{DraftId: in.DraftId, DraftRevision: in.DraftRevision},
		}
	default:
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少发布目标（draftId 或 rollbackReleaseId）"))
		return
	}
	view, err := h.mapClient.RequestRelease(r.Context(), req)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.logger.Info("admin release requested", "siteId", siteID, "activationId", view.GetActivationId())
	h.writeJSON(w, http.StatusAccepted, view)
}

// getRelease 按激活 ID 查询发布最终状态（前端轮询发布状态）。
func (h *AdminHandler) getRelease(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorize(r, siteID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	view, err := h.mapClient.GetRelease(r.Context(), &rcsv1.GetReleaseRequest{
		Context: reqCtx, Actor: actor, ActivationId: r.PathValue("activationId"),
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.writeJSON(w, http.StatusOK, view)
}

// ---------- 通用 ----------

// readBody 读取并限制请求体大小。
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAdminBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	return body, nil
}

// writeJSON 以 protojson 编码响应对象（lowerCamelCase 字段）。
func (h *AdminHandler) writeJSON(w http.ResponseWriter, httpStatus int, msg proto.Message) {
	raw, err := protojson.Marshal(msg)
	if err != nil {
		h.writeErr(w, status.Error(codes.Internal, "INTERNAL_ERROR: 响应编码失败"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_, _ = w.Write(raw)
}

// writeErr 把 MapRelease 错误映射为 HTTP 状态与 code/msg 信封（08契约 §8）。
func (h *AdminHandler) writeErr(w http.ResponseWriter, err error) {
	requestID := strings.TrimSpace(w.Header().Get("X-Request-Id"))
	if requestID == "" {
		requestID = adminRequestID()
		w.Header().Set("X-Request-Id", requestID)
	}
	st, ok := status.FromError(err)
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "INTERNAL", "msg": "管理服务不可用", "requestId": requestID,
		})
		return
	}
	httpStatus := http.StatusInternalServerError
	switch st.Code() {
	case codes.NotFound:
		httpStatus = http.StatusNotFound
	case codes.InvalidArgument:
		httpStatus = http.StatusBadRequest
	case codes.AlreadyExists, codes.FailedPrecondition, codes.Aborted:
		httpStatus = http.StatusConflict
	case codes.ResourceExhausted:
		// 试算预算/并发耗尽：429 + Retry-After（M7）。
		httpStatus = http.StatusTooManyRequests
	case codes.Unimplemented:
		// 旧服务未实现新方法：501，调用方按版本不一致处理。
		httpStatus = http.StatusNotImplemented
	case codes.PermissionDenied:
		httpStatus = http.StatusForbidden
	case codes.Unauthenticated:
		httpStatus = http.StatusUnauthorized
	case codes.Unavailable, codes.DeadlineExceeded:
		httpStatus = http.StatusServiceUnavailable
	}
	h.logger.Warn("admin route rejected", "reason", st.Message(), "code", st.Code().String())
	w.Header().Set("Content-Type", "application/json")
	if st.Code() == codes.ResourceExhausted {
		// 退避提示：预算恢复后按同一业务键重试（不半途改用新修订）。
		w.Header().Set("Retry-After", "1")
	}
	// 错误信封：code/msg 保持既有形状，统一附 requestId（同时保留
	// X-Request-Id 响应头）；策略错误额外透传 ErrorDetail 的稳定原因码与
	// 校验问题（20 提案 §7.2，22 契约 §7.5）。
	reason := ""
	envelope := map[string]any{
		"code": st.Code().String(), "msg": st.Message(), "requestId": requestID,
	}
	for _, d := range st.Details() {
		detail, ok := d.(*rcsv1.ErrorDetail)
		if !ok {
			continue
		}
		if detail.GetReason() != "" {
			reason = detail.GetReason()
			envelope["reason"] = reason
		}
		if len(detail.GetIssues()) > 0 {
			envelope["issues"] = detail.GetIssues()
		}
		// 22 契约 §2.3/§7.5：透传可重试提示，并同步 Retry-After 响应头。
		if detail.RetryAfterMs != nil {
			envelope["retryAfterMs"] = detail.GetRetryAfterMs()
			seconds := (detail.GetRetryAfterMs() + 999) / 1000
			if seconds < 1 {
				seconds = 1
			}
			w.Header().Set("Retry-After", strconv.FormatUint(uint64(seconds), 10))
		}
	}
	// 503 必须带稳定 reason，且 msg 只给可对外说明，不透出内部地址/端口。
	if st.Code() == codes.Unavailable || st.Code() == codes.DeadlineExceeded {
		if reason == "" {
			reason = "DEPENDENCY_UNAVAILABLE"
		}
		envelope["reason"] = reason
		envelope["msg"] = safeUnavailableMessage(reason)
	}
	// 5xx 统一不透出底层连接串等内部细节。
	if st.Code() == codes.Internal || st.Code() == codes.DataLoss {
		if reason == "" {
			reason = "INTERNAL_ERROR"
		}
		envelope["reason"] = reason
		envelope["msg"] = "服务内部错误，请联系运维并提供 requestId"
		if reason == "ARTIFACT_DIGEST_MISMATCH" {
			// 制品被篡改或写入不完整：提示重新导出，不影响其他内部错误文案。
			envelope["msg"] = "导出制品校验失败，请重新导出"
		}
	}
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(envelope)
}

// safeUnavailableMessage 返回可对外的 503 说明，避免透出 gRPC 地址/端口。
func safeUnavailableMessage(reason string) string {
	switch reason {
	case "SITE_NOT_READY":
		return "站点当前状态暂不可用，请稍后重试"
	case "NOT_PRODUCER":
		return "当前节点不是生产节点，请稍后重试"
	case "CONSOLE_DISABLED":
		return "控制台能力未启用"
	case "DEPENDENCY_UNAVAILABLE":
		return "依赖服务暂不可用，请稍后重试"
	default:
		return "服务暂不可用，请稍后重试"
	}
}

// ---------- 策略配置生产入口（20 提案 §8/§11） ----------

// authorizePolicy 校验策略路由令牌：写路由只接受 RCS_API_POLICY_ADMIN_TOKENS，
// 读路由接受策略令牌或只读运维令牌。未配置策略入口按依赖不可用返回。
func (h *AdminHandler) authorizePolicy(r *http.Request, siteID string, write bool) (string, error) {
	if h.policyClient == nil {
		h.recordDeniedAudit(r, siteID, "", "error:POLICY_ADMIN_DISABLED")
		return "", status.Error(codes.Unavailable, "POLICY_ADMIN_DISABLED: 未配置策略管理入口")
	}
	// 未配置策略写令牌时写路由整体不可用（不得回退到只读运维令牌）。
	if write && len(h.cfg.PolicyAdminTokens) == 0 {
		h.recordDeniedAudit(r, siteID, "", "error:POLICY_ADMIN_DISABLED")
		return "", status.Error(codes.Unavailable, "POLICY_ADMIN_DISABLED: 未配置策略写令牌")
	}
	if !write && len(h.cfg.PolicyAdminTokens) == 0 && len(h.cfg.AdminTokens) == 0 {
		h.recordDeniedAudit(r, siteID, "", "error:POLICY_ADMIN_DISABLED")
		return "", status.Error(codes.Unavailable, "POLICY_ADMIN_DISABLED: 未配置策略读取令牌")
	}
	if siteID != h.cfg.SiteID {
		h.recordDeniedAudit(r, siteID, "", "denied:SITE_ACCESS_DENIED")
		return "", status.Error(codes.PermissionDenied, "SITE_ACCESS_DENIED: 路径站点与网关站点不符")
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		h.recordDeniedAudit(r, siteID, "", "denied:UNAUTHORIZED")
		return "", status.Error(codes.Unauthenticated, "UNAUTHORIZED: 缺少管理令牌")
	}
	token := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	if registered, ok := h.cfg.PolicyAdminTokens[token]; ok {
		if registered != siteID {
			h.recordDeniedAudit(r, siteID, operatorID(token), "denied:FORBIDDEN")
			return "", status.Error(codes.PermissionDenied, "FORBIDDEN: 令牌站点与路径站点不符")
		}
		return token, nil
	}
	// 只读运维令牌：可读不可写。
	if opsSite, isOps := h.cfg.AdminTokens[token]; isOps {
		if write {
			h.recordDeniedAudit(r, siteID, operatorID(token), "denied:FORBIDDEN")
			return "", status.Error(codes.PermissionDenied,
				"FORBIDDEN: 只读运维令牌不得写入策略配置")
		}
		if opsSite != siteID {
			h.recordDeniedAudit(r, siteID, operatorID(token), "denied:FORBIDDEN")
			return "", status.Error(codes.PermissionDenied, "FORBIDDEN: 令牌站点与路径站点不符")
		}
		return token, nil
	}
	h.recordDeniedAudit(r, siteID, operatorID(token), "denied:UNAUTHORIZED")
	return "", status.Error(codes.Unauthenticated, "UNAUTHORIZED: 管理令牌未登记")
}

// policyWriteReply 是策略写入响应：disposition 输出 created/replayed（20 提案 R4）。
type policyWriteReply struct {
	SiteID         string `json:"siteId"`
	PolicyRevision uint64 `json:"policyRevision"`
	Disposition    string `json:"disposition"`
}

// policyConfigViewJSON 是策略读取响应的 JSON 形状：版本号为十进制数字。
type policyConfigViewJSON struct {
	PolicyRevision uint64                 `json:"policyRevision"`
	LatestRevision uint64                 `json:"latestRevision"`
	Configs        []policyKindConfigJSON `json:"configs"`
}

// policyKindConfigJSON 是单条策略配置的 JSON 形状。
type policyKindConfigJSON struct {
	Kind                          string         `json:"kind"`
	DomainID                      string         `json:"domainId"`
	PolicyID                      string         `json:"policyId"`
	ImplementationVersion         string         `json:"implementationVersion"`
	InterfaceVersion              string         `json:"interfaceVersion"`
	FallbackPolicyID              string         `json:"fallbackPolicyId"`
	FallbackImplementationVersion string         `json:"fallbackImplementationVersion"`
	Parameters                    map[string]any `json:"parameters"`
	Enabled                       bool           `json:"enabled"`
	Inherited                     bool           `json:"inherited"`
}

// setPolicyConfig 写入/移除策略配置：PUT /api/v1/sites/{siteId}/policy-configs/{kind}。
// kind 只取路径（忽略 body 同名字段）；operationId 为幂等键。
func (h *AdminHandler) setPolicyConfig(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorizePolicy(r, siteID, true)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, actor := h.reqContext(siteID, token, r)
	body, err := readBody(w, r)
	if err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: "+err.Error()))
		return
	}
	var in struct {
		OperationID                   string         `json:"operationId"`
		DomainID                      string         `json:"domainId"`
		PolicyID                      string         `json:"policyId"`
		ImplementationVersion         string         `json:"implementationVersion"`
		InterfaceVersion              string         `json:"interfaceVersion"`
		FallbackPolicyID              string         `json:"fallbackPolicyId"`
		FallbackImplementationVersion string         `json:"fallbackImplementationVersion"`
		Parameters                    map[string]any `json:"parameters"`
		Enabled                       *bool          `json:"enabled"`
		ExpectedRevision              *uint64        `json:"expectedRevision"`
		Remove                        bool           `json:"remove"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 请求体解析失败"))
		return
	}
	req := &rcsv1.SetPolicyConfigRequest{
		Context: reqCtx, Actor: actor, OperationId: in.OperationID,
		Kind: r.PathValue("kind"), DomainId: in.DomainID, PolicyId: in.PolicyID,
		ImplementationVersion:         in.ImplementationVersion,
		InterfaceVersion:              in.InterfaceVersion,
		FallbackPolicyId:              in.FallbackPolicyID,
		FallbackImplementationVersion: in.FallbackImplementationVersion,
		ExpectedRevision:              in.ExpectedRevision,
		Remove:                        in.Remove,
	}
	// enabled 为必填（remove=true 忽略）：缺省不按 false 落库，避免误停用主策略。
	if !in.Remove {
		if in.Enabled == nil {
			h.writeErr(w, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 enabled"))
			return
		}
		req.Enabled = *in.Enabled
	}
	if len(in.Parameters) > 0 {
		params, err := structpb.NewStruct(in.Parameters)
		if err != nil {
			h.writeErr(w, status.Error(codes.InvalidArgument,
				"INVALID_PARAMS: 参数解析失败: "+err.Error()))
			return
		}
		req.Parameters = params
	}
	reply, err := h.policyClient.SetPolicyConfig(r.Context(), req)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.logger.Info("admin policy config saved", "siteId", siteID, "kind", req.GetKind(),
		"revision", reply.GetPolicyRevision(), "disposition", reply.GetDisposition().String())
	h.writeRawJSON(w, http.StatusOK, policyWriteReply{
		SiteID: siteID, PolicyRevision: reply.GetPolicyRevision(),
		Disposition: policyDisposition(reply.GetDisposition()),
	})
}

// getPolicyConfig 按版本读取策略配置：GET /api/v1/sites/{siteId}/policy-config。
func (h *AdminHandler) getPolicyConfig(w http.ResponseWriter, r *http.Request) {
	siteID := r.PathValue("siteId")
	token, err := h.authorizePolicy(r, siteID, false)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reqCtx, _ := h.reqContext(siteID, token, r)
	revision, err := parseUintQuery(r, "revision")
	if err != nil {
		h.writeErr(w, err)
		return
	}
	view, err := h.policyClient.GetPolicyConfig(r.Context(), &rcsv1.GetPolicyConfigRequest{
		Context: reqCtx, DomainId: r.URL.Query().Get("domainId"), Revision: revision,
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	reply := policyConfigViewJSON{
		PolicyRevision: view.GetPolicyRevision(), LatestRevision: view.GetLatestRevision(),
		Configs: make([]policyKindConfigJSON, 0, len(view.GetConfigs())),
	}
	for _, c := range view.GetConfigs() {
		reply.Configs = append(reply.Configs, policyKindConfigJSON{
			Kind: c.GetKind(), DomainID: c.GetDomainId(), PolicyID: c.GetPolicyId(),
			ImplementationVersion:         c.GetImplementationVersion(),
			InterfaceVersion:              c.GetInterfaceVersion(),
			FallbackPolicyID:              c.GetFallbackPolicyId(),
			FallbackImplementationVersion: c.GetFallbackImplementationVersion(),
			Parameters:                    c.GetParameters().AsMap(),
			Enabled:                       c.GetEnabled(), Inherited: c.GetInherited(),
		})
	}
	h.writeRawJSON(w, http.StatusOK, reply)
}

// policyDisposition 把 proto 枚举映射为 HTTP 输出键（created/replayed）。
func policyDisposition(d rcsv1.SubmissionDisposition) string {
	switch d {
	case rcsv1.SubmissionDisposition_SUBMISSION_CREATED:
		return "created"
	case rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED:
		return "replayed"
	default:
		return "unspecified"
	}
}

// parseUintQuery 解析无符号十进制查询参数（缺省 0）。
func parseUintQuery(r *http.Request, key string) (uint64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, status.Error(codes.InvalidArgument, "INVALID_REQUEST: "+key+" 非法")
	}
	return v, nil
}

// writeRawJSON 以 encoding/json 编码响应（策略路由需要十进制版本号与自定义键名，
// 不使用 protojson 的 64 位字符串映射）。
func (h *AdminHandler) writeRawJSON(w http.ResponseWriter, httpStatus int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		h.writeErr(w, status.Error(codes.Internal, "INTERNAL_ERROR: 响应编码失败"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_, _ = w.Write(raw)
}

// mapEditorUI 提供地图编辑器静态界面（D16 前端单页，源码见 ui_html.go）。
func (h *AdminHandler) mapEditorUI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(mapEditorHTML))
}
