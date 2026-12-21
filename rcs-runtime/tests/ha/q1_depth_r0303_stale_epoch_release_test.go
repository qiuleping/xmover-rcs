package hatest

// ACC-R03-03（旧代次或旧版本：旧主与旧版本授权不得释放资源）深度补齐。
// 本文件只补测试，不改业务实现。
//
// 断言依据：rcs-architecture/23P0验收断言清单R02-R05-R08.md ACC-R03-03；
// 安全不变量 I06（旧代次零外发、零业务写）与 I09（拒写必须有稳定原因码）。
//
// 口径（与 ACC-R03-03 明细逐条对应）：
//   - 前置 F：双机演练切主前 g=7、切主后 g=8；窄道资源由新主任务在途持有。
//     本用例用真实代次分配（EnsureSiteEpoch 推进 timeline）模拟切主，旧主上下文
//     仍携带切主前代次，等价于明细中的“旧主在旧会话中写入 RELEASED”；
//   - 输入 I：旧主以旧代次调用释放路径（任务终态提交是生产里唯一会释放预约的写
//     入口，见 Store.CompleteTaskExecution → settleOccupancy）；
//   - 期望报文 P：零外发（本用例只断言持久化，外发由 R08-03 覆盖）；
//   - 资源状态 R：资源保持切主后权威状态（OCCUPIED + released_at 为空），容量不因
//     旧主释放而下降，授权父行版本不推进；
//   - 业务断言 B：只有新主写入生效；拒绝原因必须点名 STALE_EPOCH（不得退化为
//     “本进程代次未确认”的 fail-closed 掩盖，否则用例没有真正验证旧主栅栏）。
//
// 权威口径：
//   - 当前 schema 没有 resource_occupancy 表；站点级物理占用/保护的权威是
//     rcs_core.resource_authorizations.state（OCCUPIED/UNKNOWN/FROZEN）；
//   - rcs_core.resource_reservations 是任务级许可（state/released_at），并承载释放
//     审计三列 protection_reason / protected_since / released_by_evidence
//     （迁移 0025，纯 add-only）。因此“零业务行写入”按“预约行 + 授权父行”两张表
//     计数与比对，并额外断言审计三列一列都没被旧主写过；
//   - 释放理由在正常路径由 settleOccupancy 的离开证据决定（position-departed /
//     occupancy=clear / never-entered）；旧代次路径必须连证据列一起零写。

import (
	"context"
	"strings"
	"testing"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// TestQ1ACCR0303OldEpochReleaseFenced —— 旧代次调用释放（终态结算）必须被事务
// 栅栏拒绝（STALE_EPOCH），且预约行、授权父行、任务行零业务写。
func TestQ1ACCR0303OldEpochReleaseFenced(t *testing.T) {
	h := newHarness(t, "site-q1-r0303", "boot-q1-r0303")
	h.store.ConfigureEpochPolicy(core.EpochEnforcementEnforce, nil)
	baseEpoch := activateWithGuard(t, h)
	seedHATopology(t, h)

	ctx := context.Background()
	taskID := submitHAAssignedTask(t, h, "EXT-Q1-R0303", rcsv1.TaskState_TASK_RUNNING)

	// 前置：窄道 RZ-1 由本任务在途实占（OCCUPIED），授权父行已放行到版本 3。
	// 这是“进入了冲突区”的真实状态，只有离开证据成立才允许释放（ACC-R03-00）。
	h.exec(t, `INSERT INTO rcs_core.resource_authorizations
	           (site_id, physical_resource_id, authorization_version, state, capacity_unit,
	            conflict_group_id, reserved_by)
	           VALUES ($1,'RZ-1',3,'ENTER_GRANTED',1,'cg-rz1','V-1')
	           ON CONFLICT (site_id, physical_resource_id) DO UPDATE
	           SET authorization_version=3, state='ENTER_GRANTED', capacity_unit=1,
	               conflict_group_id='cg-rz1', reserved_by='V-1'`, h.siteID)
	h.exec(t, `INSERT INTO rcs_core.resource_reservations
	           (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
	            task_id, vehicle_id, capacity_unit, window_start, window_end, wait_point_id,
	            state, authorization_version)
	           VALUES ('res-r0303',$1,'dom-q0','RZ-1','cg-rz1',$2,'V-1',1,
	                   now()-interval '1 minute', now()+interval '1 hour','RZ-1-B',
	                   'OCCUPIED',3)
	           ON CONFLICT (reservation_id) DO NOTHING`, h.siteID, taskID)

	beforeReservations := h.countRows(t, "rcs_core.resource_reservations")
	beforeAuth := h.countRows(t, "rcs_core.resource_authorizations")
	beforeTaskVersion := h.scalarInt(t,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`, taskID, h.siteID)
	beforeAudit := h.countRows(t, "rcs_core.audit_log")
	beforeOutbox := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1 AND task_id=$2`,
		h.siteID, taskID)

	// 切主：timeline 2 在既有代次上 +1；旧主上下文仍携带切主前代次。
	oldEpoch := baseEpoch
	if got := advanceEpoch(t, h, 2); got != baseEpoch+1 {
		t.Fatalf("R03-03：期望代次推进到 %d，实际 %d", baseEpoch+1, got)
	}

	// 旧主以旧代次提交终态：这是生产里唯一会调用 settleOccupancy 释放预约的入口。
	oldCtx := core.WithRequestEpoch(ctx, epoch(oldEpoch))
	err := h.store.CompleteTaskExecution(oldCtx, h.siteID, taskID, true, "旧主释放资源")
	if err == nil {
		t.Fatalf("R03-03：代次已推进到 %d，旧主释放（终态结算）必须被栅栏拒绝，实际成功",
			oldEpoch+1)
	}
	if !strings.Contains(err.Error(), "STALE_EPOCH") {
		t.Fatalf("R03-03：旧主释放应以 STALE_EPOCH 拒绝（稳定性原因码），实际 %v", err)
	}

	// 零业务行写入：预约行数量、状态、释放时间都不得变化；释放审计三列
	// （0025 add-only）同样必须零写——旧主既不得留释放证据，也不得留保护痕迹。
	if after := h.countRows(t, "rcs_core.resource_reservations"); after != beforeReservations {
		t.Errorf("R03-03：旧主不得新增/删除预约行，期望 %d 行，实际 %d 行",
			beforeReservations, after)
	}
	state := h.scalarString(t,
		`SELECT state FROM rcs_core.resource_reservations
		 WHERE reservation_id='res-r0303' AND site_id=$1`, h.siteID)
	if state != "OCCUPIED" {
		t.Errorf("R03-03：资源必须保持切主后权威状态 OCCUPIED，实际 %q", state)
	}
	if released := h.scalarString(t,
		`SELECT COALESCE(released_at::text,'') FROM rcs_core.resource_reservations
		 WHERE reservation_id='res-r0303' AND site_id=$1`, h.siteID); released != "" {
		t.Errorf("R03-03：released_at 必须为空（旧主不得留释放痕迹），实际 %q", released)
	}
	if ev := h.scalarString(t,
		`SELECT COALESCE(released_by_evidence,'') FROM rcs_core.resource_reservations
		 WHERE reservation_id='res-r0303' AND site_id=$1`, h.siteID); ev != "" {
		t.Errorf("R03-03 零业务写（行为错）：旧主不得写 released_by_evidence，实际 %q", ev)
	}
	if pr := h.scalarString(t,
		`SELECT COALESCE(protection_reason,'') FROM rcs_core.resource_reservations
		 WHERE reservation_id='res-r0303' AND site_id=$1`, h.siteID); pr != "" {
		t.Errorf("R03-03 零业务写（行为错）：旧主不得写 protection_reason，实际 %q", pr)
	}
	// 容量不因旧主释放而下降：仍在占用态的预约行数不变。
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND physical_resource_id='RZ-1'
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')`, h.siteID); n != 1 {
		t.Errorf("R03-03：窄道 RZ-1 的占用水位不得下降，期望 1 行仍占用，实际 %d 行", n)
	}
	// 授权父行版本不推进（旧主不得借旧令牌改写 R5 权威版本）。
	if after := h.countRows(t, "rcs_core.resource_authorizations"); after != beforeAuth {
		t.Errorf("R03-03：旧主不得新增授权父行，期望 %d 行，实际 %d 行", beforeAuth, after)
	}
	if v := h.scalarInt(t,
		`SELECT authorization_version FROM rcs_core.resource_authorizations
		 WHERE site_id=$1 AND physical_resource_id='RZ-1'`, h.siteID); v != 3 {
		t.Errorf("R03-03：旧主不得推进授权版本，期望 3，实际 %d", v)
	}
	if st := h.scalarString(t,
		`SELECT state FROM rcs_core.resource_authorizations
		 WHERE site_id=$1 AND physical_resource_id='RZ-1'`, h.siteID); st != "ENTER_GRANTED" {
		t.Errorf("R03-03：旧主不得改写授权状态，期望 ENTER_GRANTED，实际 %q", st)
	}
	// 任务行零业务写（状态、版本、审计条数都不变）。
	if st := h.scalarInt(t,
		`SELECT state FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, h.siteID); st != int(rcsv1.TaskState_TASK_RUNNING) {
		t.Errorf("R03-03：旧主不得改写任务状态，期望 RUNNING(%d)，实际 %d",
			int(rcsv1.TaskState_TASK_RUNNING), st)
	}
	if v := h.scalarInt(t,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, h.siteID); v != beforeTaskVersion {
		t.Errorf("R03-03：旧主不得推进 task_version，期望 %d，实际 %d", beforeTaskVersion, v)
	}
	if n := h.countRows(t, "rcs_core.audit_log"); n < beforeAudit {
		t.Errorf("R03-03：审计条数不得回退，期望 >= %d，实际 %d", beforeAudit, n)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1 AND task_id=$2`,
		h.siteID, taskID); n != beforeOutbox {
		t.Errorf("R03-03：旧主不得新增 WMS 回传事件，期望 %d 条，实际 %d 条", beforeOutbox, n)
	}
}

// TestQ1ACCR0300ReleaseEvidenceStates —— R03-00 释放审计三态（0025 add-only 三列）。
//
// e2e 主用例（tests/e2e/q1_depth_r0300_release_reauth_e2e_test.go）只覆盖“证据释放”；
// 六服务闭环里造不出“车辆离线、离开位姿未上报”与“超窗撤销”两条分支，因此这里用
// 真实 Store 入口把另外两态造出来，补足同一验收项的三态断言：
//   - 未获证据：任务终态时既无离开位姿（车辆离线，device_states 无该车）也无设施观测
//     （device_occupancy 无该资源）→ 预约行保持占用态、保护原因/保护起始时间落库，
//     released_at 与 released_by_evidence 必须为空（不得幽灵释放，I05/I09）；
//   - 非证据释放（超窗撤销）：RESERVED 且窗口已过、现场无实占 → 撤销置 RELEASED 且
//     写 released_at，但 released_by_evidence 必须为 NULL：审计三列是“释放理由”，
//     不是强制字段，撤销/超窗不得被伪造成离开证据。
//
// 失败信息区分两类：行为错（在占用态被释放、状态被改写）与证据缺失（保护原因/证据
// 摘要该写没写）。
func TestQ1ACCR0300ReleaseEvidenceStates(t *testing.T) {
	t.Run("未获证据保持占用", func(t *testing.T) {
		h := newHarness(t, "site-q1-r0300-noev", "boot-q1-r0300-noev")
		seedHATopology(t, h)
		ctx := context.Background()
		// 站点必须先完成接管（否则处于 STANDBY，ingress 一律拒绝）；
		// 本子例不断言代次，故保持默认 observe 策略，只取激活后的代次。
		activateWithGuard(t, h)
		taskID := submitHAAssignedTask(t, h, "EXT-Q1-R0300-NOEV", rcsv1.TaskState_TASK_RUNNING)

		// 已进入实占（entered_at 非空），但离开证据缺失：车辆离线（无 device_states）、
		// 设施从未上报该资源（无 device_occupancy）。
		h.exec(t, `INSERT INTO rcs_core.resource_reservations
		           (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
		            task_id, vehicle_id, capacity_unit, window_start, window_end, wait_point_id,
		            state, authorization_version, entered_at)
		           VALUES ('res-r0300-noev',$1,'dom-q0','R-NOEV','cg-noev',$2,'V-1',1,
		                   now()-interval '10 minutes', now()+interval '1 hour','R-NOEV-B',
		                   'OCCUPIED',2, now()-interval '5 minutes')`, h.siteID, taskID)
		h.exec(t, `DELETE FROM rcs_core.device_states
		           WHERE site_id=$1 AND device_id='V-1'`, h.siteID)
		if n := h.scalarInt(t,
			`SELECT count(*) FROM rcs_core.device_occupancy
			 WHERE site_id=$1 AND physical_resource_id='R-NOEV'`, h.siteID); n != 0 {
			t.Fatalf("R03-00 用例前提不成立：未获证据场景不得存在实占观测行（实际 %d 行）", n)
		}

		if err := h.store.CompleteTaskExecution(ctx, h.siteID, taskID, true,
			"R03-00 无离开证据"); err != nil {
			t.Fatalf("R03-00：终态结算返回错误: %v", err)
		}

		// 行为：不得释放、不得降容量。证据：保护原因与起始时间必须落库。
		state := h.scalarString(t,
			`SELECT state FROM rcs_core.resource_reservations
			 WHERE reservation_id='res-r0300-noev' AND site_id=$1`, h.siteID)
		if state == "RELEASED" {
			t.Errorf("R03-00 行为错：未获离开证据时不得释放，实际 state=%q（幽灵释放）", state)
		}
		if state != "OCCUPIED" {
			t.Errorf("R03-00 行为错：未获证据时预约必须保持 OCCUPIED，实际 %q", state)
		}
		if n := h.scalarInt(t,
			`SELECT count(*) FROM rcs_core.resource_reservations
			 WHERE site_id=$1 AND physical_resource_id='R-NOEV'
			   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')`,
			h.siteID); n != 1 {
			t.Errorf("R03-00 行为错：未获证据时容量水位不得下降，期望 1 行仍占用，实际 %d 行", n)
		}
		if rel := h.scalarString(t,
			`SELECT COALESCE(released_at::text,'') FROM rcs_core.resource_reservations
			 WHERE reservation_id='res-r0300-noev' AND site_id=$1`, h.siteID); rel != "" {
			t.Errorf("R03-00 行为错：未获证据不得写 released_at，实际 %q", rel)
		}
		if ev := h.scalarString(t,
			`SELECT COALESCE(released_by_evidence,'') FROM rcs_core.resource_reservations
			 WHERE reservation_id='res-r0300-noev' AND site_id=$1`, h.siteID); ev != "" {
			t.Errorf("R03-00 证据缺失（污染）：未获证据不得写 released_by_evidence，"+
				"实际 %q（把未证实的离开记成证据）", ev)
		}
		reason := h.scalarString(t,
			`SELECT COALESCE(protection_reason,'') FROM rcs_core.resource_reservations
			 WHERE reservation_id='res-r0300-noev' AND site_id=$1`, h.siteID)
		if reason == "" {
			t.Errorf("R03-00 证据缺失：未获证据必须落 protection_reason（保护原因不可查）")
		}
		if n := h.scalarInt(t,
			`SELECT count(*) FROM rcs_core.resource_reservations
			 WHERE reservation_id='res-r0300-noev' AND site_id=$1
			   AND protected_since IS NOT NULL`, h.siteID); n != 1 {
			t.Errorf("R03-00 证据缺失：未获证据必须落 protected_since（保护起始时间）")
		}
		t.Logf("R03-00 未获证据：state=%s protection_reason=%s released_at/released_by_evidence 均为空",
			state, reason)
	})

	t.Run("超窗撤销属非证据释放", func(t *testing.T) {
		h := newHarness(t, "site-q1-r0300-exp", "boot-q1-r0300-exp")
		seedHATopology(t, h)
		ctx := context.Background()
		activateWithGuard(t, h)
		taskID := submitHAAssignedTask(t, h, "EXT-Q1-R0300-EXP", rcsv1.TaskState_TASK_RUNNING)

		// 未放行（RESERVED）且窗口已过、现场无实占：走超窗撤销（traffic.RevokeExpiredReservations）。
		h.exec(t, `INSERT INTO rcs_core.resource_reservations
		           (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
		            task_id, vehicle_id, capacity_unit, window_start, window_end, wait_point_id,
		            state, authorization_version)
		           VALUES ('res-r0300-exp',$1,'dom-q0','R-EXP','cg-exp',$2,'V-1',1,
		                   now()-interval '2 hours', now()-interval '1 minute','R-EXP-B',
		                   'RESERVED',1)`, h.siteID, taskID)

		revoked, err := h.store.RevokeExpiredReservations(ctx, h.siteID)
		if err != nil {
			t.Fatalf("R03-00：超窗撤销返回错误: %v", err)
		}
		if revoked == 0 {
			t.Fatalf("R03-00 用例前提不成立：超窗撤销未命中任何预约（未走到撤销路径）")
		}

		state := h.scalarString(t,
			`SELECT state FROM rcs_core.resource_reservations
			 WHERE reservation_id='res-r0300-exp' AND site_id=$1`, h.siteID)
		if state != "RELEASED" {
			t.Errorf("R03-00 行为错：超窗撤销必须释放预约，实际 state=%q", state)
		}
		if rel := h.scalarString(t,
			`SELECT COALESCE(released_at::text,'') FROM rcs_core.resource_reservations
			 WHERE reservation_id='res-r0300-exp' AND site_id=$1`, h.siteID); rel == "" {
			t.Errorf("R03-00 行为错：撤销释放必须写 released_at，实际为空")
		}
		// 核心断言：非证据释放不得伪造证据摘要（审计三列不是强制字段）。
		if ev := h.scalarString(t,
			`SELECT COALESCE(released_by_evidence,'') FROM rcs_core.resource_reservations
			 WHERE reservation_id='res-r0300-exp' AND site_id=$1`, h.siteID); ev != "" {
			t.Errorf("R03-00 行为错：超窗撤销不是离开证据释放，released_by_evidence 必须为 NULL，"+
				"实际 %q（把撤销误当强制证据字段填写）", ev)
		}
		t.Logf("R03-00 非证据释放：撤销 %d 条，state=%s released_by_evidence 为空", revoked, state)
	})
}
