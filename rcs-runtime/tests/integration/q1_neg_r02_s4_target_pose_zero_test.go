package integration

// ACC-R02-S4 负例补充（targetPose 全零必须 fail-closed）。
// 本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R02-S4、23Q0 §3（站点开关语义）与不变量 I04。
//
// 口径（与 q1_neg_geometry_test.go 的“节点几何全零”互补）：
//   - 订单显式携带的 targetPose 是全零（xM=0 且 yM=0）或缺失 mapId 时，适配器必须
//     在下发前识别为契约违例（TARGET_POSE_UNUSABLE），零 MQTT 报文；
//     全零坐标会让车端开向 (0,0)，属安全前置不满足，observe 模式也不得放行；
//   - 单轴为零（如 xM=0, yM=40）是合法坐标，不得被“含零即拒”误伤；
//   - 核心侧目标节点几何全零时，订单编译必须 fail-closed：零外发且零 send_attempts，
//     证据码为几何缺失类（POSE_GEOMETRY_UNAVAILABLE）。
//
// 失败信息区分「行为错」（真的外发）/「证据缺失」（拒绝码/台账/计数缺失）。

import (
	"context"
	"strings"
	"testing"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r02s4ZeroTargetPoseCases 是 targetPose 的非法组合（全零 / 缺地图）。
func r02s4ZeroTargetPoseCases() []struct {
	name  string
	pose  *rcsv1.Pose
	scene string
} {
	return []struct {
		name  string
		pose  *rcsv1.Pose
		scene string
	}{
		{name: "xM与yM全零", pose: &rcsv1.Pose{MapId: "map-sim", FrameId: "N2", XM: 0, YM: 0},
			scene: "全零坐标"},
		{name: "全零且缺地图", pose: &rcsv1.Pose{FrameId: "N2", XM: 0, YM: 0},
			scene: "全零坐标+缺地图"},
		{name: "缺地图", pose: &rcsv1.Pose{FrameId: "N2", XM: 5, YM: 1},
			scene: "缺地图"},
	}
}

// TestQ1ACCR02S4TargetPoseZeroRejected 验证两种契约模式下全零 targetPose 都零发布拒绝，
// 并附单轴为零的放行对照（证明拒绝来自“全零/缺地图”而不是“含零”）。
func TestQ1ACCR02S4TargetPoseZeroRejected(t *testing.T) {
	for _, tc := range r02s4ContractCases {
		tc := tc
		t.Run(tc.mode, func(t *testing.T) {
			ctx := context.Background()
			broker := startBroker(t)
			client := r02s4VdaClient(t, broker, tc.mode)
			orders := vdaCollect(t, broker, "acc-s4-zero-"+tc.mode, "rcs/sim/#")

			for _, bad := range r02s4ZeroTargetPoseCases() {
				bad := bad
				t.Run(bad.name, func(t *testing.T) {
					order := vgTypedOrder(t, "RK-S4-ZERO-"+bad.name)
					order.TargetPose = bad.pose
					rep, err := client.SendCommand(ctx,
						robotOrderReq("site-a", "AGV-21", "CMD-S4-ZERO-"+bad.name, 1, order))
					if err != nil {
						t.Fatalf("%s（%s）：证据缺失：契约违例应返回拒绝回复而不是 RPC 错误: %v",
							bad.scene, tc.mode, err)
					}
					time.Sleep(150 * time.Millisecond)
					before := len(orders.messages())
					if rep.GetDisposition() != rcsv1.SendCommandReply_REJECTED_BEFORE_SEND {
						t.Errorf("%s（%s）：行为错：targetPose 不可用必须 REJECTED_BEFORE_SEND，实际 %v",
							bad.scene, tc.mode, rep.GetDisposition())
					}
					if got := rep.GetReason().GetCode(); got != "ORDER_CONTRACT_VIOLATION" {
						t.Errorf("%s（%s）：证据缺失：拒绝码应为 ORDER_CONTRACT_VIOLATION，实际 %q",
							bad.scene, tc.mode, got)
					}
					if msg := rep.GetReason().GetMessage(); !strings.Contains(msg, "TARGET_POSE_UNUSABLE") {
						t.Errorf("%s（%s）：证据缺失：违例明细应含 TARGET_POSE_UNUSABLE，实际 %q",
							bad.scene, tc.mode, msg)
					}
					if before != 0 {
						t.Errorf("%s（%s）：行为错：targetPose 不可用时必须零发布，实际 %d 条报文",
							bad.scene, tc.mode, before)
					}
				})
			}

			// 对照：单轴为零是合法坐标，必须放行（防止“含零即拒”的过严实现）。
			okOrder := vgTypedOrder(t, "RK-S4-SINGLE-ZERO")
			okOrder.TargetPose = &rcsv1.Pose{MapId: "map-sim", FrameId: "N2", XM: 0, YM: 40}
			rep, err := client.SendCommand(ctx,
				robotOrderReq("site-a", "AGV-21", "CMD-S4-SINGLE-ZERO", 1, okOrder))
			if err != nil || rep.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
				t.Fatalf("对照失败（%s）：单轴为零的合法位姿应放行，实际 rep=%+v err=%v",
					tc.mode, rep, err)
			}
			if !waitFor(t, 5*time.Second, func() bool { return len(orders.messages()) >= 1 }) {
				t.Errorf("对照失败（%s）：单轴为零的合法位姿未产生订单报文", tc.mode)
			}
		})
	}
}

// TestQ1ACCR02S4TargetGeometryAllZeroNoSendAttempt 验证核心侧目标节点几何全零时
// 零外发、零 send_attempts、证据码为几何缺失类；单轴为零的几何必须放行（对照）。
func TestQ1ACCR02S4TargetGeometryAllZeroNoSendAttempt(t *testing.T) {
	for _, tc := range r02s4ContractCases {
		tc := tc
		t.Run(tc.mode+"/几何全零", func(t *testing.T) {
			zero := [2]float64{0, 0}
			_, testURL, taskID, robot := r02s4GeometrySite(t, tc.mode,
				"EXT-S4-TZ-"+tc.mode, &zero)
			r02s4AssertNoPublish(t, testURL, "site-a", taskID, "目标几何全零/"+tc.mode, robot)
			r02s4AssertLedger(t, testURL, "site-a", tc.reject, "POSE_GEOMETRY_UNAVAILABLE",
				"目标几何全零/"+tc.mode)
		})

		t.Run(tc.mode+"/单轴为零放行", func(t *testing.T) {
			single := [2]float64{0, 40}
			_, testURL, _, robot := r02s4GeometrySite(t, tc.mode,
				"EXT-S4-T1-"+tc.mode, &single)
			robot.mu.Lock()
			calls := robot.sendCalls
			robot.mu.Unlock()
			if calls != 1 {
				t.Fatalf("对照失败（%s）：单轴为零的合法几何应外发一次，实际 SendCommand %d 次",
					tc.mode, calls)
			}
			if n := queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.send_attempts WHERE site_id='site-a' AND device_id='V-1'`); n != 1 {
				t.Errorf("对照失败（%s）：合法几何应登记一条发送尝试，实际 %d 条", tc.mode, n)
			}
		})
	}
}
