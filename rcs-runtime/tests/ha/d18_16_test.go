package hatest

// D18-16（A10/A15）旧代次、更大代次与缺失代次调用 11 个关键 RPC：
// 统一 STALE_EPOCH（缺失且 enforce 时 INVALID_ARGUMENT），且无业务写入、
// 无发令、无 Outbox 领取、无激活切换（20 §3.3、§3.4）。
//
// 覆盖的 11 个入口：SubmitTask、SubmitBatch、ControlTask、ClaimEvents、
// RecordDelivery、StartDeviceSession、CheckCommandPermit、ReportControlEvent、
// ReportDeviceState、ActivateRelease、GetActivationStatus。

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// staleRPC 是一个待验证的入口调用。
type staleRPC struct {
	name string
	call func(requestID string, ep *uint64) error
}

// rpcCalls 构造 11 个入口的调用闭包；请求体均为合法形状，确保失败原因只能是代次。
func rpcCalls(h *harness) []staleRPC {
	ctx := context.Background()
	return []staleRPC{
		{"SubmitTask", func(id string, ep *uint64) error {
			_, err := h.task.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
				Context: h.reqCtx(id, ep), Task: taskSpec("T-" + id),
			})
			return err
		}},
		{"SubmitBatch", func(id string, ep *uint64) error {
			_, err := h.task.SubmitBatch(ctx, &rcsv1.SubmitBatchRequest{
				Context: h.reqCtx(id, ep), ExternalBatchId: "B-" + id,
				Tasks: []*rcsv1.TaskSpec{taskSpec("T-" + id)},
			})
			return err
		}},
		{"ControlTask", func(id string, ep *uint64) error {
			_, err := h.task.ControlTask(ctx, &rcsv1.ControlTaskRequest{
				Context: h.reqCtx(id, ep), TaskId: "task-" + id,
				OperationId: "op-" + id, Action: rcsv1.ControlTaskRequest_CANCEL,
				Reason: "D18-16 代次拒绝",
			})
			return err
		}},
		{"ClaimEvents", func(id string, ep *uint64) error {
			_, err := h.callback.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
				Context: h.reqCtx(id, ep), ClaimId: "claim-" + id, WorkerId: "w-1",
				DestinationId: h.siteID, Limit: 10,
			})
			return err
		}},
		{"RecordDelivery", func(id string, ep *uint64) error {
			_, err := h.callback.RecordDelivery(ctx, &rcsv1.RecordDeliveryRequest{
				Context: h.reqCtx(id, ep), WorkerId: "w-1", EventId: "evt-" + id,
				LeaseToken: "token-" + id, Outcome: rcsv1.RecordDeliveryRequest_ACKNOWLEDGED,
			})
			return err
		}},
		{"StartDeviceSession", func(id string, ep *uint64) error {
			_, err := h.device.StartDeviceSession(ctx, &rcsv1.StartDeviceSessionRequest{
				Context: h.reqCtx(id, ep), DeviceId: "AGV-1", ConnectionId: "conn-" + id,
			})
			return err
		}},
		{"CheckCommandPermit", func(id string, ep *uint64) error {
			_, err := h.device.CheckCommandPermit(ctx, &rcsv1.CheckCommandPermitRequest{
				Context:   h.reqCtx(id, ep),
				Target:    &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
				CommandId: "cmd-" + id, AttemptNo: 1,
			})
			return err
		}},
		{"ReportControlEvent", func(id string, ep *uint64) error {
			_, err := h.device.ReportControlEvent(ctx, &rcsv1.ReportControlEventRequest{
				Context: h.reqCtx(id, ep),
				Session: &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
				EventId: "evt-" + id, ControlSeq: 1,
				Evidence: &rcsv1.ReportControlEventRequest_Execution{
					Execution: &rcsv1.ExecutionEvidence{
						CommandId: "cmd-" + id, State: rcsv1.ExecutionState_EXECUTION_RUNNING,
					},
				},
			})
			return err
		}},
		{"ReportDeviceState", func(id string, ep *uint64) error {
			_, err := h.device.ReportDeviceState(ctx, &rcsv1.ReportDeviceStateRequest{
				Context: h.reqCtx(id, ep), FullSnapshot: true,
				Snapshot: &rcsv1.DeviceSnapshot{
					Session:     &rcsv1.DeviceSession{DeviceId: "AGV-1", SessionGeneration: 1},
					SnapshotSeq: 1,
				},
			})
			return err
		}},
		{"ActivateRelease", func(id string, ep *uint64) error {
			_, err := h.release.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
				Context: h.reqCtx(id, ep), ActivationId: "act-" + id, ReleaseId: "rel-" + id,
				Manifest: &rcsv1.ArtifactRef{
					ArtifactId: "art-" + id, Sha256: bytes.Repeat([]byte{1}, 32), SizeBytes: 1,
				},
				RequestedBy: &rcsv1.BusinessActor{PrincipalId: "map-svc"},
			})
			return err
		}},
		{"GetActivationStatus", func(id string, ep *uint64) error {
			_, err := h.release.GetActivationStatus(ctx, &rcsv1.GetActivationStatusRequest{
				Context: h.reqCtx(id, ep), ActivationId: "act-" + id,
			})
			return err
		}},
	}
}

// TestD18_16StaleEpochRejected 验证三种代次异常在所有关键入口统一拒绝且零业务写入。
func TestD18_16StaleEpochRejected(t *testing.T) {
	h := newHarness(t, "site-d18-16", "boot-a")
	ctx := context.Background()
	// 注入：timeline 1 分配代次 1，晋升到 timeline 2 后当前代次为 2。
	for _, timeline := range []uint64{1, 2} {
		if _, err := h.store.EnsureSiteEpoch(ctx, h.siteID, core.EpochEvidence{
			SystemIdentifier: "sys-d18-16", TimelineID: timeline,
		}); err != nil {
			t.Fatalf("分配 timeline %d 代次失败: %v", timeline, err)
		}
	}
	if cur, _, err := h.store.CurrentSiteEpoch(ctx, h.siteID); err != nil || cur != 2 {
		t.Fatalf("当前代次应为 2，实际 %d err=%v", cur, err)
	}

	// 业务表基线：任何代次拒绝都不得写入这些表。审计与门禁台账是拒绝/策略证据，
	// 不纳入「零业务写入」口径（enforce 切换本身会写 ha.epoch.policy 审计）。
	tables := []string{
		"rcs_core.external_tasks", "rcs_core.tasks", "rcs_core.batches",
		"rcs_core.outbox", "rcs_core.device_sessions", "rcs_core.device_states",
		"rcs_core.control_events", "rcs_core.send_attempts", "rcs_core.command_intents",
		"rcs_core.activations",
	}
	base := make(map[string]int, len(tables))
	for _, table := range tables {
		base[table] = h.countRows(t, table)
	}
	gateBase := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.ha_gate_events WHERE site_id=$1`, h.siteID)

	calls := rpcCalls(h)
	cases := []struct {
		key   string
		ep    *uint64
		code  codes.Code
		want  string
		setup func()
	}{
		{key: "old", ep: epoch(1), code: codes.FailedPrecondition, want: "STALE_EPOCH"},
		{key: "future", ep: epoch(3), code: codes.FailedPrecondition, want: "STALE_EPOCH"},
		{
			key: "missing-enforce", ep: nil, code: codes.InvalidArgument, want: "INVALID_ARGUMENT",
			setup: func() {
				if err := h.store.SetEpochEnforcement(ctx, h.siteID,
					"enforce", "test", "D18-16 缺失代次", ""); err != nil {
					t.Fatalf("切换 enforce 失败: %v", err)
				}
			},
		},
	}
	for _, c := range cases {
		if c.setup != nil {
			c.setup()
		}
		for _, call := range calls {
			requestID := "d18-16-" + c.key + "-" + call.name
			err := call.call(requestID, c.ep)
			if err == nil {
				t.Fatalf("%s/%s 应被拒绝，实际成功", c.key, call.name)
			}
			if got := status.Code(err); got != c.code {
				t.Fatalf("%s/%s 期望 %v，实际 %v（%v）", c.key, call.name, c.code, got, err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%s/%s 期望错误含 %s，实际 %v", c.key, call.name, c.want, err)
			}
		}
		// 拒绝后业务表零变化（门禁台账除外，它是拒绝证据）。
		for _, table := range tables {
			if got := h.countRows(t, table); got != base[table] {
				t.Fatalf("%s 阶段后 %s 行数 %d，期望 %d（不得有业务写入）",
					c.key, table, got, base[table])
			}
		}
	}
	// 每次拒绝都写门禁台账（可审计、可追责）。
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.ha_gate_events WHERE site_id=$1 AND gate='site-epoch'
		 AND decision='deny'`, h.siteID); n < len(calls)*len(cases) {
		t.Fatalf("代次拒绝应逐次写门禁台账，实际 %d 条", n)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.ha_gate_events WHERE site_id=$1`, h.siteID); n <= gateBase {
		t.Fatal("代次拒绝后门禁台账应增长")
	}
}
