package hatest

// D18-14（A15）降级授权到期（TTL 2 分钟场景按短 TTL 等价复现）：
// 到期自动回到 WRITE_PAUSED、新派发被拒、授权不自动续期。
// 判定证据：授权 state=expired、生产状态迁移、拒绝码与门禁台账（20 §7.1）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	"rcs.local/runtime/internal/ha"
)

// TestD18_14DegradedGrantExpiry 验证降级授权到期即停写且不可原地续期。
func TestD18_14DegradedGrantExpiry(t *testing.T) {
	h := newHarness(t, "site-d18-14", "boot-a")
	h.activate(t)
	ctx := context.Background()
	ep := epoch(1)

	// 注入：双签授予短 TTL（1.5s）授权，显式覆盖受理与派发，进入降级生产。
	grant, err := h.store.GrantDegradedAuthorization(ctx, core.DegradedGrantInput{
		GrantID: "grant-d18-14", SiteID: h.siteID,
		Scope: ha.DegradedScope{
			InFlightOnly:   true,
			AllowedActions: []string{ha.ActionIngress, ha.ActionDispatch},
		},
		ProtectionLevel: ha.ProtectionDegraded,
		Reason:          "同步副本丢失，限时降级演练", RequestedBy: "alice",
		ApprovedBy: []string{"ops-lead", "site-owner"}, Ticket: "CHG-D18-14",
		TTL: 1500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("授予短 TTL 降级授权失败: %v", err)
	}
	if _, err := h.store.SetProductionState(ctx, core.ProductionStateInput{
		SiteID: h.siteID, Mode: ha.ModeActiveDegraded, ProtectionLevel: ha.ProtectionDegraded,
		Reason: "短 TTL 降级", Actor: "ops-lead", DegradedGrantID: grant.GrantID,
	}); err != nil {
		t.Fatalf("进入 ACTIVE_DEGRADED 失败: %v", err)
	}
	// 授权有效期内：范围内受理放行（证明到期前的行为基线）。
	if err := h.submit(t, "T-DEGRADED-OK", ep); err != nil {
		t.Fatalf("授权有效期内受理应放行: %v", err)
	}

	// 注入：等待 TTL 到期（不人工撤销，模拟「到期自动失效」）。
	time.Sleep(1700 * time.Millisecond)

	// 期望行为：到期后的关键写入返回 DEGRADED_AUTH_EXPIRED。
	err = h.submit(t, "T-DEGRADED-EXPIRED", ep)
	if err == nil || !strings.Contains(err.Error(), "DEGRADED_AUTH_EXPIRED") {
		t.Fatalf("授权到期后受理应 DEGRADED_AUTH_EXPIRED，实际 %v", err)
	}
	// 站点自动回到 WRITE_PAUSED（无需人工再操作）。
	state, err := h.store.GetProductionState(ctx, h.siteID)
	if err != nil {
		t.Fatalf("读取生产状态失败: %v", err)
	}
	if state.Mode != ha.ModeWritePaused || state.ProtectionLevel != ha.ProtectionPaused {
		t.Fatalf("到期后应转 WRITE_PAUSED/PAUSED，实际 %s/%s", state.Mode, state.ProtectionLevel)
	}
	// 授权行落 expired，且没有再放行的 active 授权。
	if got := h.scalarString(t,
		`SELECT state FROM rcs_core.degradation_grants WHERE grant_id=$1`, grant.GrantID); got != "expired" {
		t.Fatalf("到期授权状态应为 expired，实际 %q", got)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.degradation_grants WHERE site_id=$1 AND state='active'`,
		h.siteID); n != 0 {
		t.Fatalf("到期后不应存在 active 授权，实际 %d", n)
	}
	// 不自动续期：续期等于新授权（新 grant_id + 重新审批），原授权保持 expired
	// 且到期时间不变；新授权不会把站点从 WRITE_PAUSED 自动恢复为生产。
	renewed, err := h.store.GrantDegradedAuthorization(ctx, core.DegradedGrantInput{
		GrantID: "grant-d18-14-renew", SiteID: h.siteID,
		Scope: ha.DegradedScope{
			InFlightOnly:   true,
			AllowedActions: []string{ha.ActionIngress, ha.ActionDispatch},
		},
		ProtectionLevel: ha.ProtectionDegraded,
		Reason:          "到期后重新审批（新授权）", RequestedBy: "alice",
		ApprovedBy: []string{"ops-lead", "site-owner"}, Ticket: "CHG-D18-14-RENEW",
		TTL: 30 * time.Minute,
	})
	if err != nil {
		t.Fatalf("重新审批新授权失败: %v", err)
	}
	if !renewed.ExpiresAt.After(grant.ExpiresAt) || renewed.GrantID == grant.GrantID {
		t.Fatalf("续期必须换发新授权：old=%s(%s) new=%s(%s)",
			grant.GrantID, grant.ExpiresAt, renewed.GrantID, renewed.ExpiresAt)
	}
	if got := h.scalarString(t,
		`SELECT state FROM rcs_core.degradation_grants WHERE grant_id=$1`, grant.GrantID); got != "expired" {
		t.Fatalf("原授权应保持 expired，实际 %q", got)
	}
	if got := h.scalarString(t,
		`SELECT state FROM rcs_core.degradation_grants WHERE grant_id=$1`, renewed.GrantID); got != "active" {
		t.Fatalf("新授权应为 active，实际 %q", got)
	}
	// 新授权不自动恢复生产：站点仍为 WRITE_PAUSED，需运维显式迁移。
	if state, err := h.store.GetProductionState(ctx, h.siteID); err != nil ||
		state.Mode != ha.ModeWritePaused {
		t.Fatalf("新授权不得自动恢复生产，实际 %s err=%v", state.Mode, err)
	}
	// 停写后的后续写入被拒，业务不因重授恢复。
	if err := h.submit(t, "T-AFTER-PAUSED", ep); err == nil ||
		!strings.Contains(err.Error(), "WRITE_PAUSED") {
		t.Fatalf("停写后受理应 WRITE_PAUSED，实际 %v", err)
	}
	// 到期与拒绝均落门禁台账（可审计）。
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.ha_gate_events
		 WHERE site_id=$1 AND operation='ha.degrade.expire'`, h.siteID); n == 0 {
		t.Fatal("授权到期应写 ha.degrade.expire 门禁台账")
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.ha_gate_events
		 WHERE site_id=$1 AND decision='deny'`, h.siteID); n == 0 {
		t.Fatal("到期拒绝应写 deny 门禁台账")
	}
}
