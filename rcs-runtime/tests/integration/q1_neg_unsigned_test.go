package integration

// ACC-R02-04 负例（未签收能力/未登记设备与主题必须零发布、不推进状态）。
// 本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R02-04，04 机器人与设施接入 §2、08 契约 §4
// （REJECTED_BEFORE_SEND 表示适配器可证明本次零 MQTT 发布）。口径：
//   - 未登记设备不得被当成可下发设备（当前实现 NotFound/DEVICE_NOT_CONFIGURED），
//     且不得产生任何外发报文；
//   - 未登记主题（含跨版本主题）入站不得推进任何设备状态（fail-closed 不路由）；
//   - 车型 profile 未签收地图版本能力时，带 mapRevision 的类型化订单必须在下发前
//     拒绝并给出能力码 MAP_REVISION_CAPABILITY_MISSING，零发布；同一车型不带
//     revision 的订单仍可下发（证明门禁只针对“无法证明的能力”，不是一律拒绝）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r0204DeviceOrderID 返回设备快照中当前声明的订单号（无订单返回空串）。
func r0204DeviceOrderID(t *testing.T, client rcsv1.RobotAdapterClient, siteID, deviceID string) string {
	t.Helper()
	snap, err := client.GetDeviceState(context.Background(), &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx(siteID), DeviceId: deviceID,
	})
	if err != nil {
		t.Fatalf("读取设备 %s 状态失败: %v", deviceID, err)
	}
	for _, ref := range snap.GetActiveProtocolCommands() {
		if ref.GetOrderId() != "" {
			return ref.GetOrderId()
		}
	}
	return ""
}

// TestQ1ACCR0204UnsignedCapabilityZeroPublish 覆盖未登记设备、未登记主题入站与
// 未签收地图版本能力三类零发布负例，并各配一条正例对照。
func TestQ1ACCR0204UnsignedCapabilityZeroPublish(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	client := startVdaServer(t, broker, "site-a", []string{"AGV-21:2.1.0", "AGV-30:3.0.1"})
	// 订阅整个命名空间：任何外发报文都会被收集，零发布断言才是可证明的。
	collector := vdaCollect(t, broker, "acc-r0204-all", "rcs/sim/#")
	published := func() int { return len(collector.messages()) }

	// 正例对照：已登记且已签收地图版本能力的车型正常下发 → 收集器可用。
	first, err := client.SendCommand(ctx, robotOrderReq("site-a", "AGV-21", "CMD-R0204-OK", 1,
		vgTypedOrder(t, "RK-R0204-OK")))
	if err != nil || first.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("已登记设备下发失败（用例前提）：rep=%+v err=%v", first, err)
	}
	waitFor(t, 5*time.Second, func() bool { return published() >= 1 })
	baseline := published()

	// ① 未登记设备：不得受理，且零报文。
	ghostReply, ghostErr := client.SendCommand(ctx, robotOrderReq("site-a", "AGV-GHOST",
		"CMD-R0204-GHOST", 1, vgTypedOrder(t, "RK-R0204-GHOST")))
	if ghostErr == nil && ghostReply.GetDisposition() == rcsv1.SendCommandReply_ATTEMPTED {
		t.Errorf("① 行为错：未登记设备 AGV-GHOST 被当成可下发设备受理（rep=%+v）", ghostReply)
	}
	if ghostErr != nil && status.Code(ghostErr) != codes.NotFound {
		t.Errorf("① 证据：未登记设备应以 NotFound/DEVICE_NOT_CONFIGURED 拒绝，实际 %v", ghostErr)
	}

	// ③ 车型 profile 未签收地图版本能力（AGV-30 的 3.0.1 未登记车型）：
	// 带 mapRevision 的订单必须下发前拒绝并给出能力码。
	caps, err := client.GetCapabilities(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-30",
	})
	if err != nil {
		t.Fatalf("读取 AGV-30 能力失败: %v", err)
	}
	// 前提证据：车型 profile 未签收（factsheet=MISSING）且地图版本来源为 NONE。
	if profile := caps.GetProfileRevision(); !strings.Contains(profile, "factsheet=MISSING") ||
		!strings.Contains(profile, "mapRevision=NONE") {
		t.Fatalf("③ 用例前提不成立：AGV-30 应为未签收且无地图版本来源的车型，实际 profile=%q", profile)
	}
	revisionOrder := vgTypedOrder(t, "RK-R0204-REV")
	denied, err := client.SendCommand(ctx, robotOrderReq("site-a", "AGV-30",
		"CMD-R0204-REV", 1, revisionOrder))
	if err != nil {
		t.Fatalf("③ 能力门禁应返回拒绝回复而非错误: %v", err)
	}
	if denied.GetDisposition() != rcsv1.SendCommandReply_REJECTED_BEFORE_SEND {
		t.Errorf("③ 行为错：能力未签收必须零发布（REJECTED_BEFORE_SEND），实际 %v",
			denied.GetDisposition())
	}
	if code := denied.GetReason().GetCode(); code != "MAP_REVISION_CAPABILITY_MISSING" {
		t.Errorf("③ 证据缺失：拒绝码应为 MAP_REVISION_CAPABILITY_MISSING，实际 %q", code)
	}

	// 正例对照：同一未签收车型不带 revision 的订单仍可下发（门禁只针对无法证明的能力）。
	plainOrder := vgTypedOrder(t, "RK-R0204-PLAIN")
	plainOrder.MapRevision = ""
	plain, err := client.SendCommand(ctx, robotOrderReq("site-a", "AGV-30",
		"CMD-R0204-PLAIN", 1, plainOrder))
	if err != nil || plain.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("③ 正例：不含 revision 的订单应正常下发，rep=%+v err=%v", plain, err)
	}
	waitFor(t, 5*time.Second, func() bool { return published() >= baseline+1 })
	// 至此只允许“正例对照”这一条新增报文，未登记设备与能力门禁都不得外发。
	if got := published(); got != baseline+1 {
		t.Errorf("①③ 行为错：未登记设备/能力未签收订单发生了外发，报文数 %d，期望 %d",
			got, baseline+1)
	}

	// ② 未登记主题入站不得推进任何设备：先证明正确主题可入站，再用错主题/跨版本主题试探。
	vdaState(t, broker, "rcs/sim", "AGV-21", "2.1.0", map[string]any{
		"headerId": 10, "orderId": "ORD-R0204-ROUTED", "orderUpdateId": 0,
	})
	waitFor(t, 5*time.Second, func() bool {
		return r0204DeviceOrderID(t, client, "site-a", "AGV-21") == "ORD-R0204-ROUTED"
	})
	// 未登记主题（不存在的设备尾段）与跨版本主题（2.1.0 车的 v3 主题）都不得路由。
	vdaState(t, broker, "rcs/sim", "AGV-21-GHOST", "2.1.0", map[string]any{
		"headerId": 11, "orderId": "ORD-R0204-GHOST", "orderUpdateId": 0,
	})
	vdaState(t, broker, "rcs/sim", "AGV-21", "3.0.1", map[string]any{
		"headerId": 12, "orderId": "ORD-R0204-CROSSVER", "orderUpdateId": 0,
	})
	time.Sleep(300 * time.Millisecond)
	if got := r0204DeviceOrderID(t, client, "site-a", "AGV-21"); got != "ORD-R0204-ROUTED" {
		t.Errorf("② 行为错：未登记/跨版本主题推进了 AGV-21 状态（当前订单 %q）", got)
	}
	if got := r0204DeviceOrderID(t, client, "site-a", "AGV-30"); got != "" {
		t.Errorf("② 行为错：未登记主题报文被错投到 AGV-30（订单 %q）", got)
	}
}
