package core

// 控制台异步工作者（22 契约 §5.5、§6.3）：导出生成、派发门禁复核与过期清理。
// 复核只读既有证据表，不写设备/资源/命令/交接/任务业务列；SATISFIED 只表示
// 门禁通过，任务仍由正常调度路径重新计算。

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"google.golang.org/grpc/codes"

	"rcs.local/runtime/internal/ha"
	"rcs.local/runtime/internal/store"
)

// ConsoleWorker 执行控制台异步任务（每站点一个实例即可，多实例靠行锁互斥）。
type ConsoleWorker struct {
	store    *Store
	siteID   string
	logger   *slog.Logger
	interval time.Duration
}

// NewConsoleWorker 构造异步工作者；缺省轮询间隔 1s。
func NewConsoleWorker(store *Store, siteID string, logger *slog.Logger) *ConsoleWorker {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(&discardWriter{}, nil))
	}
	return &ConsoleWorker{store: store, siteID: siteID, logger: logger, interval: time.Second}
}

// Run 周期处理待复核与待导出任务，直到上下文取消。
func (w *ConsoleWorker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n, err := w.RunOnce(ctx); err != nil {
				w.logger.Warn("console worker tick failed", "error", err)
			} else if n > 0 {
				w.logger.Info("console worker processed", "count", n)
			}
		}
	}
}

// RunOnce 处理一轮待办（导出与复核各至多一条），返回处理数量。
func (w *ConsoleWorker) RunOnce(ctx context.Context) (int, error) {
	processed := 0
	if ok, err := w.processNextExport(ctx); err != nil {
		return processed, err
	} else if ok {
		processed++
	}
	if ok, err := w.processNextReevaluation(ctx); err != nil {
		return processed, err
	} else if ok {
		processed++
	}
	if err := w.cleanup(ctx); err != nil {
		w.logger.Warn("console cleanup failed", "error", err)
	}
	return processed, nil
}

// ---------- 导出 ----------

// processNextExport 取出一个 QUEUED 导出并生成制品。
func (w *ConsoleWorker) processNextExport(ctx context.Context) (bool, error) {
	tx, err := w.store.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var exportID string
	err = tx.QueryRow(ctx,
		`SELECT export_id FROM rcs_core.evidence_exports
		 WHERE site_id=$1 AND state='QUEUED'
		 ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED`, w.siteID).Scan(&exportID)
	if err == store.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.evidence_exports SET state='RUNNING', started_at=now()
		 WHERE site_id=$1 AND export_id=$2`, w.siteID, exportID); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	if err := w.generateExport(ctx, exportID); err != nil {
		w.logger.Warn("export generation failed", "exportId", exportID, "error", err)
		w.failExport(ctx, exportID, err)
		return true, nil
	}
	return true, nil
}

// generateExport 读取业务数据、脱敏并写制品（JSONL/CSV），完成后置 READY。
func (w *ConsoleWorker) generateExport(ctx context.Context, exportID string) error {
	row, err := w.store.getEvidenceExport(ctx, w.siteID, exportID)
	if err != nil {
		return err
	}
	var filters evidenceExportFilters
	if err := json.Unmarshal(row.Filters, &filters); err != nil {
		return fmt.Errorf("筛选条件不可解析: %w", err)
	}
	from, to, err := exportTimeRange(filters)
	if err != nil {
		return err
	}
	var records []map[string]any
	switch row.Kind {
	case "HANDOVER":
		records, err = w.handoverExportRecords(ctx, filters, from, to)
	case "COMMAND":
		records, err = w.commandExportRecords(ctx, filters, from, to)
	default:
		records, err = w.callbackExportRecords(ctx, filters, from, to)
	}
	if err != nil {
		return err
	}
	var artifact []byte
	if row.Format == "CSV" {
		artifact, err = encodeExportCSV(row.Kind, records)
	} else {
		artifact, err = encodeExportJSONL(records)
	}
	if err != nil {
		return err
	}
	sha := sha256Bytes(artifact)
	sum := "sha256:" + hexString(sha)
	if _, err := w.store.db.Exec(ctx,
		`UPDATE rcs_core.evidence_exports
		 SET state='READY', row_count=$2, size_bytes=$3, sha256=$4, artifact=$5,
		     completed_at=now(), failure_reason=''
		 WHERE site_id=$1 AND export_id=$6`,
		w.siteID, len(records), len(artifact), sum, artifact, exportID); err != nil {
		return err
	}
	// 完成审计使用独立事务（失败不影响已就绪制品）。
	w.store.audit(ctx, w.siteID, "", "rcs-core", "evidence.export.completed", "export:"+exportID,
		auditResultOK, map[string]any{
			"rowCount": len(records), "sizeBytes": len(artifact), "sha256": sum,
		})
	return nil
}

// failExport 把导出置为 FAILED 并记录失败原因。
func (w *ConsoleWorker) failExport(ctx context.Context, exportID string, cause error) {
	reason := "ARTIFACT_UNAVAILABLE"
	if cause != nil {
		reason = "ARTIFACT_UNAVAILABLE: " + cause.Error()
	}
	_, _ = w.store.db.Exec(ctx,
		`UPDATE rcs_core.evidence_exports
		 SET state='FAILED', failure_reason=$2, completed_at=now()
		 WHERE site_id=$1 AND export_id=$3`, w.siteID, reason, exportID)
	w.store.audit(ctx, w.siteID, "", "rcs-core", "evidence.export.completed", "export:"+exportID,
		"error:ARTIFACT_UNAVAILABLE", map[string]any{"failureReason": reason})
}

// exportTimeRange 解析筛选时间范围（缺省最近 24 小时）。
func exportTimeRange(filters evidenceExportFilters) (time.Time, time.Time, error) {
	to := time.Now().UTC()
	from := to.Add(-consoleDefaultRange)
	var err error
	if filters.From != "" {
		from, err = time.Parse(time.RFC3339Nano, filters.From)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
	}
	if filters.To != "" {
		to, err = time.Parse(time.RFC3339Nano, filters.To)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
	}
	return from, to, nil
}

// handoverExportRecords 读取交接导出记录（与在线查询同一脱敏口径）。
func (w *ConsoleWorker) handoverExportRecords(ctx context.Context,
	filters evidenceExportFilters, from, to time.Time) ([]map[string]any, error) {
	args := []any{w.siteID, from, to}
	where := "h.site_id=$1 AND h.occurred_at >= $2 AND h.occurred_at <= $3"
	if filters.TaskID != "" {
		args = append(args, filters.TaskID)
		where += " AND h.task_id=$" + itoa(len(args))
	}
	if filters.Outcome != "" {
		value, _ := handoverOutcomeValue(filters.Outcome)
		args = append(args, value)
		where += " AND h.outcome=$" + itoa(len(args))
	}
	rows, err := w.store.db.Query(ctx,
		`SELECT h.handover_id, COALESCE(h.task_id,''), COALESCE(h.step_id,''), COALESCE(h.load_id,''),
		        COALESCE(h.from_point_id,''), COALESCE(h.to_point_id,''), h.outcome, h.occurred_at,
		        COALESCE(h.reason,''),
		        CASE WHEN h.outcome=1 THEN COALESCE(h.to_point_id,'') ELSE '' END,
		        COALESCE(t.program->'carrierNos','[]'::jsonb)
		 FROM rcs_core.handovers h
		 LEFT JOIN rcs_core.tasks t ON t.task_id=h.task_id
		 WHERE `+where+`
		 ORDER BY h.occurred_at DESC, h.handover_id DESC LIMIT $`+itoa(len(args)+1),
		append(args, consoleExportMaxRows+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var row handoverRow
		var carrierJSON []byte
		if err := rows.Scan(&row.HandoverID, &row.TaskID, &row.StepID, &row.LoadID,
			&row.FromPointID, &row.ToPointID, &row.Outcome, &row.OccurredAt, &row.Reason,
			&row.ConfirmedPoint, &carrierJSON); err != nil {
			return nil, err
		}
		row.CarrierNos = decodeCarrierNos(carrierJSON)
		maskedCarriers := make([]any, 0, len(row.CarrierNos))
		for _, carrier := range row.CarrierNos {
			maskedCarriers = append(maskedCarriers, maskCarrierNo(carrier))
		}
		record := map[string]any{
			"handoverId": row.HandoverID, "taskId": row.TaskID, "stepId": row.StepID,
			"loadId": row.LoadID, "fromPointId": row.FromPointID, "toPointId": row.ToPointID,
			"outcome":              handoverOutcomeName(row.Outcome),
			"occurredAt":           row.OccurredAt.UTC().Format(time.RFC3339),
			"confirmedLoadPointId": row.ConfirmedPoint,
			"carrierNosMasked":     maskedCarriers, "reason": row.Reason,
		}
		out = append(out, whitelistRecord(record, handoverExportSchema))
		if len(out) > consoleExportMaxRows {
			return nil, consoleError(codes.ResourceExhausted, "EXPORT_TOO_LARGE", "导出行数超过上限", nil)
		}
	}
	return out, rows.Err()
}

// commandExportRecords 读取命令证据导出记录。
func (w *ConsoleWorker) commandExportRecords(ctx context.Context,
	filters evidenceExportFilters, from, to time.Time) ([]map[string]any, error) {
	args := []any{w.siteID, from, to}
	where := "sa.site_id=$1 AND sa.sent_at >= $2 AND sa.sent_at <= $3"
	if filters.TaskID != "" {
		args = append(args, filters.TaskID)
		where += " AND sa.task_id=$" + itoa(len(args))
	}
	if filters.DeviceID != "" {
		args = append(args, filters.DeviceID)
		where += " AND sa.device_id=$" + itoa(len(args))
	}
	rows, err := w.store.db.Query(ctx,
		`SELECT sa.attempt_id, sa.command_id, COALESCE(sa.task_id,''), COALESCE(sa.step_id,''),
		        sa.device_id, sa.attempt_no, sa.disposition, sa.session_generation,
		        sa.protocol_ref, sa.sent_at,
		        (SELECT max(ce.observed_at) FROM rcs_core.control_events ce
		         WHERE ce.site_id=sa.site_id AND ce.device_id=sa.device_id
		           AND ce.evidence->>'commandId' = sa.command_id) AS last_evidence_at
		 FROM rcs_core.send_attempts sa WHERE `+where+`
		 ORDER BY sa.sent_at DESC, sa.attempt_id DESC LIMIT $`+itoa(len(args)+1),
		append(args, consoleExportMaxRows+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var row commandRow
		if err := rows.Scan(&row.AttemptID, &row.CommandID, &row.TaskID, &row.StepID,
			&row.DeviceID, &row.AttemptNo, &row.Disposition, &row.SessionGen,
			&row.ProtocolRef, &row.SentAt, &row.LastEvidenceAt); err != nil {
			return nil, err
		}
		view := commandEvidence(&row)
		record := map[string]any{
			"commandId": view.GetCommandId(), "taskId": view.GetTaskId(),
			"stepId": view.GetStepId(), "deviceId": view.GetDeviceId(),
			"attemptNo": view.GetAttemptNo(), "state": view.GetState(),
			"sessionGeneration": strconv.FormatUint(view.GetSessionGeneration(), 10),
			"orderId":           view.GetOrderId(), "orderUpdateId": view.GetOrderUpdateId(),
			"actionId": view.GetActionId(),
			"sentAt":   view.GetSentAt().AsTime().UTC().Format(time.RFC3339),
		}
		if view.GetLastEvidenceAt() != nil {
			record["lastEvidenceAt"] = view.GetLastEvidenceAt().AsTime().UTC().Format(time.RFC3339)
		}
		out = append(out, whitelistRecord(record, commandExportSchema))
		if len(out) > consoleExportMaxRows {
			return nil, consoleError(codes.ResourceExhausted, "EXPORT_TOO_LARGE", "导出行数超过上限", nil)
		}
	}
	return out, rows.Err()
}

// callbackExportRecords 读取回传事件导出记录（负载按同一脱敏函数处理）。
func (w *ConsoleWorker) callbackExportRecords(ctx context.Context,
	filters evidenceExportFilters, from, to time.Time) ([]map[string]any, error) {
	args := []any{w.siteID, from, to}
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
	rows, err := w.store.db.Query(ctx,
		`SELECT COALESCE(event_key,''), destination_id, payload, payload::text, status,
		        delivery_attempt, manual_resend_count, last_http_status,
		        COALESCE(last_error_code,''), lease_expires_at, COALESCE(task_id,''),
		        projection_version, COALESCE(worker_id,''), retry_at, created_at
		 FROM rcs_core.outbox WHERE `+where+`
		 ORDER BY created_at DESC, COALESCE(event_key,'') DESC LIMIT $`+itoa(len(args)+1),
		append(args, consoleExportMaxRows+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var ev outboxEvent
		if err := rows.Scan(&ev.EventKey, &ev.DestinationID, &ev.Payload, &ev.PayloadText,
			&ev.Status, &ev.DeliveryAttempt, &ev.ManualResendCount, &ev.LastHTTPStatus,
			&ev.LastErrorCode, &ev.LeaseExpiresAt, &ev.TaskID, &ev.ProjectionVersion,
			&ev.ClaimedBy, &ev.RetryAt, &ev.CreatedAt); err != nil {
			return nil, err
		}
		payloadText, _ := sanitizePayload(ev.Payload)
		var payload any
		_ = json.Unmarshal([]byte(payloadText), &payload)
		meta := parseCallbackEvent(&ev)
		var lastHTTPStatus any
		if v := optionalUint32(ev.LastHTTPStatus); v != nil {
			lastHTTPStatus = *v
		}
		record := map[string]any{
			"eventId": ev.EventKey, "destinationId": ev.DestinationID, "taskId": meta.TaskID,
			"externalTaskId": meta.ExternalTaskID, "eventType": meta.EventType,
			"status": outboxStatusName(ev.Status), "deliveryAttempt": ev.DeliveryAttempt,
			"manualResendCount": ev.ManualResendCount,
			"lastHttpStatus":    lastHTTPStatus,
			"lastErrorCode":     ev.LastErrorCode,
			"occurredAt":        meta.OccurredAt.UTC().Format(time.RFC3339),
			"payloadDigest":     payloadDigest(ev.PayloadText),
			"payload":           payload,
		}
		out = append(out, whitelistRecord(record, callbackExportSchema))
		if len(out) > consoleExportMaxRows {
			return nil, consoleError(codes.ResourceExhausted, "EXPORT_TOO_LARGE", "导出行数超过上限", nil)
		}
	}
	return out, rows.Err()
}

// encodeExportJSONL 编码 JSONL（每行一个脱敏对象）。
func encodeExportJSONL(records []map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, record := range records {
		if err := enc.Encode(record); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// exportCSVHeaders 返回各类型固定表头。
func exportCSVHeaders(kind string) []string {
	switch kind {
	case "HANDOVER":
		return []string{"handoverId", "taskId", "stepId", "loadId", "fromPointId", "toPointId",
			"outcome", "occurredAt", "confirmedLoadPointId", "carrierNosMasked", "reason"}
	case "COMMAND":
		return []string{"commandId", "taskId", "stepId", "deviceId", "attemptNo", "state",
			"sessionGeneration", "orderId", "orderUpdateId", "actionId", "sentAt", "lastEvidenceAt"}
	default:
		return []string{"eventId", "destinationId", "taskId", "externalTaskId", "eventType",
			"status", "deliveryAttempt", "manualResendCount", "lastHttpStatus", "lastErrorCode",
			"occurredAt", "payloadDigest"}
	}
}

// encodeExportCSV 编码固定表头 CSV（UTF-8）。
func encodeExportCSV(kind string, records []map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)
	headers := exportCSVHeaders(kind)
	if err := writer.Write(headers); err != nil {
		return nil, err
	}
	for _, record := range records {
		line := make([]string, len(headers))
		for i, key := range headers {
			line[i] = csvValue(record[key])
		}
		if err := writer.Write(line); err != nil {
			return nil, err
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// csvValue 把任意值转为单元格文本。
func csvValue(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case uint32:
		return strconv.FormatUint(uint64(v), 10)
	case *uint32:
		if v == nil {
			return ""
		}
		return strconv.FormatUint(uint64(*v), 10)
	case int32:
		return strconv.FormatInt(int64(v), 10)
	case int:
		return strconv.Itoa(v)
	default:
		raw, _ := json.Marshal(v)
		return string(raw)
	}
}

// ---------- 派发复核 ----------

// processNextReevaluation 取出一个 PENDING 复核并执行只读检查。
func (w *ConsoleWorker) processNextReevaluation(ctx context.Context) (bool, error) {
	tx, err := w.store.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id string
	var expiresAt *time.Time
	err = tx.QueryRow(ctx,
		`SELECT reevaluation_id, expires_at FROM rcs_core.dispatch_reevaluations
		 WHERE site_id=$1 AND state='PENDING'
		 ORDER BY requested_at LIMIT 1 FOR UPDATE SKIP LOCKED`, w.siteID).
		Scan(&id, &expiresAt)
	if err == store.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if expiresAt != nil && expiresAt.Before(time.Now().UTC()) {
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.dispatch_reevaluations
			 SET state='EXPIRED', decided_at=now() WHERE site_id=$1 AND reevaluation_id=$2`,
			w.siteID, id); err != nil {
			return false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		w.store.audit(ctx, w.siteID, "", "rcs-core", "dispatch.reevaluate.decided",
			"reevaluation:"+id, auditResultOK, map[string]any{"state": "EXPIRED"})
		return true, nil
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.dispatch_reevaluations
		 SET state='RUNNING', started_at=now() WHERE site_id=$1 AND reevaluation_id=$2`,
		w.siteID, id); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	if err := w.decideReevaluation(ctx, id); err != nil {
		w.logger.Warn("dispatch reevaluation failed", "reevaluationId", id, "error", err)
		_, _ = w.store.db.Exec(ctx,
			`UPDATE rcs_core.dispatch_reevaluations
			 SET state='FAILED', failure_reason=$2, decided_at=now()
			 WHERE site_id=$1 AND reevaluation_id=$3`, w.siteID, err.Error(), id)
		w.store.audit(ctx, w.siteID, "", "rcs-core", "dispatch.reevaluate.decided", "reevaluation:"+id,
			"error:INTERNAL_ERROR", map[string]any{"failureReason": err.Error()})
	}
	return true, nil
}

// decideReevaluation 只读复核六项门禁并写决策与审计。
func (w *ConsoleWorker) decideReevaluation(ctx context.Context, id string) error {
	row, err := w.store.getReevaluation(ctx, w.siteID, id, consoleReevaluationKeep)
	if err != nil {
		return err
	}
	started := time.Now().UTC()
	checks := []*gateCheckRecord{
		w.checkEpochLease(ctx, row),
		w.checkTaskState(ctx, row),
		w.checkDeviceState(ctx, row),
		w.checkResourceEvidence(ctx, row),
		w.checkResourceOwnership(ctx, row),
		w.checkCommandResult(ctx, row),
		w.checkHandoverEvidence(ctx, row),
		w.checkHandoverSequence(ctx, row),
	}
	state, gateCode, gateDetail := decideGate(checks)
	var nextEligible *time.Time
	if state == "STILL_BLOCKED" {
		t := time.Now().UTC().Add(consoleReevaluationCooling)
		nextEligible = &t
	}
	if _, err := w.store.db.Exec(ctx,
		`UPDATE rcs_core.dispatch_reevaluations
		 SET state=$2, gate_code=$3, gate_detail=$4, checks=$5, decided_at=now(),
		     next_eligible_at=$6, failure_reason=''
		 WHERE site_id=$1 AND reevaluation_id=$7`,
		w.siteID, state, gateCode, gateDetail, marshalChecks(checks), nextEligible, id); err != nil {
		return err
	}
	detail := map[string]any{
		"state": state, "gateCode": gateCode, "gateDetail": gateDetail, "decidedBy": "core",
		"elapsedMs": time.Since(started).Milliseconds(), "checks": checks,
	}
	w.store.audit(ctx, w.siteID, "", "rcs-core", "dispatch.reevaluate.decided", "reevaluation:"+id,
		auditResultOK, detail)
	return nil
}

// decideGate 按检查顺序取第一个失败项作为门禁码：终态/版本/代次变化为 REJECTED。
func decideGate(checks []*gateCheckRecord) (state, code, detail string) {
	for _, check := range checks {
		if check.Result == "PASS" {
			continue
		}
		if code == "" {
			code, detail = check.Code, check.Detail
		}
	}
	for _, check := range checks {
		if check.Result == "PASS" {
			continue
		}
		switch check.Code {
		case "STALE_EPOCH", "NOT_PRODUCER", "SITE_NOT_READY",
			"TASK_STATE_CONFLICT", "TASK_VERSION_CONFLICT":
			return "REJECTED", code, detail
		}
	}
	for _, check := range checks {
		if check.Result != "PASS" {
			return "STILL_BLOCKED", code, detail
		}
	}
	return "SATISFIED", "", ""
}

// gateCheck 构造复核项。
func gateCheck(name, result, code, detail string, evidenceAt time.Time) *gateCheckRecord {
	record := &gateCheckRecord{Check: name, Result: result, Code: code, Detail: detail}
	if !evidenceAt.IsZero() {
		t := evidenceAt.UTC()
		record.EvidenceAt = &t
	}
	return record
}

// checkEpochLease 校验站点代次、生产租约与生产模式（D18 门禁）。
func (w *ConsoleWorker) checkEpochLease(ctx context.Context, row *reevaluationRow) *gateCheckRecord {
	now := time.Now().UTC()
	if w.store.ha == nil || !w.store.ha.Enabled() {
		return gateCheck("EPOCH_LEASE", "PASS", "", "HA 未启用", now)
	}
	current, _, err := w.store.CurrentSiteEpoch(ctx, w.siteID)
	if err != nil {
		return gateCheck("EPOCH_LEASE", "FAIL", "SITE_NOT_READY", "读取站点代次失败", now)
	}
	if int64(current) != row.SiteEpoch {
		return gateCheck("EPOCH_LEASE", "FAIL", "STALE_EPOCH",
			fmt.Sprintf("申请代次 %d 与当前代次 %d 不一致", row.SiteEpoch, current), now)
	}
	lease, found, err := w.store.GetProductionLease(ctx, w.siteID)
	if err != nil {
		return gateCheck("EPOCH_LEASE", "FAIL", "SITE_NOT_READY", "读取生产租约失败", now)
	}
	if !found || !lease.Active(now) || lease.BootID != w.store.ha.BootID() {
		return gateCheck("EPOCH_LEASE", "FAIL", "NOT_PRODUCER", "本节点未持有生产租约", now)
	}
	if err := w.store.ha.Authorize(ctx, ha.OpConsoleReevaluate, "rcs-core"); err != nil {
		return gateCheck("EPOCH_LEASE", "FAIL", "SITE_NOT_READY", err.Error(), now)
	}
	return gateCheck("EPOCH_LEASE", "PASS", "", "", now)
}

// checkTaskState 校验任务非终态、版本一致（不同则 REJECTED）。
func (w *ConsoleWorker) checkTaskState(ctx context.Context, row *reevaluationRow) *gateCheckRecord {
	task, err := w.store.loadTaskState(ctx, w.store.db, w.siteID, row.TargetID)
	if err != nil {
		return gateCheck("TASK_STATE", "UNKNOWN", "TASK_STATE_CONFLICT", "读取任务失败", time.Now())
	}
	if task == nil {
		return gateCheck("TASK_STATE", "FAIL", "TASK_STATE_CONFLICT", "任务不存在", time.Now())
	}
	if terminalTaskState(task.State) {
		return gateCheck("TASK_STATE", "FAIL", "TASK_STATE_CONFLICT", "任务已终态或取消中", task.UpdatedAt)
	}
	if row.ExpectedTaskVersion != nil && *row.ExpectedTaskVersion != task.Version {
		return gateCheck("TASK_STATE", "FAIL", "TASK_VERSION_CONFLICT",
			fmt.Sprintf("任务版本 %d 已变化", task.Version), task.UpdatedAt)
	}
	return gateCheck("TASK_STATE", "PASS", "", "", task.UpdatedAt)
}

// checkDeviceState 校验任务车辆的会话与最新可信样本（30s 新鲜度）。
func (w *ConsoleWorker) checkDeviceState(ctx context.Context, row *reevaluationRow) *gateCheckRecord {
	deviceID := w.store.taskVehicle(ctx, w.siteID, row.TargetID)
	if deviceID == "" {
		return gateCheck("DEVICE_STATE", "UNKNOWN", "DEVICE_SESSION_UNKNOWN", "任务尚无分配车辆", time.Now())
	}
	var sessionGen int64
	err := w.store.db.QueryRow(ctx,
		`SELECT session_generation FROM rcs_core.device_sessions
		 WHERE site_id=$1 AND device_id=$2`, w.siteID, deviceID).Scan(&sessionGen)
	if err == store.ErrNoRows {
		return gateCheck("DEVICE_STATE", "FAIL", "DEVICE_SESSION_UNKNOWN", "车辆无当前会话", time.Now())
	}
	if err != nil {
		return gateCheck("DEVICE_STATE", "UNKNOWN", "DEVICE_STATE_STALE", "读取会话失败", time.Now())
	}
	var updatedAt time.Time
	err = w.store.db.QueryRow(ctx,
		`SELECT updated_at FROM rcs_core.device_states
		 WHERE site_id=$1 AND device_id=$2 AND session_generation=$3`,
		w.siteID, deviceID, sessionGen).Scan(&updatedAt)
	if err == store.ErrNoRows {
		return gateCheck("DEVICE_STATE", "UNKNOWN", "DEVICE_STATE_STALE", "车辆无可信快照", time.Now())
	}
	if err != nil {
		return gateCheck("DEVICE_STATE", "UNKNOWN", "DEVICE_STATE_STALE", "读取快照失败", time.Now())
	}
	if time.Since(updatedAt) > 30*time.Second {
		return gateCheck("DEVICE_STATE", "FAIL", "DEVICE_STATE_STALE",
			fmt.Sprintf("最新样本已 %d s，超过 30 s", int(time.Since(updatedAt).Seconds())), updatedAt)
	}
	return gateCheck("DEVICE_STATE", "PASS", "", "", updatedAt)
}

// taskVehicle 返回任务当前车辆（车辆分配优先，回退任务 WMS 车辆字段）。
func (s *Store) taskVehicle(ctx context.Context, siteID, taskID string) string {
	var vehicleID string
	if err := s.db.QueryRow(ctx,
		`SELECT vehicle_id FROM rcs_core.vehicles
		 WHERE site_id=$1 AND assigned_task_id=$2 LIMIT 1`, siteID, taskID).Scan(&vehicleID); err == nil {
		return vehicleID
	}
	var wmsVehicle string
	if err := s.db.QueryRow(ctx,
		`SELECT COALESCE(wms_vehicle_id,'') FROM rcs_core.tasks
		 WHERE site_id=$1 AND task_id=$2`, siteID, taskID).Scan(&wmsVehicle); err == nil {
		return wmsVehicle
	}
	return ""
}

// checkResourceEvidence 校验相关资源无未解释的 UNKNOWN 占用。
func (w *ConsoleWorker) checkResourceEvidence(ctx context.Context, row *reevaluationRow) *gateCheckRecord {
	var resourceID string
	err := w.store.db.QueryRow(ctx,
		`SELECT physical_resource_id FROM rcs_core.device_occupancy
		 WHERE site_id=$1 AND occupancy='unknown'
		   AND physical_resource_id IN (
		       SELECT physical_resource_id FROM rcs_core.resource_reservations
		       WHERE site_id=$1 AND task_id=$2)
		 LIMIT 1`, w.siteID, row.TargetID).Scan(&resourceID)
	if err == nil {
		return gateCheck("RESOURCE_EVIDENCE", "FAIL", "RESOURCE_OCCUPANCY_UNKNOWN",
			"资源 "+resourceID+" 存在未知占用", time.Now())
	}
	if err != store.ErrNoRows {
		return gateCheck("RESOURCE_EVIDENCE", "UNKNOWN", "RESOURCE_OCCUPANCY_UNKNOWN",
			"读取实占证据失败", time.Now())
	}
	err = w.store.db.QueryRow(ctx,
		`SELECT physical_resource_id FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2 AND state='UNKNOWN' LIMIT 1`,
		w.siteID, row.TargetID).Scan(&resourceID)
	if err == nil {
		return gateCheck("RESOURCE_EVIDENCE", "FAIL", "RESOURCE_OCCUPANCY_UNKNOWN",
			"资源 "+resourceID+" 存在未知预约", time.Now())
	}
	if err != store.ErrNoRows {
		return gateCheck("RESOURCE_EVIDENCE", "UNKNOWN", "RESOURCE_OCCUPANCY_UNKNOWN",
			"读取预约证据失败", time.Now())
	}
	return gateCheck("RESOURCE_EVIDENCE", "PASS", "", "", time.Now())
}

// checkResourceOwnership 校验任务活跃资源预约的合法持有者：预约必须归属本任务，
// 且车辆与任务当前车辆一致；证据缺失时返回 UNKNOWN（最终 STILL_BLOCKED）。
func (w *ConsoleWorker) checkResourceOwnership(ctx context.Context, row *reevaluationRow) *gateCheckRecord {
	rows, err := w.store.db.Query(ctx,
		`SELECT physical_resource_id, COALESCE(vehicle_id,''), state
		 FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND task_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED') AND released_at IS NULL
		 ORDER BY physical_resource_id`, w.siteID, row.TargetID)
	if err != nil {
		return gateCheck("RESOURCE_OWNERSHIP", "UNKNOWN", "RESOURCE_OWNER_UNKNOWN",
			"读取资源预约失败", time.Now())
	}
	defer rows.Close()
	taskVehicle := w.store.taskVehicle(ctx, w.siteID, row.TargetID)
	found := false
	for rows.Next() {
		found = true
		var resourceID, vehicleID, state string
		if err := rows.Scan(&resourceID, &vehicleID, &state); err != nil {
			return gateCheck("RESOURCE_OWNERSHIP", "UNKNOWN", "RESOURCE_OWNER_UNKNOWN",
				"解析资源预约失败", time.Now())
		}
		if vehicleID == "" || taskVehicle == "" {
			return gateCheck("RESOURCE_OWNERSHIP", "UNKNOWN", "RESOURCE_OWNER_UNKNOWN",
				"资源 "+resourceID+" 缺少持有车辆证据", time.Now())
		}
		if vehicleID != taskVehicle {
			return gateCheck("RESOURCE_OWNERSHIP", "FAIL", "RESOURCE_OWNER_MISMATCH",
				"资源 "+resourceID+" 由 "+vehicleID+" 持有，任务车辆为 "+taskVehicle, time.Now())
		}
		var occupancyDevice, occupancy string
		err := w.store.db.QueryRow(ctx,
			`SELECT device_id, occupancy FROM rcs_core.device_occupancy
			 WHERE site_id=$1 AND physical_resource_id=$2`,
			w.siteID, resourceID).Scan(&occupancyDevice, &occupancy)
		if err == nil && occupancy == "occupied" && occupancyDevice != vehicleID {
			return gateCheck("RESOURCE_OWNERSHIP", "FAIL", "RESOURCE_OWNER_MISMATCH",
				"资源 "+resourceID+" 实占车辆 "+occupancyDevice+" 与预约车辆不一致", time.Now())
		}
		if err != nil && err != store.ErrNoRows {
			return gateCheck("RESOURCE_OWNERSHIP", "UNKNOWN", "RESOURCE_OWNER_UNKNOWN",
				"读取资源实占失败", time.Now())
		}
	}
	if err := rows.Err(); err != nil {
		return gateCheck("RESOURCE_OWNERSHIP", "UNKNOWN", "RESOURCE_OWNER_UNKNOWN",
			"读取资源预约失败", time.Now())
	}
	if !found {
		return gateCheck("RESOURCE_OWNERSHIP", "UNKNOWN", "RESOURCE_OWNER_MISSING",
			"无本任务资源持有证据", time.Now())
	}
	return gateCheck("RESOURCE_OWNERSHIP", "PASS", "", "", time.Now())
}

// checkHandoverSequence 校验前序交接已确认：按步骤取最新交接，除当前最后
// 一个步骤外必须为 CONFIRMED；无交接记录按证据缺失处理。
func (w *ConsoleWorker) checkHandoverSequence(ctx context.Context, row *reevaluationRow) *gateCheckRecord {
	rows, err := w.store.db.Query(ctx,
		`SELECT COALESCE(NULLIF(step_id,''), handover_id), outcome, occurred_at
		 FROM rcs_core.handovers
		 WHERE site_id=$1 AND task_id=$2
		 ORDER BY occurred_at, handover_id`, w.siteID, row.TargetID)
	if err != nil {
		return gateCheck("HANDOVER_SEQUENCE", "UNKNOWN", "HANDOVER_PRIOR_MISSING",
			"读取交接记录失败", time.Now())
	}
	defer rows.Close()
	type stepHandover struct {
		outcome    int32
		occurredAt time.Time
	}
	latest := make(map[string]stepHandover)
	var lastStep string
	for rows.Next() {
		var step string
		var outcome int32
		var occurredAt time.Time
		if err := rows.Scan(&step, &outcome, &occurredAt); err != nil {
			return gateCheck("HANDOVER_SEQUENCE", "UNKNOWN", "HANDOVER_PRIOR_MISSING",
				"解析交接记录失败", time.Now())
		}
		latest[step] = stepHandover{outcome: outcome, occurredAt: occurredAt}
		lastStep = step
	}
	if err := rows.Err(); err != nil {
		return gateCheck("HANDOVER_SEQUENCE", "UNKNOWN", "HANDOVER_PRIOR_MISSING",
			"读取交接记录失败", time.Now())
	}
	if len(latest) == 0 {
		return gateCheck("HANDOVER_SEQUENCE", "UNKNOWN", "HANDOVER_PRIOR_MISSING",
			"无可核验的前序交接记录", time.Now())
	}
	for step, handover := range latest {
		if step == lastStep {
			continue
		}
		if handover.outcome != 1 {
			return gateCheck("HANDOVER_SEQUENCE", "FAIL", "HANDOVER_PRIOR_UNCONFIRMED",
				"前序步骤 "+step+" 交接未确认（"+handoverOutcomeName(handover.outcome)+"）",
				handover.occurredAt)
		}
	}
	return gateCheck("HANDOVER_SEQUENCE", "PASS", "", "", time.Now())
}

// checkCommandResult 校验任务无 RESULT_UNKNOWN 的在途命令。
func (w *ConsoleWorker) checkCommandResult(ctx context.Context, row *reevaluationRow) *gateCheckRecord {
	var commandID string
	err := w.store.db.QueryRow(ctx,
		`SELECT command_id FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND task_id=$2
		   AND (disposition='unknown'
		        OR (disposition IN ('committed','attempted') AND sent_at < now() - interval '30 seconds'))
		 ORDER BY sent_at DESC LIMIT 1`,
		w.siteID, row.TargetID).Scan(&commandID)
	if err == nil {
		return gateCheck("COMMAND_RESULT", "FAIL", "COMMAND_RESULT_UNKNOWN",
			"命令 "+commandID+" 结果未知，需查询或对账", time.Now())
	}
	if err != store.ErrNoRows {
		return gateCheck("COMMAND_RESULT", "UNKNOWN", "COMMAND_RESULT_UNKNOWN",
			"读取命令证据失败", time.Now())
	}
	return gateCheck("COMMAND_RESULT", "PASS", "", "", time.Now())
}

// checkHandoverEvidence 校验无未决交接（NEEDS_RECONCILIATION）。
func (w *ConsoleWorker) checkHandoverEvidence(ctx context.Context, row *reevaluationRow) *gateCheckRecord {
	var handoverID string
	var occurredAt time.Time
	err := w.store.db.QueryRow(ctx,
		`SELECT handover_id, occurred_at FROM rcs_core.handovers
		 WHERE site_id=$1 AND task_id=$2 AND outcome=3
		 ORDER BY occurred_at DESC LIMIT 1`, w.siteID, row.TargetID).
		Scan(&handoverID, &occurredAt)
	if err == nil {
		return gateCheck("HANDOVER_EVIDENCE", "FAIL", "HANDOVER_NEEDS_RECONCILIATION",
			"交接 "+handoverID+" 未对账", occurredAt)
	}
	if err != store.ErrNoRows {
		return gateCheck("HANDOVER_EVIDENCE", "UNKNOWN", "HANDOVER_NEEDS_RECONCILIATION",
			"读取交接证据失败", time.Now())
	}
	return gateCheck("HANDOVER_EVIDENCE", "PASS", "", "", time.Now())
}

// ---------- 清理 ----------

// cleanup 过期制品与台账：制品 24h、状态 7 天、幂等台账 30 天、令牌 24h。
func (w *ConsoleWorker) cleanup(ctx context.Context) error {
	// N04 超时兜底（§4.3）：超过冻结窗口的 FORCED/PENDING 工单只解除冻结并落审计，
	// 不代操作者确认；写在令牌清理之前，避免依赖令牌行仍存在。
	if _, err := w.store.MarkFreezeExpired(ctx, w.siteID, freezeAuditPrincipalPrefix+w.siteID); err != nil {
		return err
	}
	if _, err := w.store.db.Exec(ctx,
		`UPDATE rcs_core.evidence_exports SET state='EXPIRED', artifact=NULL
		 WHERE site_id=$1 AND state IN ('READY','FAILED') AND expires_at < now()`, w.siteID); err != nil {
		return err
	}
	if _, err := w.store.db.Exec(ctx,
		`DELETE FROM rcs_core.evidence_exports
		 WHERE site_id=$1 AND state='EXPIRED' AND created_at < now() - interval '7 days'`, w.siteID); err != nil {
		return err
	}
	if _, err := w.store.db.Exec(ctx,
		`DELETE FROM rcs_core.console_operations
		 WHERE site_id=$1 AND created_at < now() - interval '30 days'`, w.siteID); err != nil {
		return err
	}
	if _, err := w.store.db.Exec(ctx,
		`DELETE FROM rcs_core.console_confirmation_tokens
		 WHERE site_id=$1 AND expires_at < now() - interval '24 hours'`, w.siteID); err != nil {
		return err
	}
	_, err := w.store.db.Exec(ctx,
		`DELETE FROM rcs_core.dispatch_reevaluations
		 WHERE site_id=$1 AND requested_at < now() - interval '30 days'
		   AND state NOT IN ('PENDING','RUNNING')`, w.siteID)
	return err
}

// ---------- 小工具 ----------

// hexString 十六进制编码。
func hexString(data []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, len(data)*2)
	for i, b := range data {
		out[i*2] = digits[b>>4]
		out[i*2+1] = digits[b&0x0f]
	}
	return string(out)
}
