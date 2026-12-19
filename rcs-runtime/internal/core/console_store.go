package core

// 控制台处置存储（22 契约 Q9–Q12）：动作授权、幂等台账、一次性确认令牌、
// 回传重投、证据查询、导出与派发复核的 SQL 访问。业务判定与错误码在
// console.go，异步处理在 console_worker.go。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/platform"
	"rcs.local/runtime/internal/store"
)

// ---------- Q10 动作授权 ----------

// HasConsoleGrant 判定 (site, principal, action) 是否存在启用的站点级授权行。
// 非 SITE 行（DOMAIN/AREA）不参与判定、不放宽权限；查询失败按 fail-closed 拒绝。
func (s *Store) HasConsoleGrant(ctx context.Context, siteID, principalID, action string) (bool, error) {
	var exists bool
	err := s.db.QueryRow(ctx,
		`SELECT EXISTS (
		     SELECT 1 FROM rcs_core.console_grants
		     WHERE site_id=$1 AND principal_id=$2 AND action=$3
		       AND scope_type='SITE' AND scope_id='' AND enabled
		 )`, siteID, principalID, action).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists, nil
}

// ---------- 通用幂等台账 ----------

// consoleOperation 是一条幂等台账记录。
type consoleOperation struct {
	Digest    string
	ResultRef string
}

// lockConsoleOperation 在事务内读取幂等台账（不存在返回 nil）。
func lockConsoleOperation(ctx context.Context, tx store.Tx, siteID, action, operationID string) (*consoleOperation, error) {
	var op consoleOperation
	err := tx.QueryRow(ctx,
		`SELECT request_digest, result_ref FROM rcs_core.console_operations
		 WHERE site_id=$1 AND action=$2 AND operation_id=$3 FOR UPDATE`,
		siteID, action, operationID).Scan(&op.Digest, &op.ResultRef)
	if err == store.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &op, nil
}

// insertConsoleOperation 写入幂等台账（与业务变更同事务）。
func insertConsoleOperation(ctx context.Context, tx store.Tx, siteID, action, operationID,
	digest, resultRef, principalID string) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.console_operations
		 (site_id, action, operation_id, request_digest, result_ref, principal_id)
		 VALUES ($1,$2,$3,$4,$5,$6)`,
		siteID, action, operationID, digest, resultRef, principalID)
	return err
}

// ---------- 回传事件 ----------

// outboxEvent 是控制台读取的 Outbox 投影（不含租约令牌原文）。
type outboxEvent struct {
	EventKey          string
	DestinationID     string
	Payload           []byte
	PayloadText       string
	Status            string
	DeliveryAttempt   int32
	ManualResendCount int32
	LastHTTPStatus    *int32
	LastErrorCode     string
	LeaseExpiresAt    *time.Time
	TaskID            string
	ProjectionVersion int64
	ClaimedBy         string
	RetryAt           *time.Time
	CreatedAt         time.Time
}

// outboxStatusName 把数据库状态映射为契约稳定值。
func outboxStatusName(status string) string {
	switch status {
	case "pending":
		return "PENDING"
	case "claimed":
		return "CLAIMED"
	case "review":
		return "NEEDS_REVIEW"
	case "delivered":
		return "DELIVERED"
	default:
		return strings.ToUpper(status)
	}
}

// loadOutboxEvent 按 event_key 读取站点内事件；不存在返回 nil。
func (s *Store) loadOutboxEvent(ctx context.Context, q store.Querier, siteID, eventID string) (*outboxEvent, error) {
	var ev outboxEvent
	err := q.QueryRow(ctx,
		`SELECT COALESCE(event_key,''), destination_id, payload, payload::text, status,
		        delivery_attempt, manual_resend_count, last_http_status,
		        COALESCE(last_error_code,''), lease_expires_at, COALESCE(task_id,''),
		        projection_version, COALESCE(worker_id,''), retry_at, created_at
		 FROM rcs_core.outbox
		 WHERE site_id=$1 AND event_key=$2`,
		siteID, eventID).Scan(&ev.EventKey, &ev.DestinationID, &ev.Payload, &ev.PayloadText,
		&ev.Status, &ev.DeliveryAttempt, &ev.ManualResendCount, &ev.LastHTTPStatus,
		&ev.LastErrorCode, &ev.LeaseExpiresAt, &ev.TaskID, &ev.ProjectionVersion,
		&ev.ClaimedBy, &ev.RetryAt, &ev.CreatedAt)
	if err == store.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

// lockOutboxEvent 在重投事务内锁定事件行。
func lockOutboxEvent(ctx context.Context, tx store.Tx, siteID, eventID string) (*outboxEvent, error) {
	var ev outboxEvent
	err := tx.QueryRow(ctx,
		`SELECT COALESCE(event_key,''), destination_id, payload, payload::text, status,
		        delivery_attempt, manual_resend_count, last_http_status,
		        COALESCE(last_error_code,''), lease_expires_at, COALESCE(task_id,''),
		        projection_version, COALESCE(worker_id,''), retry_at, created_at
		 FROM rcs_core.outbox
		 WHERE site_id=$1 AND event_key=$2 FOR UPDATE`,
		siteID, eventID).Scan(&ev.EventKey, &ev.DestinationID, &ev.Payload, &ev.PayloadText,
		&ev.Status, &ev.DeliveryAttempt, &ev.ManualResendCount, &ev.LastHTTPStatus,
		&ev.LastErrorCode, &ev.LeaseExpiresAt, &ev.TaskID, &ev.ProjectionVersion,
		&ev.ClaimedBy, &ev.RetryAt, &ev.CreatedAt)
	if err == store.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

// payloadDigest 计算事件负载摘要（jsonb 规范化文本），重投始终复用原报文。
func payloadDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// callbackEventMeta 是事件快照中控制台展示所需的稳定字段。
type callbackEventMeta struct {
	TaskID         string
	ExternalTaskID string
	EventType      string
	OccurredAt     time.Time
	ReqTime        string // 与回传工作者同格式的原始 ReqTime（UTC、无时区）
}

// parseCallbackEvent 解析事件快照（负载不可解析时返回零值，不阻断查询）。
func parseCallbackEvent(ev *outboxEvent) callbackEventMeta {
	var meta callbackEventMeta
	var ce rcsv1.CallbackEvent
	if err := protoUnmarshalJSON(ev.Payload, &ce); err != nil {
		return meta
	}
	meta.TaskID = ce.GetTaskId()
	meta.ExternalTaskID = ce.GetExternalTaskId()
	if ce.GetOccurredAt() != nil {
		meta.OccurredAt = ce.GetOccurredAt().AsTime()
	}
	// 实际投递直接使用事件 occurredAt；缺失时 AsTime 为零值纪元，预览保持一致。
	meta.ReqTime = platform.FormatWMSReqTime(ce.GetOccurredAt().AsTime())
	switch p := ce.GetPayload().(type) {
	case *rcsv1.CallbackEvent_StatusChanged:
		meta.EventType = "statusChanged"
		if meta.TaskID == "" {
			meta.TaskID = p.StatusChanged.GetTaskId()
		}
	case *rcsv1.CallbackEvent_Handover:
		meta.EventType = "handover"
	case *rcsv1.CallbackEvent_ResourceControl:
		meta.EventType = "resourceControl"
	}
	if meta.OccurredAt.IsZero() {
		meta.OccurredAt = ev.CreatedAt
	}
	return meta
}

// orderConflictEvent 返回同站点同目的端同任务、投影版本更大且已投递/领取中的事件。
func orderConflictEvent(ctx context.Context, q store.Querier, siteID string,
	ev *outboxEvent) (string, error) {
	if ev.TaskID == "" {
		return "", nil
	}
	var blocking string
	err := q.QueryRow(ctx,
		`SELECT COALESCE(event_key,'') FROM rcs_core.outbox
		 WHERE site_id=$1
		   AND destination_id=$2 AND task_id=$3 AND projection_version > $4
		   AND status IN ('delivered','claimed')
		 ORDER BY projection_version DESC, event_id DESC LIMIT 1`,
		siteID, ev.DestinationID, ev.TaskID, ev.ProjectionVersion).Scan(&blocking)
	if err == store.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return blocking, nil
}

// ---------- 一次性确认令牌 ----------

// tokenID 计算确认令牌摘要（不落令牌原文）。
func tokenID(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// issueConfirmationToken 登记一次性确认令牌（绑定站点/事件/报文摘要/尝试号/操作者）。
func (s *Store) issueConfirmationToken(ctx context.Context, siteID string, ev *outboxEvent,
	meta callbackEventMeta, principalID, token string, expiresAt time.Time) (string, error) {
	id := tokenID(token)
	_, err := s.db.Exec(ctx,
		`INSERT INTO rcs_core.console_confirmation_tokens
		 (token_id, site_id, event_id, destination_id, payload_digest, delivery_attempt,
		  principal_id, jti, expires_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		id, siteID, ev.EventKey, ev.DestinationID, payloadDigest(ev.PayloadText),
		ev.DeliveryAttempt, principalID, "cfm-"+newID(), expiresAt)
	if err != nil {
		return "", err
	}
	return id, nil
}

// confirmationToken 是令牌绑定内容。
type confirmationToken struct {
	TokenID         string
	EventID         string
	DestinationID   string
	Digest          string
	DeliveryAttempt int32
	PrincipalID     string
	ExpiresAt       time.Time
	UsedAt          *time.Time
}

// lockConfirmationToken 在重投事务内锁定令牌行；不存在返回 nil。
func lockConfirmationToken(ctx context.Context, tx store.Tx, siteID, token string) (*confirmationToken, error) {
	var t confirmationToken
	err := tx.QueryRow(ctx,
		`SELECT token_id, site_id, event_id, destination_id, payload_digest,
		        delivery_attempt, principal_id, expires_at, used_at
		 FROM rcs_core.console_confirmation_tokens
		 WHERE site_id=$1 AND token_id=$2 FOR UPDATE`,
		siteID, tokenID(token)).Scan(&t.TokenID, new(string), &t.EventID, &t.DestinationID,
		&t.Digest, &t.DeliveryAttempt, &t.PrincipalID, &t.ExpiresAt, &t.UsedAt)
	if err == store.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// ---------- 重投记录 ----------

// resendOperation 是重投记录。
type resendOperation struct {
	ResendID          string
	EventID           string
	DestinationID     string
	BeforeStatus      string
	AfterStatus       string
	DeliveryAttempt   int32
	ManualResendCount int32
	PayloadDigest     string
	CreatedAt         time.Time
}

// insertResendOperation 写重投记录（与 Outbox 更新同事务）。
func insertResendOperation(ctx context.Context, tx store.Tx, siteID string, ev *outboxEvent,
	meta callbackEventMeta, resendID, operationID, principalID, beforeStatus, afterStatus string,
	manualCount int32, confirmationTokenID, reason, requestID string) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.callback_resend_operations
		 (resend_id, site_id, event_id, event_key, destination_id, operation_id, principal_id,
		  before_status, after_status, delivery_attempt, manual_resend_count, payload_digest,
		  confirmation_token_id, reason, request_id)
		 VALUES ($1,$2,$3,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		resendID, siteID, ev.EventKey, ev.DestinationID, operationID, principalID,
		beforeStatus, afterStatus, ev.DeliveryAttempt, manualCount,
		payloadDigest(ev.PayloadText), confirmationTokenID, reason, requestID)
	return err
}

// getResendOperation 按 resend_id 读取重投记录。
func (s *Store) getResendOperation(ctx context.Context, q store.Querier,
	siteID, resendID string) (*resendOperation, error) {
	var op resendOperation
	err := q.QueryRow(ctx,
		`SELECT resend_id, event_id, destination_id, before_status, after_status,
		        delivery_attempt, manual_resend_count, payload_digest, created_at
		 FROM rcs_core.callback_resend_operations
		 WHERE site_id=$1 AND resend_id=$2`, siteID, resendID).Scan(
		&op.ResendID, &op.EventID, &op.DestinationID, &op.BeforeStatus, &op.AfterStatus,
		&op.DeliveryAttempt, &op.ManualResendCount, &op.PayloadDigest, &op.CreatedAt)
	if err == store.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &op, nil
}

// markTokenUsed 在成功重投事务内标记令牌一次性使用。
func markTokenUsed(ctx context.Context, tx store.Tx, tokenID string) error {
	_, err := tx.Exec(ctx,
		`UPDATE rcs_core.console_confirmation_tokens SET used_at=now()
		 WHERE token_id=$1 AND used_at IS NULL`, tokenID)
	return err
}

// ---------- 分页 ----------

// consolePage 是统一分页游标（发生时间倒序、同时间按对象 ID 倒序）。
type consolePage struct {
	At time.Time
	ID string
}

// encodePageToken 编码不透明分页游标。
func encodePageToken(at time.Time, id string) string {
	raw := at.UTC().Format(time.RFC3339Nano) + "|" + id
	return hex.EncodeToString([]byte(raw))
}

// decodePageToken 解码分页游标；空串表示首页。
func decodePageToken(token string) (*consolePage, error) {
	if strings.TrimSpace(token) == "" {
		return nil, nil
	}
	raw, err := hex.DecodeString(token)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: pageToken 非法")
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: pageToken 非法")
	}
	at, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: pageToken 非法")
	}
	return &consolePage{At: at, ID: parts[1]}, nil
}

// ---------- 审计与序号 ----------

// consoleDetailJSON 编码审计补充信息。
func consoleDetailJSON(detail map[string]any) string {
	if len(detail) == 0 {
		return "{}"
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// marshalChecks 把复核项编码为 JSON。
func marshalChecks(checks []*gateCheckRecord) []byte {
	raw, err := json.Marshal(checks)
	if err != nil {
		return []byte("[]")
	}
	return raw
}

// sortedStrings 返回去重排序后的字符串集合。
func sortedStrings(values []string) []string {
	set := make(map[string]bool, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v != "" {
			set[v] = true
		}
	}
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// tsOrNil 把时间转为 protobuf 时间戳（零值返回 nil）。
func tsOrNil(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

// optionalUint32 把可空整数转为 proto optional 值。
func optionalUint32(v *int32) *uint32 {
	if v == nil {
		return nil
	}
	out := uint32(*v)
	return &out
}

// audit 尽力写一条审计记录（失败仅记录在调用方决定；与 Service.recordAudit 同源）。
func (s *Store) audit(ctx context.Context, siteID, requestID, principalID, action,
	objectKey, result string, detail map[string]any) {
	_ = s.RecordAudit(ctx, siteID, &rcsv1.AuditRecord{
		RequestId: requestID, PrincipalId: principalID, Action: action,
		ObjectKey: objectKey, Result: result, Detail: consoleDetailJSON(detail),
	})
}
