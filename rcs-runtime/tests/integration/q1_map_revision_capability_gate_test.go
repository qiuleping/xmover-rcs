package integration

// Q1 地图版本能力门禁的**独立**验证（ACC-R02-03，不使用实现方单测的构造）。
//
// 口径（23P0 §0.6 / 23Q0 §11.6）：车型 profile 不支持地图版本证据时，带 revision 的
// 类型化订单必须在**发令许可之前**拒绝，处置 REJECTED_BEFORE_SEND 且业务码为
// MAP_REVISION_CAPABILITY_MISSING，零 MQTT 发布、零许可复核调用。
// 夹具：AGV-EP 走 2.0.0（未登记车型 → fallback profile，SupportsMapRevision=false）；
// 对照 AGV-21 走 2.1.0（SIM-01 档，LOAD_CONFIRM/TTL=0）同订单必须放行。

import (
	"context"
	"testing"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestQ1MapRevisionCapabilityGateRejectsUnsupportedVehicle 验证不支持车型被能力门禁拒绝。
func TestQ1MapRevisionCapabilityGateRejectsUnsupportedVehicle(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	permit := &fakePermit{}
	client := startVdaServerWithPermit(t, broker, "site-a",
		[]string{"AGV-EP:2.0.0", "AGV-21:2.1.0"}, permit, true)
	collectEP := vdaCollect(t, broker, "collect-revcap-ep", "rcs/sim/order/AGV-EP")
	collect21 := vdaCollect(t, broker, "collect-revcap-21", "rcs/sim/order/AGV-21")

	// 不支持车型：带 revision 的类型化订单必须被拒。
	orderEP := vgTypedOrder(t, "RK-REVCAP-EP")
	orderEP.MapRevision = "a1b2c3d4e5f60718"
	rep, err := client.SendCommand(ctx,
		gatewayOrderReq("site-a", "AGV-EP", "CMD-REVCAP-EP", orderEP))
	if err != nil {
		t.Fatalf("能力拒绝应返回拒绝回复而不是 RPC 错误: %v", err)
	}
	if got := rep.GetDisposition(); got != rcsv1.SendCommandReply_REJECTED_BEFORE_SEND {
		t.Errorf("不支持车型的带 revision 订单必须 REJECTED_BEFORE_SEND，实际 %v", got)
	}
	if code := rep.GetReason().GetCode(); code != "MAP_REVISION_CAPABILITY_MISSING" {
		t.Errorf("业务码应为 MAP_REVISION_CAPABILITY_MISSING，实际 %q", code)
	}
	permit.mu.Lock()
	calls := permit.calls
	permit.mu.Unlock()
	if calls != 0 {
		t.Errorf("能力门禁必须先于发令许可：许可复核被调用 %d 次，期望 0", calls)
	}
	time.Sleep(150 * time.Millisecond)
	if got := len(collectEP.messages()); got != 0 {
		t.Errorf("能力拒绝后必须零发布，实际 %d 条", got)
	}

	// 对照：SIM-01（2.1.0）同一订单放行，证明拒绝来自能力位而非订单夹具。
	order21 := vgTypedOrder(t, "RK-REVCAP-21")
	order21.MapRevision = "a1b2c3d4e5f60718"
	rep21, err := client.SendCommand(ctx,
		gatewayOrderReq("site-a", "AGV-21", "CMD-REVCAP-21", order21))
	if err != nil || rep21.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("SIM-01 支持版本证据应放行: rep=%+v err=%v", rep21, err)
	}
	waitFor(t, 5*time.Second, func() bool { return len(collect21.messages()) >= 1 })
}
