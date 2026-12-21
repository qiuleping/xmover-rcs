package vda5050

// ACC-R02-01 负例（完成证据缺失不得判成功）。本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R02-01、23Q0 §2.1 与安全不变量 I01/I02。
// 口径：
//   - 状态帧未上报 nodeStates/edgeStates/lastNodeSequenceId 时只能 EXECUTION_UNKNOWN
//     （“停车 + 订单匹配”不等于到达终点）；
//   - 命令引用与订单证据都没有声明期望终点序号时，不得把“未声明”当作 0；
//   - 车端 lastNodeSequenceId 未达期望终点序号时不得判成功；
//   - 动作状态 INITIALIZING 不是 FINISHED，相关推理只能得到 UNKNOWN；
//   - 对照正例：完成证据齐备时必须判 SUCCEEDED，证明上述断言不是“一律 UNKNOWN”。

import (
	"testing"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r02TwoNodeOrder 构造两节点 legacy 订单（无起始序号、无地图版本）：
// 期望终点序号由节点数推导为 2，唯一已释放边为 E-AC。
func r02TwoNodeOrder(key string) *rcsv1.RobotOrder {
	return &rcsv1.RobotOrder{
		RobotOrderKey: key, UpdateIndex: 0,
		Nodes: []*rcsv1.RouteNode{
			{NodeId: "A", Pose: &rcsv1.Pose{MapId: "map-lab", FrameId: "A", XM: 1, YM: 1}},
			{NodeId: "C", Pose: &rcsv1.Pose{MapId: "map-lab", FrameId: "C", XM: 5, YM: 1}},
		},
		Edges: []*rcsv1.RouteEdge{{EdgeId: "E-AC", StartNodeId: "A", EndNodeId: "C"}},
	}
}

// r02CompleteState 构造“完成证据齐备”的 3.0.1 状态帧：
// 停在终点 C、lastNodeSequenceId=2、节点与边均已释放。
func r02CompleteState(orderKey string, headerID int) *stateMessage {
	positionInitialized := true
	seq := 2
	s := statePayload(VersionVDA301, orderKey, 0, headerID)
	s.Timestamp = "2026-12-21T10:00:00.000Z"
	s.Driving = false
	s.AgvPosition = pos{X: 5, Y: 1, MapId: "map-lab", PositionInitialized: &positionInitialized}
	s.LastNodeId = "C"
	s.LastNodeSequenceId = &seq
	s.NodeStates = []nodeState{
		{NodeId: "A", SequenceId: 0, Released: true},
		{NodeId: "C", SequenceId: 2, Released: true},
	}
	s.EdgeStates = []edgeState{{EdgeId: "E-AC", SequenceId: 1, Released: true}}
	return s
}

// r02Apply 应用状态帧并（可选）写入订单完成证据基准，返回设备状态。
func r02Apply(t *testing.T, s *stateMessage, order *rcsv1.RobotOrder, withEvidence bool) *deviceState {
	t.Helper()
	d := testDevice(VersionVDA301)
	d.staleAfter = time.Hour
	if !applyState(d, s, time.Now()) {
		t.Fatalf("状态帧应被接受（用例前提）")
	}
	if withEvidence {
		d.mu.Lock()
		d.orderEvidence = orderEvidenceOf(order)
		d.mu.Unlock()
	}
	return d
}

// TestQ1ACCR0201MissingEvidenceStaysUnknown 验证完成证据缺失的四类负例与一条正例对照。
func TestQ1ACCR0201MissingEvidenceStaysUnknown(t *testing.T) {
	const orderKey = "ORD-R02-01"
	order := r02TwoNodeOrder(orderKey)
	ref := &rcsv1.ProtocolCommandRef{OrderId: orderKey, OrderUpdateId: protoUint32(0)}

	// ① 缺 nodeStates/edgeStates/lastNodeSequenceId：停车帧不得推断成功。
	t.Run("状态帧缺完成证据保持UNKNOWN", func(t *testing.T) {
		s := statePayload(VersionVDA301, orderKey, 0, 1)
		s.Timestamp = "2026-12-21T10:00:00.000Z"
		positionInitialized := true
		s.AgvPosition = pos{X: 5, Y: 1, MapId: "map-lab", PositionInitialized: &positionInitialized}
		s.LastNodeId = "C"
		d := r02Apply(t, s, order, true)
		if d.lastNodeSequenceID != nil || len(d.nodeStates) != 0 || len(d.edgeStates) != 0 {
			t.Fatalf("① 用例前提不成立：缺证据帧不得沿用旧证据（seq=%v nodes=%d edges=%d）",
				d.lastNodeSequenceID, len(d.nodeStates), len(d.edgeStates))
		}
		if st := inferOrderState(d, ref); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
			t.Errorf("① 行为错：缺 nodeStates/edgeStates/lastNodeSequenceId 只能判 UNKNOWN，实际 %v", st)
		}
	})

	// ② 命令引用未声明期望终点序号、适配器也没有订单证据：不得把“未声明”当 0。
	t.Run("未声明期望终点不得当作0", func(t *testing.T) {
		d := r02Apply(t, r02CompleteState(orderKey, 1), nil, false)
		if d.orderEvidence.has {
			t.Fatalf("② 用例前提不成立：不应有订单完成证据基准")
		}
		if ref.ExpectedLastNodeSequenceId != nil {
			t.Fatalf("② 用例前提不成立：命令引用不得声明期望终点序号")
		}
		if st := inferOrderState(d, ref); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
			t.Errorf("② 行为错：期望终点序号未声明时只能 UNKNOWN，实际 %v（把未声明当 0）", st)
		}
	})

	// ③ 订单期望终点序号为 2，但车端 lastNodeSequenceId=0：不得判成功。
	t.Run("车端序号未达期望终点保持UNKNOWN", func(t *testing.T) {
		s := r02CompleteState(orderKey, 1)
		zero := 0
		s.LastNodeSequenceId = &zero
		d := r02Apply(t, s, order, true)
		if d.orderEvidence.terminalSeq != 2 {
			t.Fatalf("③ 用例前提不成立：两节点订单期望终点序号应为 2，实际 %d",
				d.orderEvidence.terminalSeq)
		}
		if st := inferOrderState(d, ref); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
			t.Errorf("③ 行为错：lastNodeSequenceId=0 未达期望终点 2，只能 UNKNOWN，实际 %v", st)
		}
	})

	// ④ 动作状态 INITIALIZING：既不是 FINISHED 也不是终态失败，只能 UNKNOWN。
	t.Run("动作初始化中不得判成功", func(t *testing.T) {
		withAction := r02TwoNodeOrder(orderKey)
		withAction.Nodes[1].Actions = []*rcsv1.DeviceAction{{
			ActionId: "A-PICK-1", ActionType: "pick",
		}}
		s := r02CompleteState(orderKey, 1)
		s.ActionStates = []actionState{{
			ActionId: "A-PICK-1", ActionType: "pick", ActionStatus: "INITIALIZING",
		}}
		d := r02Apply(t, s, withAction, true)
		if st := inferActionState(d, "A-PICK-1"); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
			t.Errorf("④ 行为错：INITIALIZING 动作只能推断 UNKNOWN，实际 %v", st)
		}
		if st := inferOrderState(d, ref); st == rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
			t.Errorf("④ 行为错：动作仍在初始化时订单不得判 SUCCEEDED，实际 %v", st)
		}
	})

	// 正例对照：证据齐备（到达终点、序号达标、边已释放、停车、位姿新鲜）必须判成功。
	t.Run("证据齐备判成功", func(t *testing.T) {
		d := r02Apply(t, r02CompleteState(orderKey, 1), order, true)
		if st := inferOrderState(d, ref); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
			t.Errorf("正例 证据缺失判定过严：证据齐备时应 SUCCEEDED，实际 %v", st)
		}
	})
}
