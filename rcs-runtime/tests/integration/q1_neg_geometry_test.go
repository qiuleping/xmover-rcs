package integration

// ACC-R02-S4 负例（几何/契约证据缺失必须 fail-closed，两种契约模式一致）。
// 本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R02-S4、23Q0 §3（站点开关语义）与不变量 I04。
// 口径：
//   - 节点几何缺失、几何坐标全零（未标定）时，observe 与 enforce 都必须拒绝下发：
//     零订单报文、零发送尝试、台账结果分别为 would_reject / rejected；
//   - 外发订单缺授权段（契约字段）时，适配器在 observe 与 enforce 两种模式下都必须
//     零发布——observe 只允许“多记证据”，不允许把无法核对的订单真的发给车；
//   - 在途占位位姿订单在两种模式下都冻结对账（不重发），台账 would_freeze / frozen。

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"google.golang.org/grpc"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/vda5050"
)

// r02s4ContractCases 是两种契约模式对应的台账结果码。
var r02s4ContractCases = []struct{ mode, reject, freeze string }{
	{mode: string(core.OrderContractObserve), reject: "would_reject", freeze: "would_freeze"},
	{mode: string(core.OrderContractEnforce), reject: "rejected", freeze: "frozen"},
}

// r02s4GeometrySite 建立“单跳 N1→P-01”站点并以指定契约模式启动工作者。
// pose 为 nil 表示不投影 P-01 几何；否则按给定坐标投影（全零表示未标定）。
// 返回存储、库地址、任务与假适配器（观察是否发生外发）。
func r02s4GeometrySite(t *testing.T, mode, extID string, pose *[2]float64) (
	*core.Store, string, string, *fakeRobotAdapter) {
	t.Helper()
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedGraphEdge(t, testURL, siteID, "edge-1", "N1", "P-01", 1.0, "R1", "cg-1", "N1", 2)
	seedResourceAuth(t, testURL, siteID, "R1", 1, "cg-1")
	activationID := "act-" + extID
	seedActiveActivation(t, testURL, siteID, activationID)
	if pose != nil {
		seedMapNodePose(t, testURL, siteID, activationID, "map-lab", "P-01", pose[0], pose[1])
	}
	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, "N1", "map-lab", 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, extID, "P-01", "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-"+extID, "load-1",
		"robot.load", "", `{"station":"P-01"}`)
	luaClient := startLuaServer(t, []string{siteID})
	cancel, _ := runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot, OrderContractMode: core.OrderContractMode(mode),
	})
	// 观察多个调度周期：任何外发都会发生在该窗口内。
	time.Sleep(500 * time.Millisecond)
	cancel()
	return store, testURL, taskID, robot
}

// r02s4AssertNoPublish 断言窗口内零外发、零发送尝试、任务保持 RUNNING。
func r02s4AssertNoPublish(t *testing.T, testURL, siteID, taskID, scene string,
	robot *fakeRobotAdapter) {
	t.Helper()
	robot.mu.Lock()
	calls, last := robot.sendCalls, robot.lastOrder
	robot.mu.Unlock()
	if calls != 0 || last != nil {
		t.Errorf("%s：行为错：必须有零外发，实际 SendCommand %d 次（订单 %v）",
			scene, calls, last.GetRobotOrderKey())
	}
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id=$1 AND device_id='V-1'`,
		siteID); n != 0 {
		t.Errorf("%s：行为错：拒绝下发不得登记发送尝试，实际 %d 条", scene, n)
	}
	if state, wms := q1mTaskState(t, testURL, siteID, taskID); state != 5 {
		t.Errorf("%s：任务必须保持 RUNNING(5)，实际 %d（wms=%s）", scene, state, wms)
	}
}

// r02s4AssertLedger 断言契约台账可定位（结果码 + 原因码）。
func r02s4AssertLedger(t *testing.T, testURL, siteID, result, reason, scene string) {
	t.Helper()
	if n := queryCount(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id=$1 AND action='order_contract' AND result=$2
		   AND detail->>'reason'=$3`, siteID, result, reason); n == 0 {
		t.Errorf("%s：证据缺失：缺少 result=%s reason=%s 的契约台账", scene, result, reason)
	}
}

// r02s4LegacyAdapter 模拟“车型能力降级为不支持类型化订单”的适配器：工作者只能
// 把在途业务步骤降级为设备动作，此时占位位姿的在途订单必须冻结而不是重发。
type r02s4LegacyAdapter struct {
	*fakeRobotAdapter
}

// GetCapabilities 返回不支持类型化订单的能力矩阵。
func (a *r02s4LegacyAdapter) GetCapabilities(context.Context, *rcsv1.DeviceRequest,
	...grpc.CallOption) (*rcsv1.DeviceCapabilities, error) {
	return &rcsv1.DeviceCapabilities{
		SupportsTypedOrder: false,
		Actions: []*rcsv1.SupportedAction{
			{ActionType: "pick", CanQueryResult: true, CanDeduplicate: true},
			{ActionType: "drop", CanQueryResult: true, CanDeduplicate: true},
		},
	}, nil
}

// r02s4VdaClient 以指定契约模式启动 rcs-vda5050 适配器并返回客户端。
func r02s4VdaClient(t *testing.T, broker, mode string) rcsv1.RobotAdapterClient {
	t.Helper()
	cfg := vda5050.Config{
		SiteID: "site-a", MQTTAddr: broker, Namespace: "rcs/sim", StaleAfter: 30,
		OrderContractMode: vda5050.OrderContractMode(mode),
		Vehicles: []vda5050.VehicleConfig{{
			ID: "AGV-21", Protocol: "2.1.0", Model: "sim-agv",
			VehicleType: "SIM-01", MapRevisions: []string{"map-sim"},
			SupportsTypedOrder: true,
			TypedOrderFeatures: []string{"edge_actions", "reverse_travel", "order_actions"},
		}},
	}
	svc := vda5050.NewServiceWithPermit(cfg,
		slog.New(slog.NewTextHandler(nopWriter{}, nil)), &fakePermit{})
	if err := svc.Start(context.Background(), broker); err != nil {
		t.Fatalf("适配器连接 broker 失败: %v", err)
	}
	t.Cleanup(svc.Stop)
	return bufconnRobotClient(t, svc)
}

// TestQ1ACCR02S4GeometryFailClosedBothModes 覆盖几何缺失/未标定/契约不完整/在途占位四类场景。
func TestQ1ACCR02S4GeometryFailClosedBothModes(t *testing.T) {
	for _, tc := range r02s4ContractCases {
		tc := tc
		t.Run(tc.mode+"/节点几何缺失", func(t *testing.T) {
			_, testURL, taskID, robot := r02s4GeometrySite(t, tc.mode, "EXT-S4-"+tc.mode, nil)
			r02s4AssertNoPublish(t, testURL, "site-a", taskID, "几何缺失/"+tc.mode, robot)
			r02s4AssertLedger(t, testURL, "site-a", tc.reject, "POSE_GEOMETRY_UNAVAILABLE",
				"几何缺失/"+tc.mode)
		})

		t.Run(tc.mode+"/几何坐标全零", func(t *testing.T) {
			zero := [2]float64{0, 0}
			_, testURL, taskID, robot := r02s4GeometrySite(t, tc.mode,
				"EXT-S4Z-"+tc.mode, &zero)
			r02s4AssertNoPublish(t, testURL, "site-a", taskID, "未标定几何/"+tc.mode, robot)
			r02s4AssertLedger(t, testURL, "site-a", tc.reject, "POSE_GEOMETRY_UNAVAILABLE",
				"未标定几何/"+tc.mode)
		})

		t.Run(tc.mode+"/在途占位订单冻结", func(t *testing.T) {
			const siteID = "site-a"
			// 车型能力降级为“不支持类型化订单”：在途订单只能按设备动作重发，
			// 而此时授权行登记的是历史占位位姿（无地图几何）→ 必须冻结对账、不重发。
			store, sched, testURL := startScheduler(t, siteID)
			seedDomain(t, testURL, siteID, "dom-1")
			seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
			seedGraphEdge(t, testURL, siteID, "edge-1", "N1", "P-01", 1.0, "R1", "cg-1", "N1", 2)
			seedResourceAuth(t, testURL, siteID, "R1", 1, "cg-1")
			seedActiveActivation(t, testURL, siteID, "act-s4p-"+tc.mode)
			seedMapNodePose(t, testURL, siteID, "act-s4p-"+tc.mode, "map-lab", "P-01", 30, 40)
			ledger := newActionLedger()
			base := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
			robot := &r02s4LegacyAdapter{fakeRobotAdapter: base}
			reportVehiclePose(t, store, siteID, "V-1", base.generation, "N1", "map-lab", 11, 22)
			taskID := seedAssignedTask(t, store, testURL, siteID, "EXT-S4P-"+tc.mode, "P-01", "V-1")
			seedRobotIntent(t, testURL, siteID, taskID, "intent-s4p-"+tc.mode, "load-1",
				"robot.load", "", `{"station":"P-01"}`)
			// 前置：命令已下发但结果未知，且当时登记的订单是历史占位位姿（旧版订单键）。
			legacyKey := "RO-LEGACY-" + taskID
			if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
				`UPDATE rcs_core.command_intents
				 SET command_id='cmd-legacy', device_id='V-1', session_generation=$3,
				     state='attempted', result_state='attempted'
				 WHERE site_id=$1 AND task_id=$2`,
				siteID, taskID, int64(base.generation)); err != nil {
				t.Fatalf("预置命令意图失败: %v", err)
			}
			if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
				`INSERT INTO rcs_core.send_attempts
				 (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
				  task_id, step_id, protocol_ref, disposition, sent_at, expires_at)
				 VALUES ('att-legacy',$1,'V-1',$2,'cmd-legacy',1,$3,'load-1',
				         jsonb_build_object('protocolVersion','fake','orderId',$4::text,
				                            'orderUpdateId',0),
				         'attempted', now()-interval '2 seconds', now()+interval '1 hour')`,
				siteID, int64(base.generation), taskID, legacyKey); err != nil {
				t.Fatalf("预置发送尝试失败: %v", err)
			}
			if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
				`INSERT INTO rcs_core.order_authorization
				 (site_id, order_key, task_id, command_id, step_key, segment_seq,
				  target_pose, authorized_segments)
				 VALUES ($1,$2,$3,'cmd-legacy','load-1',1,
				         '{"poseSource":"placeholder","mapId":"map-lab","xM":0,"yM":0}'::jsonb,
				         '[]'::jsonb)`,
				siteID, legacyKey, taskID); err != nil {
				t.Fatalf("预置占位授权失败: %v", err)
			}
			luaClient := startLuaServer(t, []string{siteID})
			cancel, _ := runWorker(t, store, sched, core.WorkerConfig{
				SiteID: siteID, Interval: 20 * time.Millisecond,
				ResendAfter: 50 * time.Millisecond, Lua: luaClient, Robot: robot,
				OrderContractMode: core.OrderContractMode(tc.mode),
			})
			time.Sleep(600 * time.Millisecond)
			cancel()

			base.mu.Lock()
			calls := base.sendCalls
			base.mu.Unlock()
			if calls != 0 {
				t.Errorf("在途占位订单/%s：行为错：无地图几何的在途订单禁止重发，实际 SendCommand %d 次",
					tc.mode, calls)
			}
			if n := queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.send_attempts
				 WHERE site_id=$1 AND device_id='V-1'`, siteID); n != 1 {
				t.Errorf("在途占位订单/%s：不得登记新的发送尝试，实际 %d 条，期望 1",
					tc.mode, n)
			}
			r02s4AssertLedger(t, testURL, siteID, tc.freeze, "POSE_GEOMETRY_UNAVAILABLE",
				"在途占位订单/"+tc.mode)
			if state, wms := q1mTaskState(t, testURL, siteID, taskID); state != 5 {
				t.Errorf("在途占位订单/%s：任务必须保持 RUNNING(5)，实际 %d（wms=%s）",
					tc.mode, state, wms)
			}
		})
	}

	// ③ 外发订单缺授权段：适配器契约校验，两种模式都必须零发布。
	for _, tc := range r02s4ContractCases {
		tc := tc
		t.Run(tc.mode+"/空授权段订单零发布", func(t *testing.T) {
			broker := startBroker(t)
			client := r02s4VdaClient(t, broker, tc.mode)
			orders := vdaCollect(t, broker, "acc-s4-"+tc.mode, "rcs/sim/#")
			// 只缺授权段：目标位姿与释放边界齐备，违例必须精确指向授权段缺失。
			order := vgTypedOrder(t, "RK-S4-"+tc.mode)
			order.AuthorizedSegments = nil
			order.TargetPose = &rcsv1.Pose{MapId: "map-sim", FrameId: "N2", XM: 5, YM: 1}
			rep, err := client.SendCommand(context.Background(),
				robotOrderReq("site-a", "AGV-21", "CMD-S4-"+tc.mode, 1, order))
			if err != nil {
				t.Fatalf("契约缺失应返回拒绝回复而非错误: %v", err)
			}
			time.Sleep(200 * time.Millisecond)
			if n := len(orders.messages()); n != 0 {
				t.Errorf("空授权段订单/%s：行为错：无法核对的订单必须零发布，实际 %d 条报文",
					tc.mode, n)
			}
			if n := len(orders.messages()); n == 0 &&
				rep.GetDisposition() != rcsv1.SendCommandReply_REJECTED_BEFORE_SEND {
				t.Errorf("空授权段订单/%s：证据缺失：零发布时必须回 REJECTED_BEFORE_SEND，实际 %v",
					tc.mode, rep.GetDisposition())
			}
			if code := rep.GetReason().GetCode(); code != "ORDER_CONTRACT_VIOLATION" {
				t.Errorf("空授权段订单/%s：拒绝码应为 ORDER_CONTRACT_VIOLATION，实际 %q",
					tc.mode, code)
			}
		})
	}
}
