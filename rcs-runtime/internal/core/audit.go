package core

// D17 操作审计与运维查询：审计记录持久化（rcs_core.audit_log，受理/控制/发布/
// 交接/补偿/管理路由及越权拒绝均可按请求 ID 追查）；运维只读指标（回传积压、
// 业务健康）供 rcs-api 运维界面聚合（08契约 §1/§7，06部署恢复监控与验收 §3）。

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// auditResultOK 是审计结果成功码。
const auditResultOK = "ok"

// RecordAudit 持久化一条操作审计记录。写失败不影响业务（审计尽力而为，
// 返回错误由调用方决定是否阻断；本实现约定审计写失败仅记录日志）。
func (s *Store) RecordAudit(ctx context.Context, siteID string, rec *rcsv1.AuditRecord) error {
	if rec == nil || rec.GetAction() == "" || rec.GetObjectKey() == "" || rec.GetResult() == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 审计记录缺少必填项")
	}
	if rec.GetSiteId() == "" {
		rec.SiteId = siteID
	}
	detail := rec.GetDetail()
	if detail == "" {
		detail = "{}"
	}
	var detailJSON any
	if err := json.Unmarshal([]byte(detail), &detailJSON); err != nil {
		return status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 审计补充信息非法: %v", err)
	}
	_, err := s.db.Exec(ctx,
		`INSERT INTO rcs_core.audit_log
		 (site_id, request_id, principal_id, action, object_key, result, detail, occurred_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		siteID, rec.GetRequestId(), rec.GetPrincipalId(), rec.GetAction(),
		rec.GetObjectKey(), rec.GetResult(), detailJSON, time.Now().UTC())
	if err != nil {
		return err
	}
	rec.SiteId = siteID
	rec.OccurredAt = timestamppb.Now()
	return nil
}

// recordAuditTx 在业务事务内写审计记录（Q04 关键审计可靠）：业务提交则审计必在，
// 审计写失败则业务整体回滚，消除"业务已变更而审计缺失"窗口。
// 受理、控制、发布激活等关键操作使用本入口；交接/补偿等辅助审计保持尽力而为。
func recordAuditTx(ctx context.Context, tx store.Tx, siteID string, rec *rcsv1.AuditRecord) error {
	if rec == nil || rec.GetAction() == "" || rec.GetObjectKey() == "" || rec.GetResult() == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 审计记录缺少必填项")
	}
	if rec.GetSiteId() == "" {
		rec.SiteId = siteID
	}
	detail := rec.GetDetail()
	if detail == "" {
		detail = "{}"
	}
	var detailJSON any
	if err := json.Unmarshal([]byte(detail), &detailJSON); err != nil {
		return status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 审计补充信息非法: %v", err)
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.audit_log
		 (site_id, request_id, principal_id, action, object_key, result, detail, occurred_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		siteID, rec.GetRequestId(), rec.GetPrincipalId(), rec.GetAction(),
		rec.GetObjectKey(), rec.GetResult(), detailJSON, time.Now().UTC())
	if err != nil {
		return err
	}
	rec.SiteId = siteID
	rec.OccurredAt = timestamppb.Now()
	return nil
}

// QueryAuditLog 按请求 ID/操作者/动作/结果过滤审计记录，以 audit_id 游标分页
// （运维"按 ID 审计"入口：越权调用可按请求 ID 精确追查）。
func (s *Store) QueryAuditLog(ctx context.Context, siteID string,
	req *rcsv1.QueryAuditLogRequest) (*rcsv1.AuditLogReply, error) {
	if req.GetPageSize() == 0 || req.GetPageSize() > 500 {
		req.PageSize = 100
	}
	// 游标：上一页最后一条 audit_id，配合分页大小向前翻页。
	var cursor int64
	if req.GetPageToken() != "" {
		var err error
		if cursor, err = strconv.ParseInt(req.GetPageToken(), 10, 64); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 分页游标非法: %v", err)
		}
	}
	args := []any{siteID}
	where := "site_id=$1"
	argn := 1
	addFilter := func(cond string, v any) {
		argn++
		args = append(args, v)
		where += " AND " + cond + "=$" + strconv.Itoa(argn)
	}
	if v := req.GetRequestId(); v != "" {
		addFilter("request_id", v)
	}
	if v := req.GetPrincipalId(); v != "" {
		addFilter("principal_id", v)
	}
	if v := req.GetAction(); v != "" {
		addFilter("action", v)
	}
	if v := req.GetResult(); v != "" {
		addFilter("result", v)
	}
	if cursor > 0 {
		argn++
		args = append(args, cursor)
		where += " AND audit_id < $" + strconv.Itoa(argn)
	}
	args = append(args, req.GetPageSize()+1)
	where += " ORDER BY audit_id DESC LIMIT $" + strconv.Itoa(argn+1)
	rows, err := s.db.Query(ctx,
		`SELECT audit_id, request_id, principal_id, action, object_key, result, detail, occurred_at
		 FROM rcs_core.audit_log WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reply := &rcsv1.AuditLogReply{}
	for rows.Next() {
		var (
			auditID              int64
			requestID, principal string
			action, objectKey    string
			result               string
			detailJSON           []byte
			occurredAt           time.Time
		)
		if err := rows.Scan(&auditID, &requestID, &principal, &action, &objectKey,
			&result, &detailJSON, &occurredAt); err != nil {
			return nil, err
		}
		// 多取一行判断是否还有后续页。
		if len(reply.Records) >= int(req.GetPageSize()) {
			reply.NextPageToken = strconv.FormatInt(auditID, 10)
			break
		}
		reply.Records = append(reply.Records, &rcsv1.AuditRecord{
			RequestId: requestID, PrincipalId: principal, Action: action,
			ObjectKey: objectKey, Result: result, SiteId: siteID,
			OccurredAt: timestamppb.New(occurredAt), Detail: string(detailJSON),
		})
	}
	return reply, rows.Err()
}

// GetOutboxBacklog 统计回传积压：按目的端未确认（pending/claimed 过期未确认）
// 与待修复（review）数量及最老未确认事件积压龄期（06监控 §3 回传积压口径）。
func (s *Store) GetOutboxBacklog(ctx context.Context, siteID string) (*rcsv1.OutboxBacklogReply, error) {
	reply := &rcsv1.OutboxBacklogReply{}
	rows, err := s.db.Query(ctx,
		`SELECT destination_id,
		        count(*) FILTER (WHERE status IN ('pending','claimed')) AS pending,
		        count(*) FILTER (WHERE status='review') AS review,
		        max(CASE WHEN status IN ('pending','claimed') THEN created_at END) AS oldest
		 FROM rcs_core.outbox
		 WHERE site_id=$1
		 GROUP BY destination_id
		 ORDER BY destination_id`, siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			destination string
			pending     int
			review      int
			oldest      *time.Time
		)
		if err := rows.Scan(&destination, &pending, &review, &oldest); err != nil {
			return nil, err
		}
		reply.TotalPending += uint32(pending)
		reply.TotalReview += uint32(review)
		var ageMs int64
		if oldest != nil {
			ageMs = time.Since(*oldest).Milliseconds()
			if ageMs > reply.OldestAgeMs {
				reply.OldestAgeMs = ageMs
			}
		}
		reply.Destinations = append(reply.Destinations, &rcsv1.DestinationBacklog{
			DestinationId: destination, Pending: uint32(pending), Review: uint32(review),
			OldestAgeMs: ageMs,
		})
	}
	return reply, rows.Err()
}

// GetBusinessHealth 汇总业务影响口径：非终态/等待/执行中/失败任务数、冻结资源数
// 与当前生效激活版本（运维界面"业务影响"与"监控链路"入口）。
func (s *Store) GetBusinessHealth(ctx context.Context, siteID string) (*rcsv1.BusinessHealthReply, error) {
	reply := &rcsv1.BusinessHealthReply{}
	// 任务按状态计数：终态（9/10/11）不计入活跃。
	if err := s.db.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE state NOT IN (9,10,11)) AS active,
		        count(*) FILTER (WHERE state IN (1,2,3)) AS waiting,
		        count(*) FILTER (WHERE state IN (4,5)) AS running,
		        count(*) FILTER (WHERE state=10) AS failed
		 FROM rcs_core.tasks WHERE site_id=$1`, siteID).
		Scan(&reply.ActiveTasks, &reply.WaitingTasks, &reply.RunningTasks, &reply.FailedTasks); err != nil {
		return nil, err
	}
	// 冻结/保护资源：state 为 frozen/protected/occupied/unknown 均视为业务受影响。
	if err := s.db.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.resource_authorizations
		 WHERE site_id=$1 AND state IN ('frozen','protected','occupied','unknown')`, siteID).
		Scan(&reply.FrozenResources); err != nil {
		return nil, err
	}
	// 当前生效激活版本（无激活时为空串）。
	activeID, _ := s.currentActivation(ctx, nil, siteID)
	reply.ActivationId = activeID
	if activeID != "" {
		reply.ActivationState = "active"
	}
	backlog, err := s.GetOutboxBacklog(ctx, siteID)
	if err != nil {
		return nil, err
	}
	reply.OutboxPending = backlog.GetTotalPending()
	return reply, nil
}
