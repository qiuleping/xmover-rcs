package integration

// ACC-R04-02 负例（同命令重放不得产生第二条订单/第二条边）。本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R04-02、23Q0 §2（订单更新语义）与不变量 I01/I04。
// 口径：
//   - 同一 commandId 重试必须复用同一条已编译订单报文（orderId/orderUpdateId 稳定），
//     车端已确认该订单版本后重试只恢复关联、不得再次发布（零报文）；
//   - 未知结果触发的多次重发只允许落在同一条命令与同一个订单键上：不得新增订单键、
//     不得在同一（步骤, 段序号）下产生第二条边，也不得异常推进 task_version。

import (
	"context"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r0402TaskVersion 读取任务当前 task_version。
func r0402TaskVersion(t *testing.T, testURL, siteID, taskID string) int {
	t.Helper()
	var v int
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, siteID).Scan(&v); err != nil {
		t.Fatalf("读取 task_version 失败: %v", err)
	}
	return v
}

// TestQ1ACCR0402DuplicateOrderUpdateNoDoubleEdge 覆盖适配器侧同命令重放与核心侧
// 未知结果重发两条路径的“单订单、单边”不变量。
func TestQ1ACCR0402DuplicateOrderUpdateNoDoubleEdge(t *testing.T) {
	t.Run("同命令重放复用同一订单报文且确认后零发布", func(t *testing.T) {
		ctx := context.Background()
		broker := startBroker(t)
		client := startVdaServer(t, broker, "site-a", []string{"AGV-21:2.1.0"})
		orders := vdaCollect(t, broker, "acc-r0402-order", "rcs/sim/order/AGV-21")

		order := vgTypedOrder(t, "RK-R0402")
		first, err := client.SendCommand(ctx, robotOrderReq("site-a", "AGV-21",
			"CMD-R0402", 1, order))
		if err != nil || first.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
			t.Fatalf("首次下发失败: rep=%+v err=%v", first, err)
		}
		waitFor(t, 5*time.Second, func() bool { return len(orders.messages()) >= 1 })
		// 同 commandId 第 2 次（重试）：协议引用稳定，报文必须是同一份（不产生第二版订单）。
		second, err := client.SendCommand(ctx, robotOrderReq("site-a", "AGV-21",
			"CMD-R0402", 2, order))
		if err != nil || second.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
			t.Fatalf("同命令重试失败: rep=%+v err=%v", second, err)
		}
		if got := second.GetProtocolRef(); got.GetOrderId() != "RK-R0402" ||
			got.GetOrderUpdateId() != 0 {
			t.Errorf("重试的协议引用发生漂移（同 orderUpdateId 不应变化）：%+v", got)
		}
		waitFor(t, 5*time.Second, func() bool { return len(orders.messages()) >= 2 })
		msgs := orders.messages()
		if string(msgs[0]) != string(msgs[1]) {
			t.Errorf("同命令重放产生了不同的订单报文（同 orderUpdateId 出现了第二版订单）")
		}

		// 车端已确认该订单版本：再重试只能恢复关联，不得再次发布。
		vdaState(t, broker, "rcs/sim", "AGV-21", "2.1.0", map[string]any{
			"headerId": 300, "orderId": "RK-R0402", "orderUpdateId": 0,
			"agvPosition": map[string]any{"x": 1.0, "y": 1.0, "theta": 0.0, "mapId": "map-sim"},
		})
		waitFor(t, 5*time.Second, func() bool {
			snap, serr := client.GetDeviceState(ctx, &rcsv1.DeviceRequest{
				Context: vdaDeviceCtx("site-a"), DeviceId: "AGV-21",
			})
			if serr != nil {
				return false
			}
			for _, ref := range snap.GetActiveProtocolCommands() {
				if ref.GetOrderId() == "RK-R0402" && ref.GetOrderUpdateId() == 0 {
					return true
				}
			}
			return false
		})
		third, err := client.SendCommand(ctx, robotOrderReq("site-a", "AGV-21",
			"CMD-R0402", 3, order))
		if err != nil || third.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
			t.Fatalf("车端已确认后重试应恢复关联: rep=%+v err=%v", third, err)
		}
		time.Sleep(300 * time.Millisecond)
		if n := len(orders.messages()); n != 2 {
			t.Errorf("车端已确认订单版本后重试仍发布了订单：报文数 %d，期望 2", n)
		}
	})

	t.Run("未知结果多次重发只落在同一命令与同一订单键", func(t *testing.T) {
		const siteID = "site-a"
		store, sched, testURL := startScheduler(t, siteID)
		seedDomain(t, testURL, siteID, "dom-1")
		seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
		seedGraphEdge(t, testURL, siteID, "edge-1", "N1", "P-01", 1.0, "R1", "cg-1", "N1", 2)
		seedResourceAuth(t, testURL, siteID, "R1", 1, "cg-1")
		seedActiveActivation(t, testURL, siteID, "act-r0402")
		seedMapNodePose(t, testURL, siteID, "act-r0402", "map-lab", "P-01", 30, 40)

		ledger := newActionLedger()
		base := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
		robot := &r0202RestartAdapter{fakeRobotAdapter: base}
		reportVehiclePose(t, store, siteID, "V-1", base.generation, "N1", "map-lab", 11, 22)
		taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-R0402", "P-01", "V-1")
		seedRobotIntent(t, testURL, siteID, taskID, "intent-r0402", "load-1",
			"robot.load", "", `{"station":"P-01"}`)
		luaClient := startLuaServer(t, []string{siteID})
		cancel, _ := runWorker(t, store, sched, core.WorkerConfig{
			SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
			Lua: luaClient, Robot: robot,
		})
		orderKey := "RO-" + taskID + "-load-1-s1"
		firstOrder := q1mWaitOrderKey(t, base, orderKey, 5*time.Second)
		firstNodes := orderNodeIDs(firstOrder)
		firstEdges := orderEdgeIDs(firstOrder)
		// 等首轮状态迁移（RUNNING/WMS 投影）落库后再取版本基线。
		time.Sleep(200 * time.Millisecond)
		versionBefore := r0402TaskVersion(t, testURL, siteID, taskID)

		// 适配器重启：结果未知 → 工作者按原命令重发（宽限期后可能多轮）。
		robot.restart()
		waitFor(t, 5*time.Second, func() bool {
			base.mu.Lock()
			defer base.mu.Unlock()
			return base.sendCalls >= 2
		})
		cancel()
		time.Sleep(100 * time.Millisecond)

		base.mu.Lock()
		commandIDs := make(map[string]bool, len(base.commands))
		for id := range base.commands {
			commandIDs[id] = true
		}
		lastOrder, calls := base.lastOrder, base.sendCalls
		base.mu.Unlock()

		if calls < 2 {
			t.Fatalf("未知结果未触发重发（sendCalls=%d，用例前提不成立）", calls)
		}
		if len(commandIDs) != 1 {
			t.Errorf("多次重发使用了 %d 个命令 ID（重发必须复用原命令）：%v",
				len(commandIDs), commandIDs)
		}
		if lastOrder.GetRobotOrderKey() != orderKey || lastOrder.GetUpdateIndex() != 0 {
			t.Errorf("重发订单键/更新号漂移：%s@%d，期望 %s@0",
				lastOrder.GetRobotOrderKey(), lastOrder.GetUpdateIndex(), orderKey)
		}
		if got := orderNodeIDs(lastOrder); len(got) != len(firstNodes) {
			t.Errorf("重发订单节点集变化：%v，期望 %v", got, firstNodes)
		}
		if got := orderEdgeIDs(lastOrder); len(got) != len(firstEdges) {
			t.Errorf("重发订单边集变化（产生第二条边）：%v，期望 %v", got, firstEdges)
		}
		// 发送尝试：同一 command_id 下多次尝试，不得新增第二个命令。
		if n := queryCount(t, testURL,
			`SELECT count(DISTINCT command_id) FROM rcs_core.send_attempts
			 WHERE site_id=$1 AND device_id='V-1'`, siteID); n != 1 {
			t.Errorf("重发生成了多个命令 ID：send_attempts 中 %d 个不同 command_id，期望 1", n)
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.send_attempts
			 WHERE site_id=$1 AND device_id='V-1' AND attempt_no >= 2`, siteID); n < 1 {
			t.Errorf("重发未登记递增尝试号（attempt_no>=2 的行数 %d）", n)
		}
		// 订单键唯一：同一（步骤, 段序号）只允许一个订单键。
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM (
			   SELECT step_key, segment_seq FROM rcs_core.order_authorization
			   WHERE site_id=$1 AND task_id=$2
			   GROUP BY step_key, segment_seq HAVING count(*) > 1) dup`,
			siteID, taskID); n != 0 {
			t.Errorf("重发在同一段产生多个订单键：%d 组", n)
		}
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.order_authorization
			 WHERE site_id=$1 AND task_id=$2 AND order_key=$3`,
			siteID, taskID, orderKey); n != 1 {
			t.Errorf("订单授权行数异常：order_key=%s 有 %d 行，期望 1", orderKey, n)
		}
		// task_version 不得因重发异常推进。
		if v := r0402TaskVersion(t, testURL, siteID, taskID); v != versionBefore {
			t.Errorf("重发异常推进了 task_version：%d，期望 %d", v, versionBefore)
		}
	})
}
