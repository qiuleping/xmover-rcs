package hatest

// D19-BUG-02（P2，core/D18）旧主复电不得覆盖在线节点的站点状态。
//
// 缺陷现象：两实例 HA 演练中旧主被 SIGKILL、新主接管并处于 ACTIVE_SYNC 后，
// 旧主复电启动执行 `ha bootstrap`，把站点级 site_production_states 写成 STANDBY；
// 随后 rcs-api 拒绝新任务（HA_GATE_DENIED: 站点处于 STANDBY，不接受 ingress.accept）。
//
// 判定依据：站点级生产状态只由当前生产租约持有者（boot_id）改写，失权节点即使
// 重新 bootstrap 也只能保持节点本地待命判定，不得改写站点状态（20 §4.1/§4.2）。
// 本用例在同一站点库上启动两个实例复现该场景，属进程级 kill 的单进程等价注入。

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/ha"
)

// TestD19_BUG02OldMasterRebootKeepsOnlineState 覆盖接管后旧主重新 bootstrap：
// 站点状态保持新主的 ACTIVE_SYNC，新主 ingress.accept 不被阻断，旧主本地仍待命。
func TestD19_BUG02OldMasterRebootKeepsOnlineState(t *testing.T) {
	ctx := context.Background()
	// 站点名按次唯一：门禁拒绝台账有进程内去重，重复运行需独立站点。
	siteID := fmt.Sprintf("site-d19-bug02-%d", time.Now().UnixNano())
	oldMaster := newHarness(t, siteID, "boot-old")

	// 1. 旧主生产：启动接管分配代次 1、取得租约，双门禁批准后开放生产。
	result, err := oldMaster.guard.Bootstrap(ctx, "")
	if err != nil || result.LeaseToken == "" {
		t.Fatalf("旧主启动接管失败: %+v err=%v", result, err)
	}
	oldMaster.writeGates(t, result.Epoch)
	if err := oldMaster.guard.ActivateProduction(ctx, "ops", ha.ProtectionAsyncWAL); err != nil {
		t.Fatalf("旧主开放生产失败: %v", err)
	}
	if err := oldMaster.submit(t, "T-D19-OLD", epoch(result.Epoch)); err != nil {
		t.Fatalf("旧主生产期受理应放行: %v", err)
	}

	// 2. SIGKILL：旧主进程不再续约，租约到期（演练推进过期时间，不伪造业务结果）。
	oldMaster.exec(t, `UPDATE rcs_core.site_production_lease
		SET expires_at = now() - interval '1 second' WHERE site_id=$1`, siteID)

	// 3. 新主接管：同一 timeline 幂等命中代次 1，取得租约并按代次 1 重新批准门禁。
	newMaster := newPeerInstance(t, oldMaster, "boot-new")
	takeover, err := newMaster.guard.Bootstrap(ctx, "")
	if err != nil || takeover.LeaseToken == "" {
		t.Fatalf("新主启动接管失败: %+v err=%v", takeover, err)
	}
	newMaster.writeGates(t, takeover.Epoch)
	if err := newMaster.guard.ActivateProduction(ctx, "ops", ha.ProtectionAsyncWAL); err != nil {
		t.Fatalf("新主开放生产失败: %v", err)
	}
	lease, found, err := newMaster.store.GetProductionLease(ctx, siteID)
	if err != nil || !found || !lease.Active(time.Now().UTC()) {
		t.Fatalf("新主应持有有效生产租约: found=%v err=%v", found, err)
	}
	before, err := newMaster.store.GetProductionState(ctx, siteID)
	if err != nil {
		t.Fatalf("读取接管后站点状态失败: %v", err)
	}
	if before.Mode != ha.ModeActiveSync || before.UpdatedBy != "ops" ||
		before.LeaseToken != lease.LeaseToken {
		t.Fatalf("新主接管后站点应为 ACTIVE_SYNC 且绑定新主租约，实际 %+v", before)
	}

	// 4. 旧主复电并执行 `ha bootstrap`：租约由新主持有，本地保持待命。
	reboot := newPeerInstance(t, oldMaster, "boot-old")
	rebooted, err := reboot.guard.Bootstrap(ctx, "")
	if err == nil || !strings.Contains(err.Error(), "PRODUCTION_LEASE_HELD") {
		t.Fatalf("旧主复电接管应因租约被新主持有而失败，实际 %+v err=%v", rebooted, err)
	}
	if rebooted.Mode != ha.ModeStandby {
		t.Fatalf("失权节点本地应保持 STANDBY，实际 %s", rebooted.Mode)
	}
	// 旧主本地判定仍拒绝受理（不得靠改写站点状态表达待命）。
	if err := reboot.guard.Authorize(ctx, ha.OpIngressAccept, "wms"); err == nil ||
		!strings.Contains(err.Error(), "HA_GATE_DENIED") ||
		!strings.Contains(err.Error(), "STANDBY") {
		t.Fatalf("旧主本地受理应 HA_GATE_DENIED(STANDBY)，实际 %v", err)
	}

	// 5. 站点状态不得被旧主改写：仍为新主的 ACTIVE_SYNC 与租约令牌。
	after, err := newMaster.store.GetProductionState(ctx, siteID)
	if err != nil {
		t.Fatalf("读取复电后站点状态失败: %v", err)
	}
	if after.Mode != ha.ModeActiveSync || after.ProtectionLevel != ha.ProtectionAsyncWAL ||
		after.LeaseToken != lease.LeaseToken || after.UpdatedBy != "ops" {
		t.Fatalf("旧主复电不得改写站点状态：接管后 %+v，复电后 %+v", before, after)
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("站点状态行不得被失权节点触碰：updated_at %s → %s",
			before.UpdatedAt, after.UpdatedAt)
	}

	// 6. 在线节点受理不受影响：ingress.accept 不得返回 HA_GATE_DENIED。
	if err := newMaster.submit(t, "T-D19-NEW", epoch(takeover.Epoch)); err != nil {
		t.Fatalf("旧主复电后新主受理应放行，实际 %v", err)
	}
	if n := newMaster.scalarInt(t,
		`SELECT count(*) FROM rcs_core.tasks WHERE site_id=$1 AND external_task_id=$2`,
		siteID, "T-D19-NEW"); n != 1 {
		t.Fatalf("新主受理应落一条任务，实际 %d", n)
	}
}
