package core

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// 回传参数：租约时长与重试上限（08服务间接口契约 §3）。
const (
	leaseDuration   = 30 * time.Second
	maxRetryAttempt = 5
)

// ClaimEvents 领取 Outbox 事件并原子分配租约（08契约 §3.2）。
// 可领取：待投递（pending）且到重试时机，或租约已过期的事件；
// 领取按 (site_id, destination_id, status, created_at) 保持状态顺序。
func (s *Store) ClaimEvents(ctx context.Context, siteID, claimID, workerID, destinationID string,
	limit uint32) (*rcsv1.ClaimEventsReply, error) {
	if limit == 0 || limit > 100 {
		limit = 20
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx,
		`SELECT event_key, payload, delivery_attempt
		 FROM rcs_core.outbox
		 WHERE site_id=$1 AND destination_id=$2 AND event_key IS NOT NULL
		   AND ((status='pending' AND (retry_at IS NULL OR retry_at < now()))
		      OR (status='claimed' AND lease_expires_at < now()))
		 ORDER BY created_at
		 LIMIT $3
		 FOR UPDATE SKIP LOCKED`,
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
		// 分配租约：绑定事件、到期时间并递增尝试号。
		leaseToken := newID()
		expiresAt := time.Now().UTC().Add(leaseDuration)
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.outbox
			 SET lease_token=$1, lease_expires_at=$2, delivery_attempt=delivery_attempt+1,
			   retry_at=NULL, status='claimed'
			 WHERE event_key=$3`,
			leaseToken, expiresAt, it.eventKey); err != nil {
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

// RecordDelivery 登记投递结果：核对租约后更新 Outbox（08契约 §3.4）。
// 旧租约或抢占后的确认无法改变已登记结果；超过重试上限转 NEEDS_REVIEW。
func (s *Store) RecordDelivery(ctx context.Context, siteID, workerID, eventID, leaseToken string,
	outcome rcsv1.RecordDeliveryRequest_Outcome, httpStatus uint32, reason string,
	retryAfterMs uint32) (*rcsv1.RecordDeliveryReply, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var storedToken string
	var statusText string
	var attempt int32
	if err := tx.QueryRow(ctx,
		`SELECT lease_token, status, delivery_attempt FROM rcs_core.outbox
		 WHERE event_key=$1 AND site_id=$2 FOR UPDATE`,
		eventID, siteID).Scan(&storedToken, &statusText, &attempt); err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "EVENT_NOT_FOUND")
	} else if err != nil {
		return nil, err
	}
	// 旧租约不能修改结果：凭据不匹配或事件已投递完成。
	if storedToken != leaseToken || statusText == "delivered" {
		if statusText == "delivered" {
			return &rcsv1.RecordDeliveryReply{
				State: rcsv1.RecordDeliveryReply_DELIVERED,
			}, nil
		}
		return nil, status.Error(codes.FailedPrecondition, "LEASE_EXPIRED: 租约失效或已被抢占")
	}

	var reply *rcsv1.RecordDeliveryReply
	switch outcome {
	case rcsv1.RecordDeliveryRequest_ACKNOWLEDGED:
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.outbox
			 SET status='delivered', lease_token=NULL, lease_expires_at=NULL, retry_at=NULL
			 WHERE event_key=$1`, eventID); err != nil {
			return nil, err
		}
		reply = &rcsv1.RecordDeliveryReply{State: rcsv1.RecordDeliveryReply_DELIVERED}

	case rcsv1.RecordDeliveryRequest_PERMANENT_FAILURE:
		// 转待处置：保留事件供对账与人工复核。
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.outbox SET status='review', lease_token=NULL, lease_expires_at=NULL
			 WHERE event_key=$1`, eventID); err != nil {
			return nil, err
		}
		reply = &rcsv1.RecordDeliveryReply{State: rcsv1.RecordDeliveryReply_NEEDS_REVIEW}

	case rcsv1.RecordDeliveryRequest_RETRYABLE_FAILURE:
		// 超过重试上限转待处置，否则按尝试次数退避后重新投递。
		if attempt >= maxRetryAttempt {
			if _, err := tx.Exec(ctx,
				`UPDATE rcs_core.outbox SET status='review', lease_token=NULL, lease_expires_at=NULL
				 WHERE event_key=$1`, eventID); err != nil {
				return nil, err
			}
			reply = &rcsv1.RecordDeliveryReply{State: rcsv1.RecordDeliveryReply_NEEDS_REVIEW}
		} else {
			backoff := time.Duration(attempt) * 2 * time.Second
			next := time.Now().UTC().Add(backoff)
			if _, err := tx.Exec(ctx,
				`UPDATE rcs_core.outbox
				 SET status='pending', lease_token=NULL, lease_expires_at=NULL, retry_at=$1
				 WHERE event_key=$2`, next, eventID); err != nil {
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
