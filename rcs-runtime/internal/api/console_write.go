package api

// D23/D24 控制台处置写路由（V1.2）：取消/暂停/恢复/改派、接管创建/确认/强制恢复，
// 以及双人确认令牌的签发入口。
//
// 鉴权与只读路由一致：只接受 RCS_API_CONSOLE_TOKENS 登记的 Bearer 令牌，路径站点
// 必须与令牌站点一致；动作级授权由核心按 `console_grants` 判定（七个细码，单人
// 实名 + 逐条审计）。本层只做接入认证、参数校验、禁止字段拒绝与错误映射：
//   - 403：动作码未授权 / 站点越权（核心 ACTION_ACCESS_DENIED / SITE_ACCESS_DENIED）；
//   - 409：状态冲突、边界冲突、双人确认缺失或无效（FailedPrecondition/Aborted）；
//   - 200：动作已受理（`operation.state` 用 ACCEPTED/APPLYING/SUCCEEDED 表达进展）。
//
// 确认令牌从 HTTP 入参 `confirmationToken` 原样透传到核心，不在本层判定；
// 令牌原文只在签发响应里出现一次，本层不写日志、不落审计明细。

import (
	"net/http"
	"strings"

	"google.golang.org/grpc/codes"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// registerConsoleWriteRoutes 挂载 D23/D24 七个动作与令牌签发路由。
func (h *AdminHandler) registerConsoleWriteRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/sites/{siteId}/console/tasks/{taskId}/cancel",
		h.consoleTaskAction("task.cancel"))
	mux.HandleFunc("POST /api/v1/sites/{siteId}/console/tasks/{taskId}/pause",
		h.consoleTaskAction("task.pause"))
	mux.HandleFunc("POST /api/v1/sites/{siteId}/console/tasks/{taskId}/resume",
		h.consoleTaskAction("task.resume"))
	mux.HandleFunc("POST /api/v1/sites/{siteId}/console/tasks/{taskId}/reassign",
		h.consoleTaskAction("task.reassign"))
	mux.HandleFunc("POST /api/v1/sites/{siteId}/console/task-action-tokens",
		h.consoleIssueTaskActionToken)
	mux.HandleFunc("POST /api/v1/sites/{siteId}/console/takeovers", h.consoleCreateTakeover)
	mux.HandleFunc("POST /api/v1/sites/{siteId}/console/takeovers/{takeoverId}/confirm",
		h.consoleConfirmTakeover)
	// N04 第三段强制恢复：双人确认 + 必填 forceNote，成功后工单 SETTLED、任务回 READY。
	mux.HandleFunc("POST /api/v1/sites/{siteId}/console/takeovers/{takeoverId}/recover",
		h.consoleRecoverTakeover)
	// D18/L-01 降级授权授予与撤销：V1.1 闭项的受控写入口（显式授权，非默认能力）。
	h.registerConsoleDegradedRoutes(mux)
}

// consoleForbiddenTaskFields 是任务动作请求体禁止出现的字段：客户端不得声明
// “不载货/无在途/强制覆盖”等现场事实，双人确认与阶段判定只认核心库内证据。
var consoleForbiddenTaskFields = []string{
	"payload", "override", "force", "skipEvidence", "clearUnknown", "markFree",
	"batch", "cargoOnBoard", "holdCargo", "inFlight", "state",
}

// consoleTaskActionBody 是四个任务动作共用的请求体。
type consoleTaskActionBody struct {
	OperationId         string  `json:"operationId"`
	ExpectedTaskVersion *uint64 `json:"expectedTaskVersion"`
	Reason              string  `json:"reason"`
	ConfirmationToken   string  `json:"confirmationToken"`
}

// consoleTaskAction 返回单个任务动作的 HTTP 处理器（动作码在路由注册时固定）。
func (h *AdminHandler) consoleTaskAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		reqCtx, actor, ok := h.openConsole(w, r, action)
		if !ok {
			return
		}
		var in consoleTaskActionBody
		if _, err := decodeConsoleBody(w, r, &in, consoleForbiddenTaskFields...); err != nil {
			h.writeErr(w, err)
			return
		}
		if strings.TrimSpace(in.OperationId) == "" {
			h.writeErr(w, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST",
				"缺少 operationId", nil))
			return
		}
		reply, err := h.consoleClient.ApplyTaskAction(r.Context(), &rcsv1.ApplyTaskActionRequest{
			Context: reqCtx, Actor: actor, OperationId: in.OperationId,
			Action: action, TaskId: r.PathValue("taskId"),
			ExpectedTaskVersion: in.ExpectedTaskVersion, Reason: in.Reason,
			ConfirmationToken: in.ConfirmationToken,
		})
		if err != nil {
			h.writeErr(w, err)
			return
		}
		h.logger.Info("console task action applied", "siteId", reqCtx.GetSiteId(),
			"action", action, "taskId", r.PathValue("taskId"),
			"operationId", in.OperationId, "state", reply.GetOperation().GetState().String())
		h.writeConsoleJSON(w, http.StatusOK, reply, false)
	}
}

// consoleTokenBody 是确认令牌签发请求体。
type consoleTokenBody struct {
	OperationId string `json:"operationId"`
	Action      string `json:"action"`
	TargetKind  string `json:"targetKind"`
	TargetId    string `json:"targetId"`
}

// consoleIssueTaskActionToken 由第二操作者签发一次性确认令牌。
func (h *AdminHandler) consoleIssueTaskActionToken(w http.ResponseWriter, r *http.Request) {
	// 签发入口的动作码来自请求体，接入认证先按稳定标签登记拒绝审计。
	reqCtx, actor, ok := h.openConsole(w, r, "task.action-token")
	if !ok {
		return
	}
	var in consoleTokenBody
	if _, err := decodeConsoleBody(w, r, &in); err != nil {
		h.writeErr(w, err)
		return
	}
	if strings.TrimSpace(in.OperationId) == "" || strings.TrimSpace(in.Action) == "" ||
		strings.TrimSpace(in.TargetId) == "" {
		h.writeErr(w, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST",
			"缺少 operationId/action/targetId", nil))
		return
	}
	reply, err := h.consoleClient.IssueTaskActionToken(r.Context(),
		&rcsv1.IssueTaskActionTokenRequest{
			Context: reqCtx, Actor: actor, OperationId: in.OperationId,
			Action: in.Action, TargetKind: in.TargetKind, TargetId: in.TargetId,
		})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	// 令牌原文只在此响应出现一次：日志只记动作与目标，不记令牌。
	h.logger.Info("console task action token issued", "siteId", reqCtx.GetSiteId(),
		"action", reply.GetAction(), "targetId", reply.GetTargetId(),
		"operationId", in.OperationId)
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleTakeoverBody 是接管工单创建请求体（forced=true 需双人确认令牌）。
type consoleTakeoverBody struct {
	OperationId       string `json:"operationId"`
	TaskId            string `json:"taskId"`
	Reason            string `json:"reason"`
	Forced            bool   `json:"forced"`
	ConfirmationToken string `json:"confirmationToken"`
}

// consoleCreateTakeover 创建人工接管工单（takeover.create，N04 第一段）。
func (h *AdminHandler) consoleCreateTakeover(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "takeover.create")
	if !ok {
		return
	}
	var in consoleTakeoverBody
	if _, err := decodeConsoleBody(w, r, &in, consoleForbiddenTaskFields...); err != nil {
		h.writeErr(w, err)
		return
	}
	if strings.TrimSpace(in.OperationId) == "" || strings.TrimSpace(in.TaskId) == "" {
		h.writeErr(w, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST",
			"缺少 operationId/taskId", nil))
		return
	}
	reply, err := h.consoleClient.ApplyTaskAction(r.Context(), &rcsv1.ApplyTaskActionRequest{
		Context: reqCtx, Actor: actor, OperationId: in.OperationId,
		Action: "takeover.create", TaskId: in.TaskId, Reason: in.Reason,
		Forced: in.Forced, ConfirmationToken: in.ConfirmationToken,
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.logger.Info("console takeover created", "siteId", reqCtx.GetSiteId(),
		"taskId", in.TaskId, "takeoverId", reply.GetTakeover().GetTakeoverId(),
		"forced", in.Forced)
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleConfirmBody 是接管现场确认请求体。
type consoleConfirmBody struct {
	OperationId string `json:"operationId"`
	ConfirmNote string `json:"confirmNote"`
}

// consoleConfirmTakeover 现场确认接管工单（takeover.confirm，N04 第二段）。
func (h *AdminHandler) consoleConfirmTakeover(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "takeover.confirm")
	if !ok {
		return
	}
	var in consoleConfirmBody
	if _, err := decodeConsoleBody(w, r, &in, "override", "force", "payload",
		"skipEvidence", "state", "confirmedBy"); err != nil {
		h.writeErr(w, err)
		return
	}
	if strings.TrimSpace(in.OperationId) == "" {
		h.writeErr(w, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST",
			"缺少 operationId", nil))
		return
	}
	takeoverID := r.PathValue("takeoverId")
	reply, err := h.consoleClient.ApplyTaskAction(r.Context(), &rcsv1.ApplyTaskActionRequest{
		Context: reqCtx, Actor: actor, OperationId: in.OperationId,
		Action: "takeover.confirm", TakeoverId: takeoverID, ConfirmNote: in.ConfirmNote,
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.logger.Info("console takeover confirmed", "siteId", reqCtx.GetSiteId(),
		"takeoverId", takeoverID)
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}

// consoleRecoverBody 是接管工单强制恢复请求体（takeover.recover，N04 第三段）。
type consoleRecoverBody struct {
	OperationId         string   `json:"operationId"`
	ForceNote           string   `json:"forceNote"`
	EvidenceRefs        []string `json:"evidenceRefs"`
	ExpectedTaskVersion *uint64  `json:"expectedTaskVersion"`
	ConfirmationToken   string   `json:"confirmationToken"`
}

// consoleRecoverTakeover 强制恢复接管工单（takeover.recover，N04 第三段）。
func (h *AdminHandler) consoleRecoverTakeover(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "takeover.recover")
	if !ok {
		return
	}
	var in consoleRecoverBody
	if _, err := decodeConsoleBody(w, r, &in, "override", "force", "payload",
		"skipEvidence", "state", "confirmedBy", "clearUnknown", "markFree"); err != nil {
		h.writeErr(w, err)
		return
	}
	if strings.TrimSpace(in.OperationId) == "" {
		h.writeErr(w, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST",
			"缺少 operationId", nil))
		return
	}
	takeoverID := r.PathValue("takeoverId")
	reply, err := h.consoleClient.ApplyTaskAction(r.Context(), &rcsv1.ApplyTaskActionRequest{
		Context: reqCtx, Actor: actor, OperationId: in.OperationId,
		Action: "takeover.recover", TakeoverId: takeoverID,
		ForceNote: in.ForceNote, EvidenceRefs: in.EvidenceRefs,
		ExpectedTaskVersion: in.ExpectedTaskVersion,
		ConfirmationToken:   in.ConfirmationToken,
	})
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.logger.Info("console takeover recovered", "siteId", reqCtx.GetSiteId(),
		"takeoverId", takeoverID, "taskId", reply.GetTaskId())
	h.writeConsoleJSON(w, http.StatusOK, reply, false)
}
