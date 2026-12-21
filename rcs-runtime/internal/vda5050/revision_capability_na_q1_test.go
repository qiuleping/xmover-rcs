package vda5050

// Q1 地图版本证据的三条判定分支（R02/ACC-R02-03，23Q0 §11.6；架构 2026-12-21 终审口径）：
//  1. 车型 profile 声明不支持（fallback 车型）→ 能力 N/A：`MAP_REVISION_CAPABILITY_NA`；
//  2. 车型支持（LOAD_CONFIRM/TTL=0）但车端当前未声明 `maps[]` → 证据缺失：
//     `MAP_REVISION_NOT_DECLARED`；
//  3. 车端声明同 mapId 的同版本 → 允许成功。
//
// 前两条必须 `EXECUTION_UNKNOWN`，任何情况下都不得判 SUCCEEDED。能力 N/A 与证据缺失
// 是两个不同业务码，不得互相冒充（架构终审明确要求拆分）。

import (
	"testing"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestOrderMapRevisionEvidenceVerdicts 断言三条分支的状态与业务码互不串用。
func TestOrderMapRevisionEvidenceVerdicts(t *testing.T) {
	const (
		orderID = "ORD-CAP-NA"
		mapID   = "map-lab"
		hash    = "a1b2c3d4e5f60718" // 16 位十六进制内容哈希夹具（23P0 §0.6）
	)
	// build 构造“其余完成证据齐备”的设备状态；deviceRevision 为空表示车端未声明 maps[]。
	build := func(deviceRevision string, supported bool) *deviceState {
		order := &rcsv1.RobotOrder{
			RobotOrderKey: orderID, UpdateIndex: 0, MapRevision: hash,
			Nodes: []*rcsv1.RouteNode{
				{NodeId: "A", Pose: &rcsv1.Pose{MapId: mapID, FrameId: "A", XM: 1, YM: 1}},
				{NodeId: "C", Pose: &rcsv1.Pose{MapId: mapID, FrameId: "C", XM: 5, YM: 1}},
			},
			Edges: []*rcsv1.RouteEdge{{EdgeId: "E-AC", StartNodeId: "A", EndNodeId: "C"}},
		}
		d := testDevice(VersionVDA301)
		// testDevice 默认按生产注入的能力位（支持 + LOAD_CONFIRM + TTL=0）；
		// 能力 N/A 分支显式改为“车型不支持”（等价 fallback 车型 profile）。
		d.mapRevisionSupported = supported
		d.staleAfter = time.Hour
		trueVal := true
		seq := 2
		s := statePayload("3.0.1", orderID, 0, 1)
		s.Timestamp = "2026-12-21T10:00:00.000Z"
		s.AgvPosition = pos{X: 5, Y: 1, MapId: mapID, PositionInitialized: &trueVal}
		s.LastNodeId = "C"
		s.LastNodeSequenceId = &seq
		s.NodeStates = []nodeState{{NodeId: "A", Released: true},
			{NodeId: "C", SequenceId: 2, Released: true}}
		s.EdgeStates = []edgeState{{EdgeId: "E-AC", SequenceId: 1, Released: true}}
		if deviceRevision != "" {
			s.Maps = []mapRef{{MapId: mapID, MapVersion: deviceRevision}}
		}
		if !applyState(d, s, time.Now()) {
			t.Fatalf("状态应接受（车端地图版本 %q，能力 %v）", deviceRevision, supported)
		}
		d.mu.Lock()
		d.orderEvidence = orderEvidenceOf(order)
		d.mu.Unlock()
		return d
	}
	ref := &rcsv1.ProtocolCommandRef{OrderId: orderID, OrderUpdateId: protoUint32(0)}
	has := func(d *deviceState, code string) bool {
		return hasFaultCode(buildSnapshot(d).GetFaults(), code)
	}

	// 分支 1：车型 profile 不支持 → 能力 N/A（不得记“证据缺失”）。
	na := build("", false)
	if st := inferOrderState(na, ref); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("车型不支持地图版本时完成判定必须 UNKNOWN，got %v", st)
	}
	if !has(na, "MAP_REVISION_CAPABILITY_NA") {
		t.Errorf("车型不支持应记 MAP_REVISION_CAPABILITY_NA，got %+v",
			buildSnapshot(na).GetFaults())
	}
	if has(na, "MAP_REVISION_NOT_DECLARED") {
		t.Errorf("车型不支持不得记为“车端未声明”证据，got %+v",
			buildSnapshot(na).GetFaults())
	}
	if has(na, "MAP_REVISION_MISMATCH") {
		t.Errorf("能力 N/A 不得误记版本不一致，got %+v", buildSnapshot(na).GetFaults())
	}

	// 分支 2：车型支持但车端未声明 maps[] → 证据缺失（不得记能力 N/A）。
	notDeclared := build("", true)
	if st := inferOrderState(notDeclared, ref); st != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Errorf("车型支持但车端未声明 maps[] 时必须 UNKNOWN，got %v", st)
	}
	if !has(notDeclared, "MAP_REVISION_NOT_DECLARED") {
		t.Errorf("应记 MAP_REVISION_NOT_DECLARED，got %+v",
			buildSnapshot(notDeclared).GetFaults())
	}
	if has(notDeclared, "MAP_REVISION_CAPABILITY_NA") {
		t.Errorf("车型支持时不得把证据缺失记成能力 N/A，got %+v",
			buildSnapshot(notDeclared).GetFaults())
	}

	// 分支 3：车型支持且车端声明同版本 → 允许成功，且不得出现任一缺口码。
	ok := build(hash, true)
	if st := inferOrderState(ok, ref); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Errorf("车端声明同版本且证据齐备应 SUCCEEDED，got %v", st)
	}
	for _, code := range []string{"MAP_REVISION_CAPABILITY_NA", "MAP_REVISION_NOT_DECLARED",
		"MAP_REVISION_MISMATCH"} {
		if has(ok, code) {
			t.Errorf("版本匹配时不得记 %s，got %+v", code, buildSnapshot(ok).GetFaults())
		}
	}
}
