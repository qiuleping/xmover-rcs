package integration

// D18 降级授权幂等回归（真实 PostgreSQL）：同授权 ID 同参重授返回原授权；
// 同 ID 异参（范围/审批人）仍返回 IDEMPOTENCY_CONFLICT。
// 缺陷根因：degradation_grants 缺 protection_level 列，扫描后恒为空导致比对恒失败；
// 修复由迁移 0021 补列并在写入/读取两侧落地。

import (
	"context"
	"strings"
	"testing"

	"rcs.local/runtime/internal/core"
	"rcs.local/runtime/internal/ha"
)

// degradedGrantInput 构造一份合法降级授权输入（双签、DEGRADED、in-flight 范围）。
func degradedGrantInput(siteID, grantID string) core.DegradedGrantInput {
	return core.DegradedGrantInput{
		GrantID: grantID, SiteID: siteID,
		Scope: ha.DegradedScope{
			InFlightOnly: true, AllowedActions: []string{ha.ActionIngress},
		},
		ProtectionLevel: ha.ProtectionDegraded,
		Reason:          "同步副本丢失，限 ingress", RequestedBy: "alice",
		ApprovedBy: []string{"ops-lead", "site-owner"}, Ticket: "CHG-DGI-1",
	}
}

// TestDegradedGrantIdempotentReplay 同 ID 同参重授：返回原授权（含保护档与到期），
// 不报 IDEMPOTENCY_CONFLICT，且数据库仅一行。
func TestDegradedGrantIdempotentReplay(t *testing.T) {
	ctx := context.Background()
	h := newHAHarness(t, "site-dgi-1", "boot-a")
	h.activate(t)

	first, err := h.store.GrantDegradedAuthorization(ctx, degradedGrantInput(h.siteID, "grant-replay"))
	if err != nil {
		t.Fatalf("首次授予失败: %v", err)
	}
	if first.ProtectionLevel != ha.ProtectionDegraded {
		t.Fatalf("授权保护档应为 DEGRADED，实际 %q", first.ProtectionLevel)
	}
	replay, err := h.store.GrantDegradedAuthorization(ctx, degradedGrantInput(h.siteID, "grant-replay"))
	if err != nil {
		t.Fatalf("同参重授应幂等返回，实际报错: %v", err)
	}
	if replay.GrantID != first.GrantID || replay.ProtectionLevel != first.ProtectionLevel ||
		replay.ExpiresAt.Unix() != first.ExpiresAt.Unix() || replay.SiteEpoch != first.SiteEpoch {
		t.Fatalf("重授应返回原授权（不续期）：first=%+v replay=%+v", first, replay)
	}
	var rows int
	if err := pgxMustConn(t, h.url).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.degradation_grants WHERE grant_id=$1 AND site_id=$2`,
		first.GrantID, h.siteID).Scan(&rows); err != nil {
		t.Fatalf("统计授权行失败: %v", err)
	}
	if rows != 1 {
		t.Fatalf("同参重授不应重复写行，实际 %d", rows)
	}
	// 保护档已落库（迁移 0021）。
	var level string
	if err := pgxMustConn(t, h.url).QueryRow(ctx,
		`SELECT protection_level FROM rcs_core.degradation_grants WHERE grant_id=$1`,
		first.GrantID).Scan(&level); err != nil {
		t.Fatalf("读取保护档失败: %v", err)
	}
	if level != ha.ProtectionDegraded {
		t.Fatalf("库内 protection_level=%q，期望 %q", level, ha.ProtectionDegraded)
	}
}

// TestDegradedGrantIdempotencyConflict 同 ID 异参（范围或审批人不同）仍冲突。
func TestDegradedGrantIdempotencyConflict(t *testing.T) {
	ctx := context.Background()
	h := newHAHarness(t, "site-dgi-2", "boot-a")
	h.activate(t)
	if _, err := h.store.GrantDegradedAuthorization(ctx, degradedGrantInput(h.siteID, "grant-conflict")); err != nil {
		t.Fatalf("首次授予失败: %v", err)
	}

	// 范围不同：允许动作从 ingress 换成 dispatch。
	otherScope := degradedGrantInput(h.siteID, "grant-conflict")
	otherScope.Scope.AllowedActions = []string{ha.ActionDispatch}
	if _, err := h.store.GrantDegradedAuthorization(ctx, otherScope); err == nil ||
		!strings.Contains(err.Error(), "IDEMPOTENCY_CONFLICT") {
		t.Fatalf("同 ID 异范围应 IDEMPOTENCY_CONFLICT，实际 %v", err)
	}

	// 审批人不同：换一名审批人。
	otherApprovers := degradedGrantInput(h.siteID, "grant-conflict")
	otherApprovers.ApprovedBy = []string{"ops-lead", "site-owner-2"}
	if _, err := h.store.GrantDegradedAuthorization(ctx, otherApprovers); err == nil ||
		!strings.Contains(err.Error(), "IDEMPOTENCY_CONFLICT") {
		t.Fatalf("同 ID 异审批人应 IDEMPOTENCY_CONFLICT，实际 %v", err)
	}
}
