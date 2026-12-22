package api

// D23/D24 接管工单只读查询：按 taskId 返回该任务的工单现状（N04 第一、二段）。
//
// 鉴权与 D22 只读路由同一套：`openConsole(..., "task.read")` 校验控制台令牌与
// 路径站点；动作级授权、任务存在性与站点就绪由核心 `GetTaskDetail` 判定
// （与任务详情页同一判定，接入层不复制权限逻辑）。本路由只读，不写任务、
// 工单或审计。
//
// 数据来源：`TakeoverReader` 端口（生产由 rcs-core 的只读查询实现注入）。
// 未配置时返回 503 CONSOLE_TAKEOVER_READ_DISABLED，既有控制台路由不受影响。

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// TakeoverReader 是接管工单只读查询端口（internal/core.TakeoverReader 实现）。
type TakeoverReader interface {
	ListTaskTakeovers(ctx context.Context, siteID, taskID string) ([]store.TakeoverRow, error)
}

// consoleTakeoverItem 是单张工单的对外字段。
//
// 签发人/有效期/已确认人/时间在未设置时输出 null，避免前端把空串当成人名。
// 常规协助接管（ASSIST）不需要双人确认，签发人与有效期为 null。
type consoleTakeoverItem struct {
	TakeoverID   string     `json:"takeoverId"`
	TaskID       string     `json:"taskId"`
	Kind         string     `json:"kind"`
	State        string     `json:"state"`
	Forced       bool       `json:"forced"`
	Reason       string     `json:"reason"`
	CreatedBy    string     `json:"createdBy"`
	IssuedBy     *string    `json:"issuedBy"`
	IssuedAt     *time.Time `json:"issuedAt"`
	ExpiresAt    *time.Time `json:"expiresAt"`
	ConfirmedBy  *string    `json:"confirmedBy"`
	ConfirmedAt  *time.Time `json:"confirmedAt"`
	ConfirmNote  string     `json:"confirmNote"`
	CargoID      string     `json:"cargoId"`
	PositionNode string     `json:"positionNode"`
	CreatedAt    time.Time  `json:"createdAt"`
	UpdatedAt    time.Time  `json:"updatedAt"`
}

// consoleTaskTakeovers 按任务返回接管工单列表（新工单在前，含签发人与有效期）。
func (h *AdminHandler) consoleTaskTakeovers(w http.ResponseWriter, r *http.Request) {
	reqCtx, actor, ok := h.openConsole(w, r, "task.read")
	if !ok {
		return
	}
	taskID := strings.TrimSpace(r.PathValue("taskId"))
	if taskID == "" {
		h.writeErr(w, consoleHTTPError(codes.InvalidArgument, "INVALID_REQUEST",
			"缺少 taskId", nil))
		return
	}
	// 复用任务详情：核心完成 ConsoleOps 动作码授权（task.read）、任务存在性与
	// 站点就绪判定；失败沿用既有信封映射（403/404/503）。
	if _, err := h.consoleClient.GetTaskDetail(r.Context(), &rcsv1.GetTaskDetailRequest{
		Context: reqCtx, Actor: actor, TaskId: taskID, IncludePayload: false,
	}); err != nil {
		h.writeErr(w, err)
		return
	}
	if h.takeoverReader == nil {
		h.writeErr(w, consoleHTTPError(codes.Unavailable, "CONSOLE_TAKEOVER_READ_DISABLED",
			"接管工单只读查询未配置", nil))
		return
	}
	rows, err := h.takeoverReader.ListTaskTakeovers(r.Context(), reqCtx.GetSiteId(), taskID)
	if err != nil {
		if status.Code(err) == codes.InvalidArgument {
			h.writeErr(w, err)
			return
		}
		h.logger.Warn("console takeover read failed", "siteId", reqCtx.GetSiteId(),
			"taskId", taskID, "error", err)
		h.writeErr(w, consoleHTTPError(codes.Internal, "CONSOLE_TAKEOVER_READ_FAILED",
			"接管工单查询失败", nil))
		return
	}
	items := make([]consoleTakeoverItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, consoleTakeoverItemOf(row))
	}
	h.logger.Info("console takeovers read", "siteId", reqCtx.GetSiteId(),
		"taskId", taskID, "count", len(items))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"taskId": taskID, "items": items})
}

// consoleTakeoverItemOf 把只读行投影转为对外字段（空串统一输出 null）。
func consoleTakeoverItemOf(row store.TakeoverRow) consoleTakeoverItem {
	return consoleTakeoverItem{
		TakeoverID: row.TakeoverID, TaskID: row.TaskID, Kind: row.Kind,
		State: row.State, Forced: row.Forced, Reason: row.Reason,
		CreatedBy: row.CreatedBy, IssuedBy: nullIfEmpty(row.IssuedBy),
		IssuedAt: row.IssuedAt, ExpiresAt: row.ExpiresAt,
		ConfirmedBy: nullIfEmpty(row.ConfirmedBy), ConfirmedAt: row.ConfirmedAt,
		ConfirmNote: row.ConfirmNote, CargoID: row.CargoID,
		PositionNode: row.PositionNode, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

// nullIfEmpty 把空串转成 nil（JSON null），非空原样返回。
func nullIfEmpty(v string) *string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	out := v
	return &out
}
