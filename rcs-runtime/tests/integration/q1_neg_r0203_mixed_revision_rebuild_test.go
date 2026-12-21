package integration

// ACC-R02-03 补充负例（本轮必补）：跨段混版本 与 LOAD_CONFIRM 会话重建后失效。
// 本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R02-03、23Q0 §11.5/§11.6（地图版本证据）与
// 不变量 I02（证据不可证明不得判成功）。
//
// 口径：
//   - 跨段混版本：同一激活里不同节点可以属于不同地图内容版本（夹具段 1 节点 B 为
//     旧版 R4、段 2 节点 C 为当前 R5）。每段订单的 targetPose/节点位姿与授权行必须
//     各自携带本段节点的版本，不得把上一段的版本串到下一段，也不得让续段覆盖旧段
//     的版本证据。起点节点按 23Q0 §11.3 取车辆可信快照，但版本必须取本段首个目标
//     节点的地图版本（同一单只能有一个版本）。
//   - LOAD_CONFIRM 是事件型证据（TTL=0）：会话重建（离线→上线）即失效，车端必须由
//     新会话的 state.maps[] 重新声明版本才构成完成证据。会话重建后未重新确认时，
//     订单完成判定必须回退 EXECUTION_UNKNOWN，任何情况下不得判 SUCCEEDED；
//     重新声明同版本后才允许恢复 SUCCEEDED（防止“重连即永久不可用”的过严实现）。

import (
	"context"
	"fmt"
	"testing"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r0203AssertPoseRevisions 断言订单目标位姿与全部节点位姿都携带期望版本，
// 且订单级声明与 targetPose 同源；同时断言没有出现另一段的版本（不串段）。
func r0203AssertPoseRevisions(t *testing.T, order *rcsv1.RobotOrder, want, forbidden, scene string) {
	t.Helper()
	if got := order.GetMapRevision(); got != want {
		t.Errorf("%s：订单声明的地图版本应为 %q，实际 %q", scene, want, got)
	}
	if got := order.GetTargetPose().GetMapRevision(); got != want {
		t.Errorf("%s：targetPose 的地图版本应为 %q，实际 %q", scene, want, got)
	}
	if got := order.GetTargetPose().GetMapRevision(); got == forbidden {
		t.Errorf("%s：targetPose 串用了另一段的版本 %q", scene, forbidden)
	}
	for _, node := range order.GetNodes() {
		got := node.GetPose().GetMapRevision()
		if got != want {
			t.Errorf("%s：节点 %s 位姿的地图版本应为 %q，实际 %q",
				scene, node.GetNodeId(), want, got)
		}
		if got == forbidden {
			t.Errorf("%s：节点 %s 串用了另一段的版本 %q", scene, node.GetNodeId(), forbidden)
		}
	}
}

// TestQ1ACCR0203MixedRevisionAcrossSegments 验证跨段混版本：段 1（A→B）用旧版 R4，
// 段 2（B→C）用当前版 R5，两段的订单/节点位姿与授权行各自正确且互不覆盖。
func TestQ1ACCR0203MixedRevisionAcrossSegments(t *testing.T) {
	// 夹具自检：两段必须是同图不同内容的 16 位哈希，且字典序有差异，
	// 一旦实现在两段之间做了“取修订号”的比较就会暴露。
	if len(q1mMapHashR4) != 16 || len(q1mMapHashR5) != 16 || q1mMapHashR4 == q1mMapHashR5 {
		t.Fatalf("夹具前提不成立：段 1/段 2 版本应分别为 %q 与 %q", q1mMapHashR4, q1mMapHashR5)
	}

	site := q1mStartSite(t, "EXT-R0203-MIX", "C", "A", "map-lab", []q1mEdge{
		{id: "E-A-B", from: "A", to: "B", resource: "R-AB", waitPoint: "B"},
		{id: "E-B-C", from: "B", to: "C", resource: "R-BC", waitPoint: "C"},
	}, map[string]string{"B": q1mMapHashR4, "C": q1mMapHashR5})

	seg1Key := fmt.Sprintf("RO-%s-load-1-s1", site.taskID)
	first := q1mWaitOrderKey(t, site.robot, seg1Key, 5*time.Second)
	if got := orderNodeIDs(first); len(got) != 2 || got[0] != "A" || got[1] != "B" {
		t.Fatalf("段 1 订单节点应为 [A B]（段末为 B），实际 %v", got)
	}
	r0203AssertPoseRevisions(t, first, q1mMapHashR4, q1mMapHashR5, "段 1")
	if got := q1mStoredTargetRevision(t, site.testURL, site.siteID, seg1Key); got != q1mMapHashR4 {
		t.Errorf("段 1 授权行应持久化旧版 %q，实际 %q", q1mMapHashR4, got)
	}
	seg1Attempt := q1mLatestAttempt(t, site.testURL, site.siteID, "V-1")
	seg1CmdID := seg1Attempt.CommandID

	// 车辆到达 B 并回证本段成功：下一轮工作者推进续段 B→C（当前版 R5）。
	reportVehiclePose(t, site.store, site.siteID, "V-1", site.robot.generation,
		"B", "map-lab", 11, 22)
	q1mReportSucceeded(t, site.robot, "V-1", seg1Attempt)

	second := q1mWaitOtherOrder(t, site.robot, seg1Key, 6*time.Second)
	seg2Key := second.GetRobotOrderKey()
	if seg2Key == seg1Key {
		t.Fatalf("续段必须使用新订单键，实际仍为 %s", seg2Key)
	}
	if got := orderNodeIDs(second); len(got) != 2 || got[0] != "B" || got[1] != "C" {
		t.Fatalf("段 2 订单节点应为 [B C]，实际 %v", got)
	}
	r0203AssertPoseRevisions(t, second, q1mMapHashR5, q1mMapHashR4, "段 2")
	if got := q1mStoredTargetRevision(t, site.testURL, site.siteID, seg2Key); got != q1mMapHashR5 {
		t.Errorf("段 2 授权行应持久化当前版 %q，实际 %q", q1mMapHashR5, got)
	}

	// 旧段证据不被覆盖：段 1 授权行在续段出现后仍保持旧版版本与自己的命令。
	if got := q1mStoredTargetRevision(t, site.testURL, site.siteID, seg1Key); got != q1mMapHashR4 {
		t.Errorf("续段覆盖了段 1 的版本证据：期望仍为 %q，实际 %q", q1mMapHashR4, got)
	}
	if n := queryCount(t, site.testURL,
		`SELECT count(*) FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2 AND command_id=$3`,
		site.siteID, seg1Key, seg1CmdID); n != 1 {
		t.Errorf("段 1 授权行的命令身份被续段改写，实际匹配 %d 行", n)
	}
	if n := queryCount(t, site.testURL,
		`SELECT count(*) FROM rcs_core.order_authorization a
		 JOIN rcs_core.order_authorization b
		   ON b.site_id=a.site_id AND b.order_key=$3
		 WHERE a.site_id=$1 AND a.order_key=$2 AND a.command_id <> b.command_id`,
		site.siteID, seg1Key, seg2Key); n != 1 {
		t.Errorf("两段必须各自保留独立命令（旧段不被覆盖）")
	}

	// 地图投影本身仍按节点保存各自版本（段间不互相改写 map_node_poses）。
	if got := queryCount(t, site.testURL,
		`SELECT count(*) FROM rcs_core.map_node_poses
		 WHERE site_id=$1 AND map_id='map-lab' AND node_id='B' AND map_revision=$2`,
		site.siteID, q1mMapHashR4); got != 1 {
		t.Errorf("节点 B 的地图版本应保持 %q，实际匹配 %d 行", q1mMapHashR4, got)
	}
	if got := queryCount(t, site.testURL,
		`SELECT count(*) FROM rcs_core.map_node_poses
		 WHERE site_id=$1 AND map_id='map-lab' AND node_id='C' AND map_revision=$2`,
		site.siteID, q1mMapHashR5); got != 1 {
		t.Errorf("节点 C 的地图版本应为 %q，实际匹配 %d 行", q1mMapHashR5, got)
	}
}

// r0203CompletionFrame 构造 2.1.0 的完成状态帧：停在 N2、序号 2、边 E1 已释放、
// 动作 FINISHED。withMaps 决定是否在新会话里重新声明 maps[]（LOAD_CONFIRM 事件）。
func r0203CompletionFrame(orderKey string, headerID int, ts string, withMaps bool) map[string]any {
	frame := map[string]any{
		"headerId": headerID, "timestamp": ts, "version": "2.1.0",
		"orderId": orderKey, "orderUpdateId": 0, "driving": false,
		"agvPosition": map[string]any{
			"x": 5.0, "y": 1.0, "theta": 0.0, "mapId": "map-sim",
			"positionInitialized": true,
		},
		"lastNodeId": "N2", "lastNodeSequenceId": 2,
		"nodeStates": []any{
			map[string]any{"nodeId": "N1", "sequenceId": 0, "released": true},
			map[string]any{"nodeId": "N2", "sequenceId": 2, "released": true},
		},
		"edgeStates": []any{
			map[string]any{"edgeId": "E1", "sequenceId": 1, "released": true},
		},
		"actionStates": []any{map[string]any{
			"actionId": "A-PICK-1", "actionType": "pick", "actionStatus": "FINISHED",
		}},
	}
	if withMaps {
		frame["maps"] = []any{map[string]any{
			"mapId": "map-sim", "mapVersion": q1mMapHashR5,
		}}
	}
	return frame
}

// r0203QueryState 读取一次执行证据的完成判定。
func r0203QueryState(t *testing.T, client rcsv1.RobotAdapterClient, siteID, deviceID, commandID string) *rcsv1.QueryExecutionReply {
	t.Helper()
	rep, err := client.QueryExecution(context.Background(), &rcsv1.QueryExecutionRequest{
		Context:   vdaDeviceCtx(siteID),
		Target:    &rcsv1.DeviceSession{DeviceId: deviceID},
		CommandId: commandID,
	})
	if err != nil {
		t.Fatalf("读取执行证据失败(command=%s): %v", commandID, err)
	}
	return rep
}

// TestQ1ACCR0203LoadConfirmInvalidatedBySessionRebuild 验证 LOAD_CONFIRM 事件型证据
// 在会话重建（离线→上线）后失效：未重新确认时完成判定必须 EXECUTION_UNKNOWN，
// 不得 SUCCEEDED；重新声明同版本后才允许恢复 SUCCEEDED。
func TestQ1ACCR0203LoadConfirmInvalidatedBySessionRebuild(t *testing.T) {
	const (
		siteID    = "site-a"
		deviceID  = "AGV-21"
		commandID = "CMD-R0203-REBUILD"
		orderKey  = "RK-R0203-REBUILD"
	)
	ctx := context.Background()
	broker := startBroker(t)
	client := startVdaServerWithPermit(t, broker, siteID,
		[]string{deviceID + ":2.1.0"}, &fakePermit{}, true)
	orders := vdaCollect(t, broker, "acc-r0203-order", "rcs/sim/order/"+deviceID)

	// 会话 1：上线 → 下发带版本的订单。
	vdaConn(t, broker, "rcs/sim", deviceID, "2.1.0", "ONLINE")
	rep, err := client.SendCommand(ctx,
		robotOrderReq(siteID, deviceID, commandID, 1, vgTypedOrder(t, orderKey)))
	if err != nil || rep.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("订单下发失败: rep=%+v err=%v", rep, err)
	}
	waitFor(t, 5*time.Second, func() bool { return len(orders.messages()) >= 1 })

	// 会话 1 完成帧（重新声明 maps[]，版本与订单一致）：必须判 SUCCEEDED。
	// 这是对照——先证明“判定不是一律 UNKNOWN”。
	vdaState(t, broker, "rcs/sim", deviceID, "2.1.0",
		r0203CompletionFrame(orderKey, 10, "2026-12-21T10:00:00.000Z", true))
	waitFor(t, 10*time.Second, func() bool {
		return r0203QueryState(t, client, siteID, deviceID, commandID).
			GetEvidence().GetState() == rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	})
	if got := r0203QueryState(t, client, siteID, deviceID, commandID).
		GetEvidence().GetState(); got != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("对照失败：会话 1 已重新确认版本时应判 SUCCEEDED，实际 %v", got)
	}

	// 会话重建：离线 → 上线。LOAD_CONFIRM 是事件型证据（TTL=0），重连即失效。
	vdaConn(t, broker, "rcs/sim", deviceID, "2.1.0", "OFFLINE")
	vdaConn(t, broker, "rcs/sim", deviceID, "2.1.0", "ONLINE")

	// 新会话下发同一条完成帧，但**不**重新声明 maps[]：版本证据不可信。
	// 其余完成证据（订单号、序号、边、动作、位姿）全部齐备，确保 UNKNOWN 只来自版本失效。
	vdaState(t, broker, "rcs/sim", deviceID, "2.1.0",
		r0203CompletionFrame(orderKey, 11, "2026-12-21T10:00:01.000Z", false))
	// 给足几个状态应用周期，任何“沿用旧确认”的实现都会在该窗口内判成功。
	time.Sleep(400 * time.Millisecond)

	if got := r0203QueryState(t, client, siteID, deviceID, commandID).
		GetEvidence().GetState(); got != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("行为错：会话重建后未重新确认地图版本，完成判定必须 EXECUTION_UNKNOWN，实际 %v"+
			"（旧会话的 LOAD_CONFIRM 被告沿用）", got)
	}
	if got := r0203QueryState(t, client, siteID, deviceID, commandID).
		GetEvidence().GetState(); got == rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("行为错：会话重建后未重新确认时不得判 SUCCEEDED")
	}
	// 证据可定位：版本缺口必须落到设备快照的 issue，码为“未声明”类而不是能力 N/A。
	snap, err := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
		Context: vdaDeviceCtx(siteID), DeviceId: deviceID,
	})
	if err != nil {
		t.Fatalf("读取设备快照失败: %v", err)
	}
	codes := make(map[string]bool, len(snap.GetFaults()))
	for _, issue := range snap.GetFaults() {
		codes[issue.GetCode()] = true
	}
	if !codes["MAP_REVISION_NOT_DECLARED"] {
		t.Errorf("证据缺失：会话重建后的版本缺口应记录 MAP_REVISION_NOT_DECLARED，实际 issue=%v",
			snap.GetFaults())
	}
	if codes["MAP_REVISION_CAPABILITY_NA"] {
		t.Errorf("证据缺失：SIM-01 车型声明支持版本证据，不得错记为能力 N/A")
	}

	// 新会话重新声明同版本：完成证据恢复，判定回到 SUCCEEDED（防止过严实现）。
	vdaState(t, broker, "rcs/sim", deviceID, "2.1.0",
		r0203CompletionFrame(orderKey, 12, "2026-12-21T10:00:02.000Z", true))
	waitFor(t, 10*time.Second, func() bool {
		return r0203QueryState(t, client, siteID, deviceID, commandID).
			GetEvidence().GetState() == rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	})
	if got := r0203QueryState(t, client, siteID, deviceID, commandID).
		GetEvidence().GetState(); got != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("新会话重新确认版本后应恢复 SUCCEEDED，实际 %v（重连被当成永久失效）", got)
	}
	// 全程不得因状态帧重发订单（状态帧不是外发依据）。
	if n := len(orders.messages()); n != 1 {
		t.Errorf("状态帧/重连导致订单重发：订单主题报文数 %d，期望 1", n)
	}
}
