package core

// N04 接管冻结门禁（第一批）：`FORCED` 建单即冻结整任务派发、确认与超时解冻。
//
// 口径来源：04机器人与设施接入.md §4.1（形态表）、§4.3（冻结与解冻）、
// §4.4（恢复后保留原优先级）、§4.6（权限与审计字段）。边界：
//   - **冻结由 0034 现有列派生**：`kind='FORCED' ∧ state='PENDING' ∧
//     now() < created_at + RCS_N04_TAKEOVER_FREEZE_TIMEOUT`，不需要新迁移；
//   - **只停派发**：不改任务状态、不写 `pending_control`、不取消在途命令、
//     不释放车辆绑定与占用，与 `task.pause` 两套机制可叠加；
//   - **解冻任一先到**：现场确认（`ACKNOWLEDGED`）、超时兜底（`created_at` +
//     站点参数）、强制恢复（`SETTLED`）、工单作废（`CANCELED`，本期未开放动作码）。
//     强制恢复的判定入口（站点开关与解冻原因）在本文件，动作码
//     `takeover.recover` 的实现在 takeover_recover.go（第二批）。

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// 冻结窗口站点参数（§4.3 超时参数）：默认 600 s，取值 60–3600 s，
// 起算点为工单 `created_at`（数据库时间）。
const (
	freezeTimeoutDefault = 600 * time.Second
	freezeTimeoutMin     = 60 * time.Second
	freezeTimeoutMax     = 3600 * time.Second
)

// 解冻原因（§4.3 解冻表 / §4.6 审计字段 freezeEndReason）。
const (
	// freezeEndReasonConfirmed 现场确认即解冻（takeover.confirm）。
	freezeEndReasonConfirmed = "CONFIRMED"
	// freezeEndReasonTimeout 超时兜底解冻（工单仍 PENDING，不代操作者确认）。
	freezeEndReasonTimeout = "TIMEOUT"
	// freezeEndReasonSettled 强制恢复即解冻（takeover.recover，§4.3 解冻表）。
	freezeEndReasonSettled = "SETTLED"
	// freezeEndReasonCanceled 工单作废即解冻（CANCELED 预留，本期未开放动作码）。
	freezeEndReasonCanceled = "CANCELED"
)

// freezeTimeoutAuditAction 是超时兜底解冻的系统审计动作（无操作者动作码，
// 与 traffic.hold_domain_frozen 等系统审计同一约定；§4.6 未定义该动作码）。
const freezeTimeoutAuditAction = "takeover.freeze_timeout"

// freezeAuditPrincipalPrefix 是系统审计的操作者前缀（与维护审计同风格）。
const freezeAuditPrincipalPrefix = "core:console-worker:"

// ParseFreezeTimeout 解析站点参数 RCS_N04_TAKEOVER_FREEZE_TIMEOUT（秒）：
// 空值取默认 600 s，越界或非法取值启动即失败，避免拼写错误静默降级。
func ParseFreezeTimeout(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return freezeTimeoutDefault, nil
	}
	secs, err := strconv.Atoi(raw)
	if err != nil {
		return 0, status.Errorf(codes.InvalidArgument,
			"INVALID_CONFIG: 接管冻结窗口 %q 不是整数秒", raw)
	}
	d := time.Duration(secs) * time.Second
	if d < freezeTimeoutMin || d > freezeTimeoutMax {
		return 0, status.Errorf(codes.InvalidArgument,
			"INVALID_CONFIG: 接管冻结窗口 %s 越界（取值 60s–3600s）", d)
	}
	return d, nil
}

// SetFreezeTimeout 装配站点接管冻结窗口（运行期不变；零值按默认 600 s）。
func (s *Store) SetFreezeTimeout(d time.Duration) { s.freezeTimeout = d }

// FreezeTimeout 返回当前接管冻结窗口（未装配时返回默认值）。
func (s *Store) FreezeTimeout() time.Duration {
	if s.freezeTimeout <= 0 {
		return freezeTimeoutDefault
	}
	return s.freezeTimeout
}

// freezeTimeoutSeconds 返回冻结窗口的整秒数（供 SQL 以 interval 计算）。
func (s *Store) freezeTimeoutSeconds() int {
	return int(s.FreezeTimeout() / time.Second)
}

// ParseForcedRecovery 解析站点开关 RCS_N04_FORCED_RECOVERY（§4.4 第 4 条）：
// 空值默认 on；非法取值启动即失败。
func ParseForcedRecovery(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "on", "true", "1":
		return true, nil
	case "off", "false", "0":
		return false, nil
	}
	return false, status.Errorf(codes.InvalidArgument,
		"INVALID_CONFIG: 强制恢复开关 %q 非法（取值 on/off）", raw)
}

// SetForcedRecoveryEnabled 装配强制恢复站点开关（默认开启）。
// 关闭时 takeover.recover 返回 FORCED_RECOVERY_DISABLED（§4.4 第 4 条）。
func (s *Store) SetForcedRecoveryEnabled(on bool) { s.forcedRecoveryOff = !on }

// ForcedRecoveryEnabled 返回强制恢复开关状态（takeover.recover 的判定入口）。
func (s *Store) ForcedRecoveryEnabled() bool { return !s.forcedRecoveryOff }

// takeoverFreeze 是一次生效中的任务冻结（由工单派生，不落新列）。
type takeoverFreeze struct {
	TakeoverID  string
	FreezeFrom  time.Time // 工单 created_at（冻结起算点）
	FreezeUntil time.Time // created_at + 站点冻结窗口
}

// freezeSelectSQL 是冻结判定式（§4.3）：FORCED ∧ PENDING ∧ 未超时。
// 参数：站点、任务、冻结窗口秒数；排序保证同一任务只有一张未收尾工单
// （0034 部分唯一索引）时结果稳定。
const freezeSelectSQL = `
SELECT m.takeover_id, m.created_at,
       m.created_at + ($3::int * interval '1 second') AS freeze_until
  FROM rcs_core.manual_takeovers m
 WHERE m.site_id = $1 AND m.task_id = $2
   AND m.kind = 'FORCED' AND m.state = 'PENDING'
   AND now() < m.created_at + ($3::int * interval '1 second')
 ORDER BY m.created_at DESC, m.takeover_id DESC
 LIMIT 1`

// activeFreeze 读取任务当前生效的冻结（不在冻结中返回 nil，不返回错误）。
func (s *Store) activeFreeze(ctx context.Context, q store.Querier, siteID,
	taskID string) (*takeoverFreeze, error) {
	var f takeoverFreeze
	err := q.QueryRow(ctx, freezeSelectSQL, siteID, taskID, s.freezeTimeoutSeconds()).
		Scan(&f.TakeoverID, &f.FreezeFrom, &f.FreezeUntil)
	switch err {
	case nil:
		return &f, nil
	case store.ErrNoRows:
		return nil, nil
	}
	return nil, err
}

// TaskFreezeActive 判断任务是否处于接管冻结中（派发门禁与工作者共用同一判定式）。
func (s *Store) TaskFreezeActive(ctx context.Context, siteID, taskID string) (bool, error) {
	f, err := s.activeFreeze(ctx, s.db, siteID, taskID)
	if err != nil {
		return false, err
	}
	return f != nil, nil
}

// loadSnapshotFrozenTasks 把冻结中的任务装入调度快照（§4.3 第 1 条：
// 调度快照跳过该任务）。只读，不写工单与审计。
func (s *Store) loadSnapshotFrozenTasks(ctx context.Context, siteID string,
	taskIDs []string, snap *Snapshot) error {
	if len(taskIDs) == 0 {
		return nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT m.task_id FROM rcs_core.manual_takeovers m
		  WHERE m.site_id = $1 AND m.task_id = ANY($2)
		    AND m.kind = 'FORCED' AND m.state = 'PENDING'
		    AND now() < m.created_at + ($3::int * interval '1 second')`,
		siteID, taskIDs, s.freezeTimeoutSeconds())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var taskID string
		if err := rows.Scan(&taskID); err != nil {
			return err
		}
		if snap.FrozenTasks == nil {
			snap.FrozenTasks = make(map[string]bool)
		}
		snap.FrozenTasks[taskID] = true
	}
	return rows.Err()
}

// auditObjectTypeTakeover 是接管工单审计的对象类型（04 §4.6）：审计 `object_key`
// 只落裸 ID，对象类型由 detail.objectType 区分（工单 TAKEOVER / 任务 TASK）。
const auditObjectTypeTakeover = "TAKEOVER"

// takeoverAuditDetail 是接管工单审计的固定字段集（§4.6：落 audit_log.detail，
// 不新增列）。不适用的字段输出 null，保证同一动作的字段集稳定可解析。
type takeoverAuditDetail struct {
	Action               string             `json:"action"`
	ObjectType           string             `json:"objectType"`
	TakeoverID           string             `json:"takeoverId"`
	TaskID               string             `json:"taskId"`
	Kind                 string             `json:"kind"`
	Forced               bool               `json:"forced"`
	StateBefore          string             `json:"stateBefore"`
	StateAfter           string             `json:"stateAfter"`
	TaskStateBefore      string             `json:"taskStateBefore"`
	TaskStateAfter       string             `json:"taskStateAfter"`
	DegradedChecks       []string           `json:"degradedChecks"`
	ForceNote            string             `json:"forceNote"`
	EvidenceRefs         []string           `json:"evidenceRefs"`
	DualConfirmIssuer    *string            `json:"dualConfirmIssuer"`
	DualConfirmIssuedAt  *time.Time         `json:"dualConfirmIssuedAt"`
	DualConfirmExpiresAt *time.Time         `json:"dualConfirmExpiresAt"`
	DualConfirmAttempts  *int               `json:"dualConfirmAttempts"`
	FreezeFrom           *time.Time         `json:"freezeFrom"`
	FreezeTo             *time.Time         `json:"freezeTo"`
	FreezeEndReason      *string            `json:"freezeEndReason"`
	ClearedResidue       *clearedResidueSum `json:"clearedResidue"`
	At                   string             `json:"at"`
}

// clearedResidueSum 是恢复动作残留清理计数（§4.5；本批不产生清理，保留字段位）。
type clearedResidueSum struct {
	Reservations   int `json:"reservations"`
	WaitEdges      int `json:"waitEdges"`
	Occupancy      int `json:"occupancy"`
	Authorizations int `json:"authorizations"`
}

// marshal 序列化审计补充信息（失败时退化为最小合法 JSON，不阻断业务）。
func (d takeoverAuditDetail) marshal() string {
	raw, err := json.Marshal(d)
	if err != nil {
		return `{"action":"` + d.Action + `"}`
	}
	return string(raw)
}

// MarkFreezeExpired 处理已过冻结窗口的 FORCED/PENDING 工单（§4.3 超时兜底）：
// 只解除冻结、不代操作者确认，落一条 freezeEndReason=TIMEOUT 的审计，并把
// 工单 updated_at 推进为“已到期”的可见时间戳（同工单只记一次）。
// 返回本轮处理的工单数；由控制台异步工作者周期调用（派发前门禁另行实时判定）。
func (s *Store) MarkFreezeExpired(ctx context.Context, siteID, principalID string) (int, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx,
		`SELECT m.takeover_id, m.task_id, m.created_at, t.state
		   FROM rcs_core.manual_takeovers m
		   JOIN rcs_core.tasks t
		     ON t.site_id = m.site_id AND t.task_id = m.task_id
		  WHERE m.site_id = $1 AND m.kind = 'FORCED' AND m.state = 'PENDING'
		    AND now() >= m.created_at + ($2::int * interval '1 second')
		    AND NOT EXISTS (
		        SELECT 1 FROM rcs_core.audit_log a
		         WHERE a.site_id = m.site_id AND a.action = $3
		           AND a.object_key = m.takeover_id)
		  ORDER BY m.created_at
		  FOR UPDATE OF m SKIP LOCKED`,
		siteID, s.freezeTimeoutSeconds(), freezeTimeoutAuditAction)
	if err != nil {
		return 0, err
	}
	type expired struct {
		takeoverID, taskID string
		createdAt          time.Time
		taskState          int64
	}
	var items []expired
	for rows.Next() {
		var it expired
		if err := rows.Scan(&it.takeoverID, &it.taskID, &it.createdAt, &it.taskState); err != nil {
			rows.Close()
			return 0, err
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	timeout := time.Duration(s.freezeTimeoutSeconds()) * time.Second
	for _, it := range items {
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.manual_takeovers SET updated_at = now()
			  WHERE site_id=$1 AND takeover_id=$2 AND state='PENDING'`,
			siteID, it.takeoverID); err != nil {
			return 0, err
		}
		from, to := it.createdAt, it.createdAt.Add(timeout)
		detail := takeoverAuditDetail{
			Action: freezeTimeoutAuditAction, ObjectType: auditObjectTypeTakeover,
			TakeoverID: it.takeoverID, TaskID: it.taskID,
			Kind: takeoverKindForced, Forced: true,
			StateBefore: takeoverStatePending, StateAfter: takeoverStatePending,
			TaskStateBefore: taskStateName(int32(it.taskState)),
			TaskStateAfter:  taskStateName(int32(it.taskState)),
			DegradedChecks:  []string{}, EvidenceRefs: []string{},
			FreezeFrom: &from, FreezeTo: &to,
			FreezeEndReason: stringPtr(freezeEndReasonTimeout),
			At:              time.Now().UTC().Format(time.RFC3339),
		}
		if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
			RequestId: newID(), PrincipalId: principalID,
			Action: freezeTimeoutAuditAction, ObjectKey: it.takeoverID,
			Result: freezeEndReasonTimeout, Detail: detail.marshal(),
		}); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(items), nil
}

// stringPtr 返回字符串指针（审计可空字段用）。
func stringPtr(v string) *string { return &v }

// intPtr 返回整型指针（审计可空字段用）。
func intPtr(v int) *int { return &v }
