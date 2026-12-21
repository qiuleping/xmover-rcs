package integration

// ACC-R02-S3（地图版本：mapId + mapRevision 同版本才可判段成功）帧级时序补齐。
// 本文件只补测试，不改业务实现。
//
// 断言依据：rcs-architecture/23P0验收断言清单R02-R05-R08.md ACC-R02-S3 明细；
// 安全不变量 I11（成功判定要求车端 mapId + mapRevision 与订单一致）。
//
// 时序口径（与明细“第一帧不得判段成功、第二帧才可判段成功”逐条对应）：
//   - 订单声明 mapRevision=a1b2c3d4e5f60718（16 位小写十六进制内容哈希），
//     段 N1→N2（expectedLastNodeSequenceId=2，边 E1 已释放）；
//   - 第一帧：其余完成证据齐备（driving=false、lastNodeSequenceId=2、edgeStates 已释放、
//     停在终点 N2），但车端 maps[] 声明同图**旧版** 0f1e2d3c4b5a6978；
//   - 第二帧：同一段连续上报，证据相同、maps[] 改为 a1b2c3d4e5f60718。
//
// 断言顺序敏感：先旧后新。旧帧必须保持 UNKNOWN 且证据点名版本不符
// （MAP_REVISION_MISMATCH 出现在快照 faults 中），新帧才判 SUCCEEDED。
// 若实现“只看 mapId/driving/节点到达就判成功”，第一帧断言即变红。

import (
	"context"
	"testing"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// q1s3Frame 构造“其余完成证据齐备、仅地图版本不同”的状态帧。
func q1s3Frame(headerID int, orderKey, mapID, revision string,
	lastSeq int) map[string]any {
	trueVal := true
	return map[string]any{
		"headerId":           headerID,
		"timestamp":          time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"version":            "2.1.0",
		"orderId":            orderKey,
		"orderUpdateId":      0,
		"driving":            false,
		"operatingMode":      "AUTOMATIC",
		"lastNodeId":         "N2",
		"lastNodeSequenceId": lastSeq,
		"agvPosition": map[string]any{
			"x": 5, "y": 1, "theta": 0, "mapId": mapID,
			"positionInitialized": trueVal,
		},
		"nodeStates": []any{
			map[string]any{"nodeId": "N1", "sequenceId": 0,
				"released": true, "nodePosition": map[string]any{"x": 1, "y": 1, "mapId": mapID}},
			map[string]any{"nodeId": "N2", "sequenceId": 2,
				"released": true, "nodePosition": map[string]any{"x": 5, "y": 1, "mapId": mapID}},
		},
		"edgeStates": []any{
			map[string]any{"edgeId": "E1", "sequenceId": 1, "released": true},
		},
		"maps": []any{
			map[string]any{"mapId": mapID, "mapVersion": revision},
		},
	}
}

// TestQ1ACCR02S3FrameTimingRevisionMismatch —— 同段两帧连续上报，旧版本帧不得判成功，
// 新版本帧才判成功；证据点名版本不符。
func TestQ1ACCR02S3FrameTimingRevisionMismatch(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	client := startVdaServer(t, broker, "site-a", []string{"AGV-21:2.1.0"})

	const (
		orderKey = "RO-DEPTH-R02S3-s1"
		mapID    = "map-sim"
		newHash  = "a1b2c3d4e5f60718" // 订单声明版本（当前激活内容哈希）
		oldHash  = "0f1e2d3c4b5a6978" // 同图旧版（车端第一帧上报）
	)
	order := &rcsv1.RobotOrder{
		RobotOrderKey: orderKey, UpdateIndex: 0, MapRevision: newHash,
		StartSequence:           uint32Ptr(0),
		ReleasedThroughSequence: uint32Ptr(2),
		Nodes: []*rcsv1.RouteNode{
			{NodeId: "N1",
				Pose: &rcsv1.Pose{MapId: mapID, FrameId: "N1", XM: 1, YM: 1, MapRevision: newHash}},
			{NodeId: "N2",
				Pose: &rcsv1.Pose{MapId: mapID, FrameId: "N2", XM: 5, YM: 1, MapRevision: newHash}},
		},
		Edges: []*rcsv1.RouteEdge{{EdgeId: "E1", StartNodeId: "N1", EndNodeId: "N2"}},
		AuthorizedSegments: []*rcsv1.AuthorizedSegment{{
			SegmentId: "SEG-E1", FromSequence: 0, ToSequence: 2,
			EntryNodeId: "N1", ExitNodeId: "N2",
		}},
		TargetPose: &rcsv1.Pose{MapId: mapID, FrameId: "N2", XM: 5, YM: 1, MapRevision: newHash},
	}
	rep, err := client.SendCommand(ctx, robotOrderReq("site-a", "AGV-21", "CMD-R02S3", 1, order))
	if err != nil {
		t.Fatalf("R02-S3：订单下发失败: %v", err)
	}
	if rep.GetDisposition() != rcsv1.SendCommandReply_ATTEMPTED {
		t.Fatalf("R02-S3：订单应在下发前通过契约与版本能力门禁，实际 %v（%s）",
			rep.GetDisposition(), rep.GetReason().GetMessage())
	}
	query := func() *rcsv1.QueryExecutionReply {
		q, qerr := client.QueryExecution(ctx, &rcsv1.QueryExecutionRequest{
			Context:   vdaDeviceCtx("site-a"),
			Target:    &rcsv1.DeviceSession{DeviceId: "AGV-21"},
			CommandId: "CMD-R02S3",
		})
		if qerr != nil {
			t.Fatalf("R02-S3：查询执行证据失败: %v", qerr)
		}
		return q
	}

	// ---- 第一帧：其余证据齐备，但车端声明旧版 hash ----
	vdaState(t, broker, "rcs/sim", "AGV-21", "2.1.0", q1s3Frame(1, orderKey, mapID, oldHash, 2))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if q := query(); q.GetSnapshot().GetPose().GetXM() == 5 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	first := query()
	if st := first.GetEvidence().GetState(); st == rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("R02-S3：旧版本帧（%s）不得判段成功，实际 SUCCEEDED", oldHash)
	} else if st != rcsv1.ExecutionState_EXECUTION_UNKNOWN &&
		st != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Errorf("R02-S3：旧版本帧应保持 RUNNING/UNKNOWN，实际 %v", st)
	}
	mismatch := false
	for _, f := range first.GetSnapshot().GetFaults() {
		if f.GetCode() == "MAP_REVISION_MISMATCH" {
			mismatch = true
		}
	}
	if !mismatch {
		t.Errorf("R02-S3：旧版本帧的证据必须点名版本不符（MAP_REVISION_MISMATCH），实际 %+v",
			first.GetSnapshot().GetFaults())
	}
	// 版本不一致期间订单证据不得推进为成功：协议引用仍是本段订单，状态不是终态。
	if got := first.GetEvidence().GetProtocolRef().GetOrderId(); got != orderKey {
		t.Errorf("R02-S3：执行证据应定位到本段订单 %s，实际 %q", orderKey, got)
	}

	// ---- 第二帧：同段连续上报，maps[] 改为订单声明版本 ----
	vdaState(t, broker, "rcs/sim", "AGV-21", "2.1.0", q1s3Frame(2, orderKey, mapID, newHash, 2))
	for time.Now().Before(deadline.Add(5 * time.Second)) {
		if query().GetEvidence().GetState() == rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("R02-S3：同版本帧（%s）应判段成功，实际 %v", newHash,
		query().GetEvidence().GetState())
}
