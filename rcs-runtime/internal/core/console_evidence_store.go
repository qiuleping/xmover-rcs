package core

// 控制台证据查询与导出存储（22 契约 §5）：交接明细、命令执行证据、回传事件
// 分页查询，以及异步导出状态与制品（bytea，随站点主备复制）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// protoUnmarshalJSON 解析内部 protojson 负载（忽略未知字段以兼容旧负载）。
func protoUnmarshalJSON(raw []byte, msg proto.Message) error {
	return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(raw, msg)
}

// ---------- 回传事件列表 ----------

// listCallbackEvents 分页查询回传事件（发生时间＝created_at 倒序）。
func (s *Store) listCallbackEvents(ctx context.Context, siteID string, req *rcsv1.ListCallbackEventsRequest) (*rcsv1.ListCallbackEventsReply, error) {
	pageSize := normalizePageSize(req.GetPageSize())
	page, err := decodePageToken(req.GetPageToken())
	if err != nil {
		return nil, err
	}
	args := []any{siteID}
	where := "site_id=$1 AND event_key IS NOT NULL"
	add := func(cond string, v any) {
		args = append(args, v)
		where += " AND " + cond + "=$" + itoa(len(args))
	}
	if v := strings.ToUpper(strings.TrimSpace(req.GetStatus())); v != "" {
		dbStatus, ok := outboxDBStatus(v)
		if !ok {
			return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: status 非法")
		}
		add("status", dbStatus)
	}
	if v := strings.TrimSpace(req.GetDestinationId()); v != "" {
		add("destination_id", v)
	}
	if v := strings.TrimSpace(req.GetTaskId()); v != "" {
		add("task_id", v)
	}
	if req.GetFrom() != nil {
		args = append(args, req.GetFrom().AsTime())
		where += " AND created_at >= $" + itoa(len(args))
	}
	if req.GetTo() != nil {
		args = append(args, req.GetTo().AsTime())
		where += " AND created_at <= $" + itoa(len(args))
	}
	if page != nil {
		args = append(args, page.At, page.ID)
		where += " AND (created_at, COALESCE(event_key,'')) < ($" + itoa(len(args)-1) +
			", $" + itoa(len(args)) + ")"
	}
	args = append(args, pageSize+1)
	rows, err := s.db.Query(ctx,
		`SELECT COALESCE(event_key,''), destination_id, payload, payload::text, status,
		        delivery_attempt, manual_resend_count, last_http_status,
		        COALESCE(last_error_code,''), lease_expires_at, COALESCE(task_id,''),
		        projection_version, COALESCE(worker_id,''), retry_at, created_at
		 FROM rcs_core.outbox WHERE `+where+`
		 ORDER BY created_at DESC, COALESCE(event_key,'') DESC LIMIT $`+itoa(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reply := &rcsv1.ListCallbackEventsReply{}
	var lastAt time.Time
	var lastID string
	for rows.Next() {
		var ev outboxEvent
		if err := rows.Scan(&ev.EventKey, &ev.DestinationID, &ev.Payload, &ev.PayloadText,
			&ev.Status, &ev.DeliveryAttempt, &ev.ManualResendCount, &ev.LastHTTPStatus,
			&ev.LastErrorCode, &ev.LeaseExpiresAt, &ev.TaskID, &ev.ProjectionVersion,
			&ev.ClaimedBy, &ev.RetryAt, &ev.CreatedAt); err != nil {
			return nil, err
		}
		if len(reply.Items) >= pageSize {
			// 游标必须指向最后一条已返回记录，下一页才不会跳过当前多读的一条。
			reply.NextPageToken = encodePageToken(lastAt, lastID)
			break
		}
		reply.Items = append(reply.Items, callbackEventView(&ev))
		lastAt, lastID = ev.CreatedAt, ev.EventKey
	}
	reply.PageSize = uint32(pageSize)
	reply.HasMore = reply.NextPageToken != ""
	return reply, rows.Err()
}

// outboxDBStatus 把契约状态名映射为数据库值。
func outboxDBStatus(name string) (string, bool) {
	switch name {
	case "PENDING":
		return "pending", true
	case "CLAIMED":
		return "claimed", true
	case "NEEDS_REVIEW":
		return "review", true
	case "DELIVERED":
		return "delivered", true
	default:
		return "", false
	}
}

// callbackEventView 组装事件视图（不返回租约令牌）。
func callbackEventView(ev *outboxEvent) *rcsv1.CallbackEventView {
	meta := parseCallbackEvent(ev)
	return &rcsv1.CallbackEventView{
		EventId:           ev.EventKey,
		DestinationId:     ev.DestinationID,
		TaskId:            meta.TaskID,
		ExternalTaskId:    meta.ExternalTaskID,
		EventType:         meta.EventType,
		Status:            outboxStatusName(ev.Status),
		DeliveryAttempt:   uint32(ev.DeliveryAttempt),
		ManualResendCount: uint32(ev.ManualResendCount),
		LastHttpStatus:    optionalUint32(ev.LastHTTPStatus),
		LastErrorCode:     ev.LastErrorCode,
		OccurredAt:        tsOrNil(meta.OccurredAt),
		NextAttemptAt:     tsOrNil(timeOf(ev.RetryAt)),
		PayloadDigest:     payloadDigest(ev.PayloadText),
		ReqId:             ev.EventKey,
		ReqTime:           meta.ReqTime,
		ClaimedBy:         ev.ClaimedBy,
	}
}

// timeOf 解引用可空时间（nil 返回零值）。
func timeOf(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// ---------- 交接证据 ----------

// handoverRow 是交接明细行。
type handoverRow struct {
	HandoverID     string
	CarrierNos     []string
	TaskID         string
	StepID         string
	LoadID         string
	FromPointID    string
	ToPointID      string
	Outcome        int32
	OccurredAt     time.Time
	Reason         string
	ConfirmedPoint string
}

// handoverOutcomeName 把库内枚举映射为契约稳定值。
func handoverOutcomeName(v int32) string {
	switch v {
	case 1:
		return "CONFIRMED"
	case 2:
		return "FAILED"
	case 3:
		return "NEEDS_RECONCILIATION"
	default:
		return "UNSPECIFIED"
	}
}

// handoverOutcomeValue 把契约值映射为库内枚举。
func handoverOutcomeValue(name string) (int32, bool) {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "CONFIRMED":
		return 1, true
	case "FAILED":
		return 2, true
	case "NEEDS_RECONCILIATION":
		return 3, true
	default:
		return 0, false
	}
}

// decodeCarrierNos 解析任务程序中的载具号数组（缺失/损坏返回空）。
func decodeCarrierNos(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var carriers []string
	if err := json.Unmarshal(raw, &carriers); err != nil {
		return nil
	}
	return carriers
}

// listHandoverEvidence 分页查询交接明细（occurred_at 倒序、handover_id 倒序）。
func (s *Store) listHandoverEvidence(ctx context.Context, siteID string, req *rcsv1.ListHandoverEvidenceRequest) (*rcsv1.ListHandoverEvidenceReply, error) {
	pageSize := normalizePageSize(req.GetPageSize())
	page, err := decodePageToken(req.GetPageToken())
	if err != nil {
		return nil, err
	}
	args := []any{siteID}
	where := "h.site_id=$1"
	if v := strings.TrimSpace(req.GetTaskId()); v != "" {
		args = append(args, v)
		where += " AND h.task_id=$" + itoa(len(args))
	}
	if v := strings.TrimSpace(req.GetOutcome()); v != "" {
		value, ok := handoverOutcomeValue(v)
		if !ok {
			return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: outcome 非法")
		}
		args = append(args, value)
		where += " AND h.outcome=$" + itoa(len(args))
	}
	if req.GetFrom() != nil {
		args = append(args, req.GetFrom().AsTime())
		where += " AND h.occurred_at >= $" + itoa(len(args))
	}
	if req.GetTo() != nil {
		args = append(args, req.GetTo().AsTime())
		where += " AND h.occurred_at <= $" + itoa(len(args))
	}
	if page != nil {
		args = append(args, page.At, page.ID)
		where += " AND (h.occurred_at, h.handover_id) < ($" + itoa(len(args)-1) + ", $" + itoa(len(args)) + ")"
	}
	args = append(args, pageSize+1)
	rows, err := s.db.Query(ctx,
		`SELECT h.handover_id, COALESCE(h.task_id,''), COALESCE(h.step_id,''), COALESCE(h.load_id,''),
		        COALESCE(h.from_point_id,''), COALESCE(h.to_point_id,''), h.outcome, h.occurred_at,
		        COALESCE(h.reason,''),
		        CASE WHEN h.outcome=1 THEN COALESCE(h.to_point_id,'') ELSE '' END,
		        COALESCE(t.program->'carrierNos','[]'::jsonb)
		 FROM rcs_core.handovers h
		 LEFT JOIN rcs_core.tasks t ON t.task_id=h.task_id
		 WHERE `+where+`
		 ORDER BY h.occurred_at DESC, h.handover_id DESC LIMIT $`+itoa(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reply := &rcsv1.ListHandoverEvidenceReply{}
	var lastAt time.Time
	var lastID string
	for rows.Next() {
		var row handoverRow
		var carrierJSON []byte
		if err := rows.Scan(&row.HandoverID, &row.TaskID, &row.StepID, &row.LoadID,
			&row.FromPointID, &row.ToPointID, &row.Outcome, &row.OccurredAt, &row.Reason,
			&row.ConfirmedPoint, &carrierJSON); err != nil {
			return nil, err
		}
		row.CarrierNos = decodeCarrierNos(carrierJSON)
		if len(reply.Items) >= pageSize {
			reply.NextPageToken = encodePageToken(lastAt, lastID)
			break
		}
		reply.Items = append(reply.Items, handoverEvidence(&row))
		lastAt, lastID = row.OccurredAt, row.HandoverID
	}
	reply.PageSize = uint32(pageSize)
	reply.HasMore = reply.NextPageToken != ""
	return reply, rows.Err()
}

// handoverEvidence 组装交接证据（reason 自由文本不自动改写）。
func handoverEvidence(row *handoverRow) *rcsv1.HandoverEvidence {
	view := &rcsv1.HandoverEvidence{
		HandoverId:           row.HandoverID,
		TaskId:               row.TaskID,
		StepId:               row.StepID,
		LoadId:               row.LoadID,
		FromPointId:          row.FromPointID,
		ToPointId:            row.ToPointID,
		Outcome:              handoverOutcomeName(row.Outcome),
		OccurredAt:           timestamppb.New(row.OccurredAt),
		ConfirmedLoadPointId: row.ConfirmedPoint,
	}
	for _, carrier := range row.CarrierNos {
		view.CarrierNosMasked = append(view.CarrierNosMasked, maskCarrierNo(carrier))
	}
	if row.Reason != "" {
		view.Reason = &rcsv1.Issue{Message: row.Reason}
	}
	return view
}

// getHandoverEvidence 读取单条交接并附关联命令/回传事件引用。
func (s *Store) getHandoverEvidence(ctx context.Context, siteID, handoverID string) (*rcsv1.HandoverEvidence, error) {
	var row handoverRow
	var carrierJSON []byte
	err := s.db.QueryRow(ctx,
		`SELECT h.handover_id, COALESCE(h.task_id,''), COALESCE(h.step_id,''), COALESCE(h.load_id,''),
		        COALESCE(h.from_point_id,''), COALESCE(h.to_point_id,''), h.outcome, h.occurred_at,
		        COALESCE(h.reason,''),
		        CASE WHEN h.outcome=1 THEN COALESCE(h.to_point_id,'') ELSE '' END,
		        COALESCE(t.program->'carrierNos','[]'::jsonb)
		 FROM rcs_core.handovers h
		 LEFT JOIN rcs_core.tasks t ON t.task_id=h.task_id
		 WHERE h.site_id=$1 AND h.handover_id=$2`,
		siteID, handoverID).Scan(&row.HandoverID, &row.TaskID, &row.StepID, &row.LoadID,
		&row.FromPointID, &row.ToPointID, &row.Outcome, &row.OccurredAt, &row.Reason,
		&row.ConfirmedPoint, &carrierJSON)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "HANDOVER_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	row.CarrierNos = decodeCarrierNos(carrierJSON)
	view := handoverEvidence(&row)
	if row.TaskID != "" {
		view.RelatedCommandIds = s.relatedIDs(ctx,
			`SELECT DISTINCT command_id FROM rcs_core.send_attempts
			 WHERE site_id=$1 AND task_id=$2 ORDER BY command_id LIMIT 20`, siteID, row.TaskID)
		view.RelatedEventIds = s.relatedIDs(ctx,
			`SELECT COALESCE(event_key,'') FROM rcs_core.outbox
			 WHERE site_id=$1 AND task_id=$2 AND event_key IS NOT NULL
			 ORDER BY created_at DESC LIMIT 20`, siteID, row.TaskID)
	}
	return view, nil
}

// relatedIDs 查询关联 ID 列表（查询失败返回空，证据详情不因附带引用失败）。
func (s *Store) relatedIDs(ctx context.Context, sql string, args ...any) []string {
	rows, err := s.db.Query(ctx, sql, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err == nil && v != "" {
			out = append(out, v)
		}
	}
	return out
}

// ---------- 命令证据 ----------

// commandRow 是命令发送尝试证据行。
type commandRow struct {
	AttemptID      string
	CommandID      string
	TaskID         string
	StepID         string
	DeviceID       string
	AttemptNo      int32
	Disposition    string
	SessionGen     int64
	ProtocolRef    []byte
	SentAt         time.Time
	LastEvidenceAt *time.Time
}

// commandStateName 把库内处置映射为契约稳定状态。
func commandStateName(disposition string) string {
	switch disposition {
	case "committed", "attempted":
		return "ATTEMPTED"
	case "unknown":
		return "RESULT_UNKNOWN"
	case "rejected":
		return "REJECTED_BEFORE_SEND"
	case "succeeded":
		return "CONFIRMED"
	case "failed":
		return "FAILED"
	case "canceled":
		return "CANCELED"
	case "not_executed":
		return "NOT_EXECUTED"
	default:
		return strings.ToUpper(disposition)
	}
}

// listCommandEvidence 分页查询发送尝试与现场证据（sent_at 倒序）。
func (s *Store) listCommandEvidence(ctx context.Context, siteID string, req *rcsv1.ListCommandEvidenceRequest) (*rcsv1.ListCommandEvidenceReply, error) {
	pageSize := normalizePageSize(req.GetPageSize())
	page, err := decodePageToken(req.GetPageToken())
	if err != nil {
		return nil, err
	}
	args := []any{siteID}
	where := "sa.site_id=$1"
	if v := strings.TrimSpace(req.GetTaskId()); v != "" {
		args = append(args, v)
		where += " AND sa.task_id=$" + itoa(len(args))
	}
	if v := strings.TrimSpace(req.GetDeviceId()); v != "" {
		args = append(args, v)
		where += " AND sa.device_id=$" + itoa(len(args))
	}
	if req.GetFrom() != nil {
		args = append(args, req.GetFrom().AsTime())
		where += " AND sa.sent_at >= $" + itoa(len(args))
	}
	if req.GetTo() != nil {
		args = append(args, req.GetTo().AsTime())
		where += " AND sa.sent_at <= $" + itoa(len(args))
	}
	if page != nil {
		args = append(args, page.At, page.ID)
		where += " AND (sa.sent_at, sa.attempt_id) < ($" + itoa(len(args)-1) + ", $" + itoa(len(args)) + ")"
	}
	args = append(args, pageSize+1)
	rows, err := s.db.Query(ctx,
		`SELECT sa.attempt_id, sa.command_id, COALESCE(sa.task_id,''), COALESCE(sa.step_id,''),
		        sa.device_id, sa.attempt_no, sa.disposition, sa.session_generation,
		        sa.protocol_ref, sa.sent_at,
		        (SELECT max(ce.observed_at) FROM rcs_core.control_events ce
		         WHERE ce.site_id=sa.site_id AND ce.device_id=sa.device_id
		           AND ce.evidence->>'commandId' = sa.command_id) AS last_evidence_at
		 FROM rcs_core.send_attempts sa WHERE `+where+`
		 ORDER BY sa.sent_at DESC, sa.attempt_id DESC LIMIT $`+itoa(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reply := &rcsv1.ListCommandEvidenceReply{}
	var lastAt time.Time
	var lastID string
	for rows.Next() {
		var row commandRow
		if err := rows.Scan(&row.AttemptID, &row.CommandID, &row.TaskID, &row.StepID,
			&row.DeviceID, &row.AttemptNo, &row.Disposition, &row.SessionGen,
			&row.ProtocolRef, &row.SentAt, &row.LastEvidenceAt); err != nil {
			return nil, err
		}
		if len(reply.Items) >= pageSize {
			reply.NextPageToken = encodePageToken(lastAt, lastID)
			break
		}
		reply.Items = append(reply.Items, commandEvidence(&row))
		lastAt, lastID = row.SentAt, row.AttemptID
	}
	reply.PageSize = uint32(pageSize)
	reply.HasMore = reply.NextPageToken != ""
	return reply, rows.Err()
}

// commandEvidence 组装命令证据（协议引用只取白名单字段）。
func commandEvidence(row *commandRow) *rcsv1.CommandEvidence {
	view := &rcsv1.CommandEvidence{
		CommandId:         row.CommandID,
		TaskId:            row.TaskID,
		StepId:            row.StepID,
		DeviceId:          row.DeviceID,
		AttemptNo:         uint32(row.AttemptNo),
		State:             commandStateName(row.Disposition),
		SessionGeneration: uint64(row.SessionGen),
		SentAt:            timestamppb.New(row.SentAt),
		LastEvidenceAt:    tsOrNil(timeOf(row.LastEvidenceAt)),
	}
	var ref struct {
		OrderId       string `json:"orderId"`
		OrderUpdateId uint32 `json:"orderUpdateId"`
		ActionId      string `json:"actionId"`
	}
	if len(row.ProtocolRef) > 0 && json.Unmarshal(row.ProtocolRef, &ref) == nil {
		view.OrderId = ref.OrderId
		view.OrderUpdateId = ref.OrderUpdateId
		view.ActionId = ref.ActionId
	}
	return view
}

// ---------- 导出 ----------

// exportRow 是导出状态行。
type exportRow struct {
	ExportID      string
	OperationID   string
	RequestID     string
	State         string
	Kind          string
	Format        string
	FiltersDigest string
	RowCount      int64
	SizeBytes     int64
	SHA256        string
	CreatedAt     time.Time
	StartedAt     *time.Time
	CompletedAt   *time.Time
	ExpiresAt     *time.Time
	FailureReason string
	Artifact      []byte
	Filters       []byte
}

// evidenceExportView 组装导出视图（operationId/requestId 取创建时记录）。
func evidenceExportView(row *exportRow) *rcsv1.EvidenceExportView {
	return &rcsv1.EvidenceExportView{
		ExportId: row.ExportID, State: row.State, Kind: row.Kind, Format: row.Format,
		FiltersDigest: row.FiltersDigest, RowCount: uint64(row.RowCount),
		SizeBytes: uint64(row.SizeBytes), Sha256: row.SHA256,
		CreatedAt: tsOrNil(row.CreatedAt), CompletedAt: tsOrNil(timeOf(row.CompletedAt)),
		ExpiresAt: tsOrNil(timeOf(row.ExpiresAt)), FailureReason: row.FailureReason,
		RequestId: row.RequestID, OperationId: row.OperationID,
	}
}

// getEvidenceExport 按 export_id 读取导出状态（含制品）。
func (s *Store) getEvidenceExport(ctx context.Context, siteID, exportID string) (*exportRow, error) {
	var row exportRow
	err := s.db.QueryRow(ctx,
		`SELECT export_id, operation_id, request_id, state, kind, format, filters_digest,
		        row_count, size_bytes, sha256, created_at, started_at, completed_at,
		        expires_at, failure_reason, artifact, filters
		 FROM rcs_core.evidence_exports WHERE site_id=$1 AND export_id=$2`,
		siteID, exportID).Scan(&row.ExportID, &row.OperationID, &row.RequestID, &row.State,
		&row.Kind, &row.Format, &row.FiltersDigest, &row.RowCount, &row.SizeBytes,
		&row.SHA256, &row.CreatedAt, &row.StartedAt, &row.CompletedAt, &row.ExpiresAt,
		&row.FailureReason, &row.Artifact, &row.Filters)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "EXPORT_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// countExportRows 按筛选条件预估导出行数（创建时超过上限直接拒绝）。
func (s *Store) countExportRows(ctx context.Context, q store.Querier, siteID, kind string,
	filters evidenceExportFilters, from, to time.Time) (int64, error) {
	var count int64
	switch kind {
	case "HANDOVER":
		args := []any{siteID, from, to}
		where := "site_id=$1 AND occurred_at >= $2 AND occurred_at <= $3"
		if filters.TaskID != "" {
			args = append(args, filters.TaskID)
			where += " AND task_id=$" + itoa(len(args))
		}
		if filters.Outcome != "" {
			value, _ := handoverOutcomeValue(filters.Outcome)
			args = append(args, value)
			where += " AND outcome=$" + itoa(len(args))
		}
		err := q.QueryRow(ctx, `SELECT count(*) FROM rcs_core.handovers WHERE `+where,
			args...).Scan(&count)
		return count, err
	case "COMMAND":
		args := []any{siteID, from, to}
		where := "site_id=$1 AND sent_at >= $2 AND sent_at <= $3"
		if filters.TaskID != "" {
			args = append(args, filters.TaskID)
			where += " AND task_id=$" + itoa(len(args))
		}
		if filters.DeviceID != "" {
			args = append(args, filters.DeviceID)
			where += " AND device_id=$" + itoa(len(args))
		}
		err := q.QueryRow(ctx, `SELECT count(*) FROM rcs_core.send_attempts WHERE `+where,
			args...).Scan(&count)
		return count, err
	default:
		args := []any{siteID, from, to}
		where := "site_id=$1 AND created_at >= $2 AND created_at <= $3 AND event_key IS NOT NULL"
		if filters.TaskID != "" {
			args = append(args, filters.TaskID)
			where += " AND task_id=$" + itoa(len(args))
		}
		if filters.DestinationID != "" {
			args = append(args, filters.DestinationID)
			where += " AND destination_id=$" + itoa(len(args))
		}
		if filters.Status != "" {
			dbStatus, _ := outboxDBStatus(filters.Status)
			args = append(args, dbStatus)
			where += " AND status=$" + itoa(len(args))
		}
		err := q.QueryRow(ctx, `SELECT count(*) FROM rcs_core.outbox WHERE `+where,
			args...).Scan(&count)
		return count, err
	}
}

// ---------- 派发复核 ----------

// reevaluationRow 是复核记录。
type reevaluationRow struct {
	ReevaluationID      string
	State               string
	TargetType          string
	TargetID            string
	TaskVersion         int64
	ExpectedTaskVersion *int64
	RequestedAt         time.Time
	StartedAt           *time.Time
	DecidedAt           *time.Time
	ExpiresAt           *time.Time
	NextEligibleAt      *time.Time
	GateCode            string
	GateDetail          string
	Checks              []byte
	OperationID         string
	RequestedBy         string
	SiteEpoch           int64
}

// reevaluationView 组装复核视图。
func reevaluationView(row *reevaluationRow) *rcsv1.DispatchReevaluationView {
	view := &rcsv1.DispatchReevaluationView{
		ReevaluationId: row.ReevaluationID, State: row.State, TargetType: row.TargetType,
		TaskId: row.TargetID, TaskVersion: uint64(row.TaskVersion),
		RequestedAt: tsOrNil(row.RequestedAt), StartedAt: tsOrNil(timeOf(row.StartedAt)),
		DecidedAt: tsOrNil(timeOf(row.DecidedAt)), ExpiresAt: tsOrNil(timeOf(row.ExpiresAt)),
		NextEligibleAt: tsOrNil(timeOf(row.NextEligibleAt)),
		OperationId:    row.OperationID, RequestedBy: row.RequestedBy,
	}
	if row.GateCode != "" || row.GateDetail != "" {
		view.Gate = &rcsv1.GateReason{Code: row.GateCode, Detail: row.GateDetail}
	}
	view.Checks = decodeGateChecks(row.Checks)
	return view
}

// gateCheckRecord 是复核项持久化形状。
type gateCheckRecord struct {
	Check      string     `json:"check"`
	Result     string     `json:"result"`
	Code       string     `json:"code,omitempty"`
	Detail     string     `json:"detail,omitempty"`
	EvidenceAt *time.Time `json:"evidenceAt,omitempty"`
}

// decodeGateChecks 解码复核项。
func decodeGateChecks(raw []byte) []*rcsv1.GateCheck {
	if len(raw) == 0 {
		return nil
	}
	var records []gateCheckRecord
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil
	}
	out := make([]*rcsv1.GateCheck, 0, len(records))
	for _, r := range records {
		check := &rcsv1.GateCheck{Check: r.Check, Result: r.Result, Detail: r.Detail}
		if r.EvidenceAt != nil {
			check.EvidenceAt = timestamppb.New(*r.EvidenceAt)
		}
		out = append(out, check)
	}
	return out
}

// getReevaluation 读取复核记录（保留期外返回 NOT_FOUND）。
func (s *Store) getReevaluation(ctx context.Context, siteID, reevaluationID string, retention time.Duration) (*reevaluationRow, error) {
	var row reevaluationRow
	err := s.db.QueryRow(ctx,
		`SELECT reevaluation_id, state, target_type, target_id, task_version,
		        expected_task_version, requested_at, started_at, decided_at, expires_at,
		        next_eligible_at, gate_code, gate_detail, checks, operation_id,
		        requested_by, site_epoch
		 FROM rcs_core.dispatch_reevaluations
		 WHERE site_id=$1 AND reevaluation_id=$2 AND requested_at > now() - $3::interval`,
		siteID, reevaluationID, durationInterval(retention)).Scan(
		&row.ReevaluationID, &row.State, &row.TargetType, &row.TargetID, &row.TaskVersion,
		&row.ExpectedTaskVersion, &row.RequestedAt, &row.StartedAt, &row.DecidedAt,
		&row.ExpiresAt, &row.NextEligibleAt, &row.GateCode, &row.GateDetail, &row.Checks,
		&row.OperationID, &row.RequestedBy, &row.SiteEpoch)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "REEVALUATION_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// ---------- 工具 ----------

// normalizePageSize 归一化分页大小（缺省 50、上限 200）。
func normalizePageSize(v uint32) int {
	if v == 0 {
		return 50
	}
	if v > 200 {
		return 200
	}
	return int(v)
}

// itoa 是十进制串转换（SQL 占位符拼接）。
func itoa(v int) string {
	return strconv.Itoa(v)
}

// durationInterval 把时长转为 PostgreSQL interval 文本。
func durationInterval(d time.Duration) string {
	return strconv.FormatInt(int64(d/time.Second), 10) + " seconds"
}

// filterDigest 计算导出筛选摘要（kind/format/筛选条件，键序无关）。
func filterDigest(kind, format string, filters map[string]any) string {
	keys := make([]string, 0, len(filters))
	for k := range filters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(kind)
	b.WriteString("|")
	b.WriteString(format)
	for _, k := range keys {
		v, _ := json.Marshal(filters[k])
		b.WriteString("|")
		b.WriteString(k)
		b.WriteString("=")
		b.Write(v)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return "sha256:" + hex.EncodeToString(sum[:])
}
