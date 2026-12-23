package core

// D23/D24 接管工单只读查询（N04 第一、二段的现状视图）。
//
// 读模型：`manual_takeovers` 是工单事实源（0035 起 `kind=CARGO_DROP` 的待落货
// 工单也在其中）；「签发人 / 有效期」不是工单列，来自
// 创建时消费的确认令牌 `console_confirmation_tokens`（`action=takeover.create`、
// `target_kind=TASK`、`target_id=taskId`、`used_at` 非空，按消费时刻与工单创建
// 时刻最接近配对）。常规协助接管（ASSIST）不需要双人确认，这两个字段为空。
// 待落货工单没有创建令牌，签发人/有效期为空。
//
// 只读约束：本文件只有 SELECT，不改任务状态、不写工单与审计。调用方是
// rcs-api 的只读路由（见 internal/api/takeover_read.go），不经过 proto 契约。

import (
	"context"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/store"
)

// listTaskTakeoversSQL 按站点与任务读取工单，并把创建时消费的令牌回填为
// 签发人/签发时刻/有效期。LATERAL 只对已命中的工单行执行一次，避免对令牌表
// 做与任务无关的扫描。
//
// 工单表没有令牌列，按「消费时刻与工单创建时刻最接近」配对：创建事务内
// `used_at` 与 `created_at` 同源（同一事务 now()），同一任务先后多张强制工单
// 也能各自对上自己的令牌，而不是都取到最近一次。
//
// 0035 合并期兼容读：`manual_takeovers` 是唯一事实源，但滚动升级窗口内旧二进制
// 仍会把待落货工单写进 `cargo_drop_takeovers`。这里把旧表行按 CARGO_DROP 归一后
// 并集输出（已回填的同 takeover_id 不重复），保证切换期读一致；0036 删旧表时
// 同步移除并集分支。
const listTaskTakeoversSQL = `
WITH merged AS (
    SELECT m.takeover_id, m.site_id, m.task_id, m.kind, m.state, m.forced, m.reason,
           m.created_by, m.confirmed_by, m.confirmed_at, m.confirm_note,
           m.cargo_id, m.position_node, m.created_at, m.updated_at
      FROM rcs_core.manual_takeovers m
     WHERE m.site_id = $1 AND m.task_id = $2
    UNION ALL
    SELECT c.takeover_id, c.site_id, c.task_id, 'CARGO_DROP', c.state, false, c.reason,
           'core:cargo-cancel', NULL::text, NULL::timestamptz, '',
           c.cargo_id, c.position_node, c.created_at, c.updated_at
      FROM rcs_core.cargo_drop_takeovers c
     WHERE c.site_id = $1 AND c.task_id = $2
       AND NOT EXISTS (SELECT 1 FROM rcs_core.manual_takeovers m2
                        WHERE m2.takeover_id = c.takeover_id)
)
SELECT m.takeover_id, m.task_id, m.kind, m.state, m.forced, m.reason,
       m.created_by, m.confirmed_by, m.confirmed_at, m.confirm_note,
       m.cargo_id, m.position_node, m.created_at, m.updated_at,
       tk.principal_id, tk.issued_at, tk.expires_at
  FROM merged m
  LEFT JOIN LATERAL (
       SELECT t.principal_id, t.issued_at, t.expires_at
         FROM rcs_core.console_confirmation_tokens t
        WHERE t.site_id = m.site_id
          AND t.action = 'takeover.create'
          AND t.target_kind = 'TASK'
          AND t.target_id = m.task_id
          AND t.used_at IS NOT NULL
        ORDER BY abs(extract(epoch FROM (t.used_at - m.created_at)))
        LIMIT 1
  ) tk ON true
 ORDER BY m.created_at DESC, m.takeover_id DESC`

// TakeoverReader 是按任务查询接管工单的只读端口（连接池或单连接均可）。
type TakeoverReader struct{ db store.DB }

// NewTakeoverReader 用适配层数据库连接构造只读查询：只执行 SELECT，
// 不迁移、不写数据。
func NewTakeoverReader(db store.DB) *TakeoverReader { return &TakeoverReader{db: db} }

// ListTaskTakeovers 返回站点内指定任务的全部接管工单（新建的在前）。
// 任务不存在时返回空列表，存在性由调用方的任务详情判定。
func (r *TakeoverReader) ListTaskTakeovers(ctx context.Context, siteID,
	taskID string) ([]store.TakeoverRow, error) {
	if r == nil || r.db == nil {
		return nil, status.Error(codes.Unavailable,
			"CONSOLE_TAKEOVER_READ_DISABLED: 接管工单只读查询未配置")
	}
	siteID = strings.TrimSpace(siteID)
	taskID = strings.TrimSpace(taskID)
	if siteID == "" || taskID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点或任务")
	}
	rows, err := r.db.Query(ctx, listTaskTakeoversSQL, siteID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]store.TakeoverRow, 0, 4)
	for rows.Next() {
		var (
			item                 store.TakeoverRow
			confirmedBy, cargoID *string
			position, issuedBy   *string
			issuedAt, expiresAt  *time.Time
			confirmedAt          *time.Time
		)
		if err := rows.Scan(&item.TakeoverID, &item.TaskID, &item.Kind, &item.State,
			&item.Forced, &item.Reason, &item.CreatedBy, &confirmedBy, &confirmedAt,
			&item.ConfirmNote, &cargoID, &position, &item.CreatedAt, &item.UpdatedAt,
			&issuedBy, &issuedAt, &expiresAt); err != nil {
			return nil, err
		}
		item.ConfirmedBy = derefOrEmpty(confirmedBy)
		item.CargoID = derefOrEmpty(cargoID)
		item.PositionNode = derefOrEmpty(position)
		item.IssuedBy = derefOrEmpty(issuedBy)
		item.IssuedAt = issuedAt
		item.ExpiresAt = expiresAt
		item.ConfirmedAt = confirmedAt
		items = append(items, item)
	}
	return items, rows.Err()
}
