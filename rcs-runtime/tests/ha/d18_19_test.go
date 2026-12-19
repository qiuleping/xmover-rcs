package hatest

// D18-19（A10）接管中设备重连/旧会话上报：旧会话只作诊断，新会话建立基线，
// 不因换会话释放资源。判定证据：会话记录、状态快照、实占行（20 §5.2）。
// 旧 Broker 隔离需要真实 Mosquitto 双 Broker/ACL 与保留消息核对，属现场演练，
// 不在本进程内用例覆盖范围。

import (
	"context"
	"testing"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestD18_19DeviceReconnectOldSession 验证换会话后旧上报无法推进业务。
func TestD18_19DeviceReconnectOldSession(t *testing.T) {
	h := newHarness(t, "site-d18-19", "boot-a")
	h.activate(t)
	ctx := context.Background()
	ep := epoch(1)
	const deviceID = "AGV-1"

	// 前置：首代会话与全量基线快照；资源被该设备实占（版本 5）。
	first, err := h.startSession(ctx, deviceID, "conn-1", 0, ep)
	if err != nil {
		t.Fatalf("首代会话登记失败: %v", err)
	}
	if first.GetSessionGeneration() != 1 {
		t.Fatalf("首代会话代次应为 1，实际 %d", first.GetSessionGeneration())
	}
	if err := h.reportState(ctx, deviceID, 1, 1, true, ep); err != nil {
		t.Fatalf("首代全量快照应成功: %v", err)
	}
	h.exec(t,
		`INSERT INTO rcs_core.device_occupancy
		 (site_id, physical_resource_id, device_id, occupancy, authorization_version, observed_at)
		 VALUES ($1,'R-D18-19',$2,'occupied',5,now())`, h.siteID, deviceID)

	// 注入：设备重连，新连接登记为第 2 代会话。
	second, err := h.startSession(ctx, deviceID, "conn-2", 0, ep)
	if err != nil {
		t.Fatalf("新连接会话登记失败: %v", err)
	}
	if second.GetSessionGeneration() != 2 {
		t.Fatalf("新连接应取得会话代次 2，实际 %d", second.GetSessionGeneration())
	}
	// 旧会话不能通过携带旧期望代次「推进」出新会话。
	if _, err := h.startSession(ctx, deviceID, "conn-3", 1, ep); err == nil {
		t.Fatal("旧期望代次登记新连接应拒绝")
	}

	// 期望行为 1：旧会话状态快照与控制事件只作诊断，被 STALE_SESSION 拒绝。
	requireErrContains(t, h.reportState(ctx, deviceID, 1, 2, true, ep), "STALE_SESSION")
	_, err = h.reportExecution(ctx, deviceID, 1, 1, "evt-old-session", &rcsv1.ExecutionEvidence{
		CommandId: "cmd-d18-19", State: rcsv1.ExecutionState_EXECUTION_SUCCEEDED,
	}, ep)
	requireErrContains(t, err, "STALE_SESSION")
	if n := h.countRows(t, "rcs_core.control_events"); n != 0 {
		t.Fatalf("旧会话控制事件不得落库，实际 %d 条", n)
	}

	// 期望行为 2：新会话建立新基线（快照序号继续单调，不因换会话回退）。
	if err := h.reportState(ctx, deviceID, 2, 2, true, ep); err != nil {
		t.Fatalf("新会话全量快照应成功: %v", err)
	}
	gen := h.scalarInt(t,
		`SELECT session_generation FROM rcs_core.device_states WHERE device_id=$1`, deviceID)
	seq := h.scalarInt(t,
		`SELECT snapshot_seq FROM rcs_core.device_states WHERE device_id=$1`, deviceID)
	if gen != 2 || seq != 2 {
		t.Fatalf("新会话基线应写为 gen=2/seq=2，实际 gen=%d/seq=%d", gen, seq)
	}

	// 期望行为 3：换会话不释放资源，实占与授权版本保持不变。
	if occ := h.scalarString(t,
		`SELECT occupancy FROM rcs_core.device_occupancy
		 WHERE site_id=$1 AND physical_resource_id='R-D18-19'`, h.siteID); occ != "occupied" {
		t.Fatalf("换会话不得改变实占，实际 %q", occ)
	}
	if ver := h.scalarInt(t,
		`SELECT authorization_version FROM rcs_core.device_occupancy
		 WHERE site_id=$1 AND physical_resource_id='R-D18-19'`, h.siteID); ver != 5 {
		t.Fatalf("换会话不得改变授权版本，实际 %d", ver)
	}
}
