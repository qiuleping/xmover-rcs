package vda5050

// Q1 订单契约站点开关（orderContractMode）适配器侧用例：
//   - 外发订单缺契约字段（授权段/目标位姿/释放边界）时必须被识别；
//   - enforce 拒绝外发（REJECTED_BEFORE_SEND + ORDER_CONTRACT_VIOLATION），零发布；
//   - observe 只记“本应拒绝”台账，不改变外发结果；
//   - 许可有效期（PermittedUntil）已过时零发布（R08）；
//   - 许可缺 permittedUntil 时零发布（R08 fail-closed，PERMIT_WINDOW_MISSING）。
//
// 断言依据：23Q0 §3（站点开关语义）、23P0 ACC-R08-04（许可窗口）。

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// stubPermitClient 返回固定许可，供适配器发令路径的单测使用。
type stubPermitClient struct {
	until *timestamppb.Timestamp
}

func (c *stubPermitClient) CheckCommandPermit(context.Context,
	*rcsv1.CheckCommandPermitRequest, ...grpc.CallOption) (*rcsv1.CheckCommandPermitReply, error) {
	return &rcsv1.CheckCommandPermitReply{
		PermittedUntil:        c.until,
		LastConfirmedSequence: protoUint32(0),
	}, nil
}

// contractTestRequest 构造带一个点动作的类型化订单请求。
func contractTestRequest(order *rcsv1.RobotOrder) *rcsv1.SendCommandRequest {
	return &rcsv1.SendCommandRequest{
		Context:   &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R1"},
		Target:    &rcsv1.DeviceSession{DeviceId: "AGV-1"},
		CommandId: "CMD-1",
		AttemptNo: 1,
		Payload:   &rcsv1.SendCommandRequest_RobotOrder{RobotOrder: order},
	}
}

// TestOrderContractViolations 校验契约字段识别：缺授权段/目标位姿/释放边界。
func TestOrderContractViolations(t *testing.T) {
	nodes, edges := orderTestNodes("A", "B")
	if got := orderContractViolations(&rcsv1.RobotOrder{Nodes: nodes, Edges: edges}); len(got) != 3 {
		t.Errorf("缺三项契约字段应报 3 条违例，实际 %v", got)
	}
	full := &rcsv1.RobotOrder{
		RobotOrderKey: "RK", Nodes: nodes, Edges: edges,
		ReleasedThroughSequence: protoUint32(2),
		TargetPose:              &rcsv1.Pose{MapId: "map-lab", FrameId: "B", XM: 5, YM: 6},
		AuthorizedSegments: []*rcsv1.AuthorizedSegment{{
			SegmentId: "SEG-1", EntryNodeId: "A", ExitNodeId: "B", ToSequence: 2,
			ResourceIds: []string{"R1"},
		}},
	}
	if got := orderContractViolations(full); len(got) != 0 {
		t.Errorf("完整订单不应有违例，实际 %v", got)
	}
	// 空订单（基础动作）不参与契约校验。
	if got := orderContractViolations(&rcsv1.RobotOrder{RobotOrderKey: "basic"}); len(got) != 0 {
		t.Errorf("基础订单不应参与契约校验，实际 %v", got)
	}
}

// TestOrderContractEnforceRejectsPublish enforce 模式：契约字段缺失即拒绝外发。
func TestOrderContractEnforceRejectsPublish(t *testing.T) {
	cfg := Config{SiteID: "site-a", Namespace: "ns",
		OrderContractMode: OrderContractEnforce,
		Vehicles: []VehicleConfig{{ID: "AGV-1", Protocol: VersionVDA210,
			SupportsTypedOrder: true}}}
	s := NewServiceWithPermit(cfg, nil, &stubPermitClient{
		until: timestamppb.New(time.Now().Add(time.Minute)),
	})
	nodes, edges := orderTestNodes("A", "B")
	rep, err := s.SendCommand(context.Background(),
		contractTestRequest(&rcsv1.RobotOrder{Nodes: nodes, Edges: edges}))
	if err != nil {
		t.Fatalf("enforce 拒绝应返回拒绝回复而非错误: %v", err)
	}
	if rep.GetDisposition() != rcsv1.SendCommandReply_REJECTED_BEFORE_SEND {
		t.Fatalf("enforce 必须零外发（REJECTED_BEFORE_SEND），实际 %v", rep.GetDisposition())
	}
	if rep.GetReason().GetCode() != "ORDER_CONTRACT_VIOLATION" {
		t.Errorf("拒绝码应为 ORDER_CONTRACT_VIOLATION，实际 %q", rep.GetReason().GetCode())
	}
	// 台账必须可查（随快照上报给核心）。
	d := s.device("AGV-1")
	if d == nil || len(d.contractNotes) == 0 {
		t.Fatalf("enforce 拒绝必须留下契约台账")
	}
	if code := d.contractNotes[len(d.contractNotes)-1].GetCode(); code != "ORDER_CONTRACT_REJECTED" {
		t.Errorf("台账码应为 ORDER_CONTRACT_REJECTED，实际 %q", code)
	}
}

// TestOrderContractObserveRecordsWouldReject observe 模式：只记“本应拒绝”台账。
func TestOrderContractObserveRecordsWouldReject(t *testing.T) {
	cfg := Config{SiteID: "site-a", Namespace: "ns",
		OrderContractMode: OrderContractObserve,
		Vehicles: []VehicleConfig{{ID: "AGV-1", Protocol: VersionVDA210,
			SupportsTypedOrder: true}}}
	s := NewServiceWithPermit(cfg, nil, &stubPermitClient{
		until: timestamppb.New(time.Now().Add(time.Minute)),
	})
	d := s.device("AGV-1")
	nodes, edges := orderTestNodes("A", "B")
	s.noteContractViolation(d, "CMD-1",
		orderContractViolations(&rcsv1.RobotOrder{Nodes: nodes, Edges: edges}), "would_reject")
	if len(d.contractNotes) != 1 {
		t.Fatalf("observe 必须留下“本应拒绝”台账，实际 %d 条", len(d.contractNotes))
	}
	if code := d.contractNotes[0].GetCode(); code != "ORDER_CONTRACT_WOULD_REJECT" {
		t.Errorf("台账码应为 ORDER_CONTRACT_WOULD_REJECT，实际 %q", code)
	}
	snap := buildSnapshot(d)
	found := false
	for _, issue := range snap.GetFaults() {
		if issue.GetCode() == "ORDER_CONTRACT_WOULD_REJECT" {
			found = true
		}
	}
	if !found {
		t.Errorf("“本应拒绝”台账必须随快照上报核心")
	}
}

// TestPermitWindowMissingRejectsPublish 许可缺 permittedUntil 时零外发（R08 fail-closed）：
// 缺字段不等于“无限窗口”，必走 REJECTED_BEFORE_SEND + PERMIT_WINDOW_MISSING 并留台账。
func TestPermitWindowMissingRejectsPublish(t *testing.T) {
	cfg := Config{SiteID: "site-a", Namespace: "ns",
		Vehicles: []VehicleConfig{{ID: "AGV-1", Protocol: VersionVDA210,
			SupportsTypedOrder: true}}}
	s := NewServiceWithPermit(cfg, nil, &stubPermitClient{})
	nodes, edges := orderTestNodes("A", "B")
	rep, err := s.SendCommand(context.Background(),
		contractTestRequest(&rcsv1.RobotOrder{RobotOrderKey: "RK", Nodes: nodes, Edges: edges}))
	if err != nil {
		t.Fatalf("许可缺窗口应返回拒绝回复而非错误: %v", err)
	}
	if rep.GetDisposition() != rcsv1.SendCommandReply_REJECTED_BEFORE_SEND {
		t.Fatalf("缺 permittedUntil 必须零外发（REJECTED_BEFORE_SEND），实际 %v", rep.GetDisposition())
	}
	if code := rep.GetReason().GetCode(); code != "PERMIT_WINDOW_MISSING" {
		t.Errorf("拒绝码应为 PERMIT_WINDOW_MISSING，实际 %q", code)
	}
	d := s.device("AGV-1")
	if d == nil || len(d.contractNotes) == 0 {
		t.Fatalf("缺许可窗口必须留下 rejected 台账")
	}
	last := d.contractNotes[len(d.contractNotes)-1]
	if last.GetCode() != "ORDER_CONTRACT_REJECTED" || last.GetMessage() != "PERMIT_WINDOW_MISSING" {
		t.Errorf("台账应为 order_contract/rejected + PERMIT_WINDOW_MISSING，实际 %q/%q",
			last.GetCode(), last.GetMessage())
	}
	if d.sentOrder.has {
		t.Errorf("拒绝外发不得登记已发送订单")
	}
}

// TestPermitWindowExpiredRejectsPublish 许可窗口已过时零外发（R08）。
func TestPermitWindowExpiredRejectsPublish(t *testing.T) {
	cfg := Config{SiteID: "site-a", Namespace: "ns",
		Vehicles: []VehicleConfig{{ID: "AGV-1", Protocol: VersionVDA210,
			SupportsTypedOrder: true}}}
	s := NewServiceWithPermit(cfg, nil, &stubPermitClient{
		until: timestamppb.New(time.Now().Add(-time.Second)),
	})
	nodes, edges := orderTestNodes("A", "B")
	rep, err := s.SendCommand(context.Background(),
		contractTestRequest(&rcsv1.RobotOrder{Nodes: nodes, Edges: edges}))
	if err != nil {
		t.Fatalf("许可过期应返回拒绝回复而非错误: %v", err)
	}
	if rep.GetDisposition() != rcsv1.SendCommandReply_REJECTED_BEFORE_SEND ||
		rep.GetReason().GetCode() != "PERMIT_EXPIRED" {
		t.Errorf("许可过期必须零外发并报 PERMIT_EXPIRED，实际 %+v", rep)
	}
}

// TestOrderContractObserveStillRejectsUnsafePose observe 模式下安全前置仍拒绝：
// 空授权段与不可用 targetPose（缺地图/全零坐标）两种模式都必须
// REJECTED_BEFORE_SEND；只有释放边界缺失属兼容性收紧，observe 下可继续。
func TestOrderContractObserveStillRejectsUnsafePose(t *testing.T) {
	cfg := Config{SiteID: "site-a", Namespace: "ns",
		OrderContractMode: OrderContractObserve,
		Vehicles: []VehicleConfig{{ID: "AGV-1", Protocol: VersionVDA210,
			SupportsTypedOrder: true}}}
	s := NewServiceWithPermit(cfg, nil, &stubPermitClient{
		until: timestamppb.New(time.Now().Add(time.Minute)),
	})
	nodes, edges := orderTestNodes("A", "B")
	segments := []*rcsv1.AuthorizedSegment{{
		SegmentId: "SEG-1", EntryNodeId: "A", ExitNodeId: "B", ToSequence: 2,
		ResourceIds: []string{"R1"},
	}}
	for name, order := range map[string]*rcsv1.RobotOrder{
		"target_pose_zero": {
			RobotOrderKey: "RK", Nodes: nodes, Edges: edges,
			ReleasedThroughSequence: protoUint32(2),
			TargetPose:              &rcsv1.Pose{MapId: "map-lab", FrameId: "B"},
			AuthorizedSegments:      segments,
		},
		"authorized_segments_empty": {
			RobotOrderKey: "RK", Nodes: nodes, Edges: edges,
			ReleasedThroughSequence: protoUint32(2),
			TargetPose:              &rcsv1.Pose{MapId: "map-lab", FrameId: "B", XM: 5, YM: 6},
		},
	} {
		t.Run(name, func(t *testing.T) {
			rep, err := s.SendCommand(context.Background(), contractTestRequest(order))
			if err != nil {
				t.Fatalf("observe 安全前置拒绝应返回拒绝回复而非错误: %v", err)
			}
			if rep.GetDisposition() != rcsv1.SendCommandReply_REJECTED_BEFORE_SEND {
				t.Fatalf("observe 模式安全前置也必须零外发，实际 %v", rep.GetDisposition())
			}
			if rep.GetReason().GetCode() != "ORDER_CONTRACT_VIOLATION" {
				t.Errorf("拒绝码应为 ORDER_CONTRACT_VIOLATION，实际 %q", rep.GetReason().GetCode())
			}
			d := s.device("AGV-1")
			if d == nil || len(d.contractNotes) == 0 {
				t.Fatalf("安全前置拒绝必须留台账")
			}
			if code := d.contractNotes[len(d.contractNotes)-1].GetCode(); code != "ORDER_CONTRACT_REJECTED" {
				t.Errorf("安全前置必须记 rejected 台账，实际 %q", code)
			}
		})
	}
	// 兼容性收紧项不因 observe 而变成致命。
	if orderContractFatal("RELEASE_BOUNDARY_MISSING") {
		t.Errorf("释放边界缺失属兼容性收紧，不应判致死")
	}
}
