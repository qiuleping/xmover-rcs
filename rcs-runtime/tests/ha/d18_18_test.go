package hatest

// D18-18（A15）Outbox 租约过期后旧令牌确认：旧令牌 LEASE_EXPIRED，新租约成功，
// 事件只投递一次。判定证据：租约记录、投递结果与 delivery_attempt（20 §8.2、§8.4）。

import (
	"context"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestD18_18OutboxStaleLeaseConfirm 验证旧租约无法确认、新租约续投且结果幂等。
func TestD18_18OutboxStaleLeaseConfirm(t *testing.T) {
	h := newHarness(t, "site-d18-18", "boot-a")
	h.activate(t)
	ctx := context.Background()
	ep := epoch(1)
	const eventKey = "evt-d18-18"

	// 前置：一条待投递的业务回传事件（SQL 夹具模拟接管前已提交的 Outbox）。
	payload, err := protojson.Marshal(&rcsv1.CallbackEvent{
		EventId: eventKey, SiteId: h.siteID, TaskId: "task-d18-18", TaskVersion: 1,
	})
	if err != nil {
		t.Fatalf("编码回传事件失败: %v", err)
	}
	h.exec(t,
		`INSERT INTO rcs_core.outbox (event_key, site_id, destination_id, payload, status, projection_version)
		 VALUES ($1,$2,$2,$3,'pending',1)`, eventKey, h.siteID, payload)

	// 注入：第一次领取成功后租约过期（模拟投递后确认前断链）。
	first, err := h.claimEvents(ctx, "claim-d18-18-1", "w-1", ep)
	if err != nil {
		t.Fatalf("首次领取失败: %v", err)
	}
	if len(first.GetEvents()) != 1 {
		t.Fatalf("首次领取应返回 1 条事件，实际 %d", len(first.GetEvents()))
	}
	token1 := first.GetEvents()[0].GetLeaseToken()
	if first.GetEvents()[0].GetDeliveryAttempt() != 1 {
		t.Fatalf("首次投递应记尝试 1，实际 %d", first.GetEvents()[0].GetDeliveryAttempt())
	}
	h.exec(t,
		`UPDATE rcs_core.outbox SET lease_expires_at = now() - interval '1 second'
		 WHERE event_key=$1`, eventKey)

	// 期望行为：旧令牌确认被拒 LEASE_EXPIRED，且不改变事件状态。
	_, err = h.deliver(ctx, "w-1", eventKey, token1,
		rcsv1.RecordDeliveryRequest_ACKNOWLEDGED, ep)
	requireErrContains(t, err, "LEASE_EXPIRED")
	if status := h.scalarString(t,
		`SELECT status FROM rcs_core.outbox WHERE event_key=$1`, eventKey); status != "claimed" {
		t.Fatalf("旧令牌确认不得改变状态，实际 %q", status)
	}

	// 新租约：过期事件可被重新领取，尝试号递增。
	second, err := h.claimEvents(ctx, "claim-d18-18-2", "w-2", ep)
	if err != nil {
		t.Fatalf("重新领取失败: %v", err)
	}
	if len(second.GetEvents()) != 1 {
		t.Fatalf("重新领取应返回 1 条事件，实际 %d", len(second.GetEvents()))
	}
	token2 := second.GetEvents()[0].GetLeaseToken()
	if token2 == token1 {
		t.Fatal("重新领取应换发新租约令牌")
	}
	if second.GetEvents()[0].GetDeliveryAttempt() != 2 {
		t.Fatalf("重新领取应记尝试 2，实际 %d", second.GetEvents()[0].GetDeliveryAttempt())
	}
	// 非当前工作者持新令牌确认同样被拒（租约绑定工作者）。
	_, err = h.deliver(ctx, "w-1", eventKey, token2,
		rcsv1.RecordDeliveryRequest_ACKNOWLEDGED, ep)
	requireErrContains(t, err, "LEASE_EXPIRED")

	// 新租约原工作者确认成功：事件只送达一次。
	reply, err := h.deliver(ctx, "w-2", eventKey, token2,
		rcsv1.RecordDeliveryRequest_ACKNOWLEDGED, ep)
	if err != nil {
		t.Fatalf("新租约确认失败: %v", err)
	}
	if reply.GetState() != rcsv1.RecordDeliveryReply_DELIVERED {
		t.Fatalf("确认结果应为 DELIVERED，实际 %s", reply.GetState())
	}
	if status := h.scalarString(t,
		`SELECT status FROM rcs_core.outbox WHERE event_key=$1`, eventKey); status != "delivered" {
		t.Fatalf("事件状态应为 delivered，实际 %q", status)
	}
	if lease := h.scalarString(t,
		`SELECT coalesce(lease_token,'') FROM rcs_core.outbox WHERE event_key=$1`, eventKey); lease != "" {
		t.Fatalf("送达后应清空租约令牌，实际 %q", lease)
	}
	if attempt := h.scalarInt(t,
		`SELECT delivery_attempt FROM rcs_core.outbox WHERE event_key=$1`, eventKey); attempt != 2 {
		t.Fatalf("投递尝试应为 2（首次过期 + 一次送达），实际 %d", attempt)
	}
	// 已送达重放返回稳定结果 DELIVERED，不产生第二次投递/业务效果。
	replay, err := h.deliver(ctx, "w-2", eventKey, token2,
		rcsv1.RecordDeliveryRequest_ACKNOWLEDGED, ep)
	if err != nil {
		t.Fatalf("已送达重复确认失败: %v", err)
	}
	if replay.GetState() != rcsv1.RecordDeliveryReply_DELIVERED {
		t.Fatalf("重复确认应稳定返回 DELIVERED，实际 %s", replay.GetState())
	}
	if attempt := h.scalarInt(t,
		`SELECT delivery_attempt FROM rcs_core.outbox WHERE event_key=$1`, eventKey); attempt != 2 {
		t.Fatalf("重复确认不得再递增尝试号，实际 %d", attempt)
	}
}
