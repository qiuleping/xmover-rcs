package core

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
	"rcs.local/runtime/internal/store"
)

// 回传参数：租约时长与重试上限（08服务间接口契约 §3）。
const (
	leaseDuration   = 30 * time.Second
	maxRetryAttempt = 5
)

// ClaimEvents 领取 Outbox 事件并原子分配租约（08契约 §3.2）。
// 可领取：待投递（pending）且到重试时机，或租约已过期的事件；同目的端同任务
// 按投影版本约束队首——前序未送达事件处于退避或租约中时，后续版本不出队
// （避免同任务状态回调乱序）。相同 claimId 在租约有效期内重放时返回已登记
// 租约，供领取响应丢失后查询恢复。
// D18：领取校验站点代次与投递门禁；WRITE_PAUSED 允许领取已提交事件，
// 保证接管前排队的业务结果继续幂等投递（06 §2）。
func (s *Store) ClaimEvents(ctx context.Context, siteID string, reqEpoch *uint64,
	claimID, workerID, destinationID string, limit uint32) (*rcsv1.ClaimEventsReply, error) {
	if limit == 0 || limit > 100 {
		limit = 20
	}
	var err error
	if ctx, err = s.checkRequest(ctx, siteID, reqEpoch, ha.OpOutboxClaim, workerID); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	// D18：写入事务内复核站点代次与生产租约。
	if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	if err := s.requireLeaseTx(ctx, tx, siteID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}

	defer func() { _ = tx.Rollback(ctx) }()

	// 同一 claimId 重放：租约仍有效时返回当前已分配租约，不重复领取、不递增尝试号。
	if claimID != "" {
		replay, err := replayClaim(ctx, tx, siteID, destinationID, claimID)
		if err != nil {
			return nil, err
		}
		if replay != nil {
			return replay, nil
		}
	}

	rows, err := tx.Query(ctx,
		`SELECT o.event_key, o.payload, o.delivery_attempt
		 FROM rcs_core.outbox o
		 WHERE o.site_id=$1 AND o.destination_id=$2 AND o.event_key IS NOT NULL
		   AND ((o.status='pending' AND (o.retry_at IS NULL OR o.retry_at < now()))
		      OR (o.status='claimed' AND o.lease_expires_at < now()))
		   AND NOT EXISTS (
		       SELECT 1 FROM rcs_core.outbox p
		       WHERE p.site_id=o.site_id AND p.destination_id=o.destination_id
		         AND p.task_id IS NOT NULL AND p.task_id = o.task_id
		         AND p.status IN ('pending','claimed')
		         AND (p.projection_version, p.event_id) < (o.projection_version, o.event_id)
		   )
		 ORDER BY o.created_at, o.event_id
		 LIMIT $3
		 FOR UPDATE OF o SKIP LOCKED`,
		siteID, destinationID, limit)
	if err != nil {
		return nil, err
	}
	// 先完整读取待领取事件并关闭结果集，再分配租约（同一事务连接不能同时执行）。
	type claimItem struct {
		eventKey string
		payload  []byte
		attempt  int32
	}
	var items []claimItem
	for rows.Next() {
		var it claimItem
		if err := rows.Scan(&it.eventKey, &it.payload, &it.attempt); err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	reply := &rcsv1.ClaimEventsReply{}
	for _, it := range items {
		// 分配租约：绑定事件、到期时间、领取请求与工作者，并递增尝试号。
		leaseToken := newID()
		expiresAt := time.Now().UTC().Add(leaseDuration)
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.outbox
			 SET lease_token=$1, lease_expires_at=$2, delivery_attempt=delivery_attempt+1,
			   retry_at=NULL, status='claimed', claim_id=$3, worker_id=$4
			 WHERE event_key=$5`,
			leaseToken, expiresAt, nullableString(claimID), nullableString(workerID),
			it.eventKey); err != nil {
			return nil, err
		}
		var ce rcsv1.CallbackEvent
		if err := protojson.Unmarshal(it.payload, &ce); err != nil {
			return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 事件负载不可解析 %s", it.eventKey)
		}
		reply.Events = append(reply.Events, &rcsv1.ClaimedEvent{
			Event:           &ce,
			DestinationId:   destinationID,
			LeaseToken:      leaseToken,
			LeaseExpiresAt:  timestamppb.New(expiresAt),
			DeliveryAttempt: uint32(it.attempt) + 1,
		})
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return reply, nil
}

// replayClaim 按 claimId 查询当前有效的已领取事件（领取响应丢失时重放恢复）。
// 无有效租约（含已到期/已确认）时返回 nil，由调用方走新领取流程。
func replayClaim(ctx context.Context, tx store.Tx, siteID, destinationID, claimID string) (*rcsv1.ClaimEventsReply, error) {
	rows, err := tx.Query(ctx,
		`SELECT event_key, payload, delivery_attempt, COALESCE(lease_token,''), lease_expires_at
		 FROM rcs_core.outbox
		 WHERE site_id=$1 AND destination_id=$2 AND claim_id=$3
		   AND status='claimed' AND lease_expires_at > now()
		 ORDER BY created_at, event_id`,
		siteID, destinationID, claimID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reply := &rcsv1.ClaimEventsReply{}
	for rows.Next() {
		var (
			eventKey  string
			payload   []byte
			attempt   int32
			token     string
			expiresAt time.Time
		)
		if err := rows.Scan(&eventKey, &payload, &attempt, &token, &expiresAt); err != nil {
			return nil, err
		}
		var ce rcsv1.CallbackEvent
		if err := protojson.Unmarshal(payload, &ce); err != nil {
			return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 事件负载不可解析 %s", eventKey)
		}
		reply.Events = append(reply.Events, &rcsv1.ClaimedEvent{
			Event:           &ce,
			DestinationId:   destinationID,
			LeaseToken:      token,
			LeaseExpiresAt:  timestamppb.New(expiresAt),
			DeliveryAttempt: uint32(attempt),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(reply.Events) == 0 {
		return nil, nil
	}
	return reply, nil
}

// RecordDelivery 登记投递结果：核对租约、工作者与到期时间后更新 Outbox（08契约 §3.4）。
// 已送达事件重放返回稳定结果 DELIVERED（确认响应丢失后可复用原凭据查询）；
// 过期未接管、被抢占（旧 token）、非当前工作者或不在租约中的确认被拒，无法改变
// 已登记结果；超过重试上限转 NEEDS_REVIEW。
// D18：确认校验站点代次与投递门禁；旧代次工作者或旧租约无法确认结果。
func (s *Store) RecordDelivery(ctx context.Context, siteID string, reqEpoch *uint64,
	workerID, eventID, leaseToken string,
	outcome rcsv1.RecordDeliveryRequest_Outcome, httpStatus uint32, reason string,
	retryAfterMs uint32) (*rcsv1.RecordDeliveryReply, error) {
	var err error
	if ctx, err = s.checkRequest(ctx, siteID, reqEpoch, ha.OpOutboxConfirm, workerID); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	// D18：写入事务内复核站点代次与生产租约。
	if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	if err := s.requireLeaseTx(ctx, tx, siteID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}

	defer func() { _ = tx.Rollback(ctx) }()

	// 可空字段用 COALESCE 扫描：已送达事件租约为 NULL，重复确认不得因扫描失败报 Unknown。
	var (
		storedToken    string
		statusText     string
		attempt        int32
		storedWorker   string
		leaseExpiresAt *time.Time
	)
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(lease_token,''), status, delivery_attempt,
		        COALESCE(worker_id,''), lease_expires_at
		 FROM rcs_core.outbox WHERE event_key=$1 AND site_id=$2 FOR UPDATE`,
		eventID, siteID).Scan(&storedToken, &statusText, &attempt, &storedWorker,
		&leaseExpiresAt); err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "EVENT_NOT_FOUND")
	} else if err != nil {
		return nil, err
	}
	// 已送达重放：同凭据重复确认返回稳定结果 DELIVERED（不再校验租约；失效凭据也只能查询已登记结果）。
	if statusText == "delivered" {
		return &rcsv1.RecordDeliveryReply{State: rcsv1.RecordDeliveryReply_DELIVERED}, nil
	}
	// 仅持有当前有效租约的原工作者可登记结果：非租约态、凭据不符、租约过期或
	// 已被其他工作者接管（旧 token）均拒绝。
	if statusText != "claimed" || storedToken == "" || storedToken != leaseToken {
		return nil, status.Error(codes.FailedPrecondition, "LEASE_EXPIRED: 租约失效或已被抢占")
	}
	if storedWorker != "" && storedWorker != workerID {
		return nil, status.Error(codes.FailedPrecondition, "LEASE_EXPIRED: 工作者与租约不匹配")
	}
	if leaseExpiresAt == nil || !leaseExpiresAt.After(time.Now()) {
		return nil, status.Error(codes.FailedPrecondition, "LEASE_EXPIRED: 租约已过期")
	}

	var reply *rcsv1.RecordDeliveryReply
	switch outcome {
	case rcsv1.RecordDeliveryRequest_ACKNOWLEDGED:
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.outbox
			 SET status='delivered', lease_token=NULL, lease_expires_at=NULL, retry_at=NULL,
			     last_http_status=NULLIF($2,0), last_error_code=NULLIF($3,'')
			 WHERE event_key=$1`, eventID, httpStatus, reason); err != nil {
			return nil, err
		}
		reply = &rcsv1.RecordDeliveryReply{State: rcsv1.RecordDeliveryReply_DELIVERED}

	case rcsv1.RecordDeliveryRequest_PERMANENT_FAILURE:
		// 转待处置：保留事件供对账与人工复核。
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.outbox
			 SET status='review', lease_token=NULL, lease_expires_at=NULL,
			     last_http_status=NULLIF($2,0), last_error_code=NULLIF($3,'')
			 WHERE event_key=$1`, eventID, httpStatus, reason); err != nil {
			return nil, err
		}
		reply = &rcsv1.RecordDeliveryReply{State: rcsv1.RecordDeliveryReply_NEEDS_REVIEW}

	case rcsv1.RecordDeliveryRequest_RETRYABLE_FAILURE:
		// 超过重试上限转待处置，否则按尝试次数退避后重新投递。
		if attempt >= maxRetryAttempt {
			if _, err := tx.Exec(ctx,
				`UPDATE rcs_core.outbox
				 SET status='review', lease_token=NULL, lease_expires_at=NULL,
				     last_http_status=NULLIF($2,0), last_error_code=NULLIF($3,'')
				 WHERE event_key=$1`, eventID, httpStatus, reason); err != nil {
				return nil, err
			}
			reply = &rcsv1.RecordDeliveryReply{State: rcsv1.RecordDeliveryReply_NEEDS_REVIEW}
		} else {
			backoff := time.Duration(attempt) * 2 * time.Second
			next := time.Now().UTC().Add(backoff)
			if _, err := tx.Exec(ctx,
				`UPDATE rcs_core.outbox
				 SET status='pending', lease_token=NULL, lease_expires_at=NULL, retry_at=$1,
				     last_http_status=NULLIF($2,0), last_error_code=NULLIF($3,'')
				 WHERE event_key=$4`, next, httpStatus, reason, eventID); err != nil {
				return nil, err
			}
			reply = &rcsv1.RecordDeliveryReply{
				State:         rcsv1.RecordDeliveryReply_RETRY_SCHEDULED,
				NextAttemptAt: timestamppb.New(next),
			}
		}

	default:
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 未知投递结果")
	}
	// 投递状态更新与确认同事务提交。
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return reply, nil
}
