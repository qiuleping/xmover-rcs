package core

// D24 控制台任务动作码、双人确认策略与泛化后的确认令牌（22 契约 Q9/Q10 扩展）。
//
// 七细码（N04 第三段起）：`task.cancel` / `task.pause` / `task.resume` /
// `task.reassign` / `takeover.create` / `takeover.confirm` / `takeover.recover`。
// 授权仍是站点级 `console_grants` 行，单人实名 + 逐条审计；**双人确认只限四类**：
// 载货取消、已载货腿改派、强制接管、强制恢复（04 §4.6，2026-12-22 由三类扩为四类）。
// 四类的双人确认窗口与令牌有效期一致，均为 10 分钟。
//
// 令牌维度泛化（迁移 0033）：原 `console_confirmation_tokens` 只表达“回传事件重投”
// 维度（event_id + destination_id + payload_digest + delivery_attempt）；任务动作需要
// 「动作 + 目标」维度。本文件按 action + target_kind + target_id 发放/消费令牌，
// 事件维度列保留且旧用法不变（同表两种维度，由 CHECK 保证至少一种维度完整）。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// 控制台任务动作码（与 seed-console-grants.sh 的默认集合保持一致）。
const (
	consoleActionTaskCancel   = "task.cancel"
	consoleActionTaskPause    = "task.pause"
	consoleActionTaskResume   = "task.resume"
	consoleActionTaskReassign = "task.reassign"
	consoleActionTakeoverNew  = "takeover.create"
	consoleActionTakeoverOK   = "takeover.confirm"
	// consoleActionTakeoverRecover 是 N04 第三段的强制恢复（§4.4）：
	// 双人确认 + 必填 forceNote，成功后工单 SETTLED、任务回 READY。
	consoleActionTakeoverRecover = "takeover.recover"
)

// TaskActionCodes 返回七个任务动作细码（登记/校验用，顺序稳定）。
func TaskActionCodes() []string {
	return []string{
		consoleActionTaskCancel, consoleActionTaskPause, consoleActionTaskResume,
		consoleActionTaskReassign, consoleActionTakeoverNew, consoleActionTakeoverOK,
		consoleActionTakeoverRecover,
	}
}

// requiresDualConfirm 判定动作是否需要双人确认（P4 四类）。
//
//   - task.cancel：仅载货取消（cargoOnBoard=true）需要；
//   - task.reassign：仅已载货腿改派需要；
//   - takeover.create：仅强制接管需要（forced=true 由 takeover 入口传入）；
//   - takeover.recover：强制恢复恒需双人确认（§4.4 第 2 条，与现场事实无关）。
//
// 其余动作单人实名 + 审计。
func requiresDualConfirm(action string, riskyContext bool) bool {
	switch action {
	case consoleActionTakeoverRecover:
		return true
	case consoleActionTaskCancel, consoleActionTaskReassign, consoleActionTakeoverNew:
		return riskyContext
	}
	return false
}

// actionTokenTTL 是一次性确认令牌的有效期（与事件维度同一量级，短时有效）。
// §4.6：双人确认窗口与令牌有效期一致，均为 10 分钟。
const actionTokenTTL = 10 * time.Minute

// auditResultIssued 是确认令牌签发审计的结果码（detail.tokenEvent=issued）。
const auditResultIssued = "issued"

// TaskActionTokenTTL 返回任务动作确认令牌的有效期（控制台写入口向调用方回显）。
func TaskActionTokenTTL() time.Duration { return actionTokenTTL }

// DualConfirmActionCodes 返回可能出现双人确认的四个动作码（04 §4.6 四类）。
// 令牌只签发这四个动作：其余动作码单人实名 + 审计，令牌不参与判定。
func DualConfirmActionCodes() []string {
	return []string{consoleActionTaskCancel, consoleActionTaskReassign,
		consoleActionTakeoverNew, consoleActionTakeoverRecover}
}

// requiresActionToken 判断动作码是否属于“可能双人确认”的四个动作码。
func requiresActionToken(action string) bool {
	switch action {
	case consoleActionTaskCancel, consoleActionTaskReassign, consoleActionTakeoverNew,
		consoleActionTakeoverRecover:
		return true
	}
	return false
}

// IssueActionConfirmationToken 发放任务动作的一次性确认令牌，返回令牌原文（不落库）。
// 发起人与复核人必须是不同主体：消费时校验 principal 不等于 token 的发起人。
func (s *Store) IssueActionConfirmationToken(ctx context.Context, siteID, action, targetKind,
	targetID, principalID string) (string, error) {
	token, _, err := s.IssueActionConfirmationTokenWithExpiry(ctx, siteID, action, targetKind,
		targetID, principalID, "")
	return token, err
}

// IssueActionConfirmationTokenWithExpiry 与 IssueActionConfirmationToken 相同，额外返回
// 落库的失效时刻（控制台写入口需要把 expiresAt 透出给前端与审计）。
//
// §4.6：每次签发落一条审计（不落令牌原文），携带签发人、签发时刻、失效时刻与
// 重签次数（同一动作＋目标的第几次签发，≥2 表示发生过超时重签）。
func (s *Store) IssueActionConfirmationTokenWithExpiry(ctx context.Context, siteID, action,
	targetKind, targetID, principalID, requestID string) (string, time.Time, error) {
	if siteID == "" || action == "" || targetID == "" || principalID == "" {
		return "", time.Time{}, status.Error(codes.InvalidArgument,
			"INVALID_REQUEST: 缺少站点、动作、目标或发起人")
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, status.Error(codes.Internal, "令牌生成失败")
	}
	token := "cfm-" + hex.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	now := time.Now().UTC()
	expiresAt := now.Add(actionTokenTTL)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// 重签次数：同 (站点, 动作, 目标类型, 目标) 已签发过的令牌数 + 1。
	var prior int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.console_confirmation_tokens
		 WHERE site_id=$1 AND action=$2 AND target_kind=$3 AND target_id=$4`,
		siteID, action, targetKind, targetID).Scan(&prior); err != nil {
		return "", time.Time{}, err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.console_confirmation_tokens
		 (token_id, site_id, event_id, destination_id, payload_digest, delivery_attempt,
		  principal_id, jti, issued_at, expires_at, action, target_kind, target_id)
		 VALUES ($1,$2,'','','',0,$3,$4,$5,$6,$7,$8,$9)`,
		hex.EncodeToString(sum[:]), siteID, principalID, "cfm-"+hex.EncodeToString(raw[:8]),
		now, expiresAt, action, targetKind, targetID); err != nil {
		return "", time.Time{}, err
	}
	detail, err := json.Marshal(map[string]any{
		"action": action, "targetKind": targetKind, "targetId": targetID,
		// objectType 与裸 ID 的对象键同口径：审计 object_key 只落裸 ID，
		// 类型由 detail.objectType 区分（TASK/TAKEOVER，04 §4.6）。
		"objectType": targetKind,
		"tokenEvent": "issued", "dualConfirmIssuer": principalID,
		"dualConfirmIssuedAt": now, "dualConfirmExpiresAt": expiresAt,
		"dualConfirmAttempts": prior + 1,
	})
	if err != nil {
		return "", time.Time{}, err
	}
	if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
		RequestId: requestID, PrincipalId: principalID, Action: action,
		ObjectKey: targetID, Result: auditResultIssued, Detail: string(detail),
	}); err != nil {
		return "", time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", time.Time{}, err
	}
	return token, expiresAt, nil
}

// dualConfirmConsumption 是消费令牌后回填审计的令牌事实（§4.6）。
type dualConfirmConsumption struct {
	Issuer    string
	IssuedAt  time.Time
	ExpiresAt time.Time
	Attempts  int
}

// requireDualConfirmTx 在事务内校验并消费双人确认令牌（一次性、绑定动作与目标、
// 复核人不得与发起人相同）。令牌缺失稳定拒绝 DUAL_CONFIRMATION_REQUIRED。
// 返回实际消费令牌的签发事实，供调用方写入审计（不含令牌原文）。
func (s *Store) requireDualConfirmTx(ctx context.Context, tx store.Tx, siteID, action,
	targetKind, targetID, principalID, token string) (*dualConfirmConsumption, error) {
	if strings.TrimSpace(token) == "" {
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 该动作需要第二操作者确认，请先发放并在提交时携带确认令牌",
			refuseDualConfirmRequired)
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	tokenID := hex.EncodeToString(sum[:])
	var (
		storedAction, storedKind, storedTarget, issuer string
		issuedAt, expiresAt                            time.Time
		usedAt                                         *time.Time
	)
	err := tx.QueryRow(ctx,
		`SELECT action, target_kind, target_id, principal_id, issued_at, expires_at, used_at
		 FROM rcs_core.console_confirmation_tokens
		 WHERE site_id=$1 AND token_id=$2 FOR UPDATE`, siteID, tokenID).
		Scan(&storedAction, &storedKind, &storedTarget, &issuer, &issuedAt, &expiresAt, &usedAt)
	if err == store.ErrNoRows {
		return nil, status.Errorf(codes.FailedPrecondition, "%s: 确认令牌不存在", refuseDualConfirmInvalid)
	}
	if err != nil {
		return nil, err
	}
	switch {
	case usedAt != nil:
		return nil, status.Errorf(codes.FailedPrecondition, "%s: 确认令牌已使用", refuseDualConfirmInvalid)
	case time.Now().UTC().After(expiresAt):
		return nil, status.Errorf(codes.FailedPrecondition, "%s: 确认令牌已过期", refuseDualConfirmInvalid)
	case storedAction != action:
		return nil, status.Errorf(codes.FailedPrecondition, "%s: 确认令牌动作不匹配", refuseDualConfirmInvalid)
	case storedKind != "" && storedKind != targetKind:
		return nil, status.Errorf(codes.FailedPrecondition, "%s: 确认令牌目标类型不匹配", refuseDualConfirmInvalid)
	case storedTarget != targetID:
		return nil, status.Errorf(codes.FailedPrecondition, "%s: 确认令牌目标不匹配", refuseDualConfirmInvalid)
	case issuer == principalID:
		// 双人确认的语义要求：发起人与复核人不得为同一主体。
		return nil, status.Errorf(codes.FailedPrecondition,
			"%s: 双人确认需由另一操作者提交", refuseDualConfirmInvalid)
	}
	// 重签次数：同一动作＋目标累计签发的令牌数（含本次消费的令牌）。
	var attempts int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.console_confirmation_tokens
		 WHERE site_id=$1 AND action=$2 AND target_kind=$3 AND target_id=$4`,
		siteID, action, targetKind, targetID).Scan(&attempts); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.console_confirmation_tokens SET used_at=now()
		 WHERE site_id=$1 AND token_id=$2 AND used_at IS NULL`, siteID, tokenID); err != nil {
		return nil, err
	}
	return &dualConfirmConsumption{
		Issuer: issuer, IssuedAt: issuedAt, ExpiresAt: expiresAt, Attempts: attempts,
	}, nil
}
