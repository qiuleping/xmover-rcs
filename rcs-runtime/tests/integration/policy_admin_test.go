package integration

// 20 提案策略配置生产入口集成测试（真 PG）：完整快照 copy-forward、operationId
// 幂等重放与冲突、expectedRevision 乐观并发、remove 删空后的空快照（版本头）、
// 域覆盖继承与失败移除不记账（R1/R2/R3）。

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	"rcs.local/runtime/internal/core/policy/contract"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// applyPolicy 以管理入口语义写入策略配置（显式 operationId/principal）。
func applyPolicy(t *testing.T, store *core.Store, siteID string,
	in core.PolicyConfigInput) core.PolicyApplyResult {
	t.Helper()
	if in.PrincipalID == "" {
		in.PrincipalID = "admin:test"
	}
	if in.RequestID == "" {
		in.RequestID = "req-" + in.OperationID
	}
	res, err := store.ApplyPolicyConfig(context.Background(), siteID, in)
	if err != nil {
		t.Fatalf("写入策略配置失败: %v", err)
	}
	return res
}

// siteDefaultAssignment 返回站点默认分配策略输入（已注册实现与合法参数）。
func siteDefaultAssignment(operationID string) core.PolicyConfigInput {
	return core.PolicyConfigInput{
		OperationID: operationID, Kind: contract.KindAssignment,
		PolicyID: "batch.mincost", ImplementationVersion: "1.0",
		FallbackPolicyID: "baseline.greedy", FallbackImplementationVersion: "1.0",
		Parameters: map[string]any{"maxCandidatesPerTask": 8.0}, Enabled: true,
	}
}

// siteDefaultCharging 返回站点默认充电策略输入。
func siteDefaultCharging(operationID string) core.PolicyConfigInput {
	return core.PolicyConfigInput{
		OperationID: operationID, Kind: contract.KindCharging,
		PolicyID: "baseline.fixed", ImplementationVersion: "1.0",
		FallbackPolicyID: "baseline.fixed", FallbackImplementationVersion: "1.0",
		Parameters: map[string]any{
			"reserveThreshold": 20.0, "idleThreshold": 60.0, "leaveTarget": 90.0,
		},
		Enabled: true,
	}
}

// TestPolicyApplyIdempotency 同 operationId 同参重放返回原 revision 且不新增行；
// 同键异参返回 IDEMPOTENCY_CONFLICT（20 提案 §5.1）。
func TestPolicyApplyIdempotency(t *testing.T) {
	store, _, testURL := startScheduler(t, "site-a")
	in := siteDefaultAssignment("op-1")
	first := applyPolicy(t, store, "site-a", in)
	if first.Disposition != rcsv1.SubmissionDisposition_SUBMISSION_CREATED {
		t.Fatalf("首次写入应为 created，实际 %v", first.Disposition)
	}
	second := applyPolicy(t, store, "site-a", in)
	if second.Revision != first.Revision {
		t.Fatalf("重放应返回原版本 %d，实际 %d", first.Revision, second.Revision)
	}
	if second.Disposition != rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED {
		t.Fatalf("重放应为 replayed，实际 %v", second.Disposition)
	}
	// 重放不得新增 revision 或业务行。
	view, err := store.LoadPolicyConfigView(context.Background(), "site-a", 0, "")
	if err != nil {
		t.Fatalf("读取配置失败: %v", err)
	}
	if view.GetLatestRevision() != first.Revision || len(view.GetConfigs()) != 1 {
		t.Fatalf("重放后版本/行数不应变化: latest=%d configs=%d",
			view.GetLatestRevision(), len(view.GetConfigs()))
	}
	// 同键异参冲突。
	changed := in
	changed.Parameters = map[string]any{"maxCandidatesPerTask": 4.0}
	if _, err := store.ApplyPolicyConfig(context.Background(), "site-a", changed); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("同键异参应返回 AlreadyExists，实际 %v", err)
	}
	// 幂等账本只保留首次成功写入的一条。
	var n int
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.policy_config_operations WHERE site_id='site-a'`).
		Scan(&n); err != nil {
		t.Fatalf("查询幂等账本失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("幂等账本应只有 1 条，实际 %d", n)
	}
}

// TestPolicyApplyExpectedRevision 乐观并发：expectedRevision=0 校验首次写入，
// 版本不符返回 POLICY_REVISION_CONFLICT 且不产生新版本（20 提案 §5.2）。
func TestPolicyApplyExpectedRevision(t *testing.T) {
	store, _, _ := startScheduler(t, "site-a")
	zero := uint64(0)
	in := siteDefaultAssignment("op-1")
	in.ExpectedRevision = &zero
	res := applyPolicy(t, store, "site-a", in)
	if res.Revision != 1 {
		t.Fatalf("expectedRevision=0 首次写入应为版本 1，实际 %d", res.Revision)
	}
	// 再次携带 expectedRevision=0 应冲突（当前版本已为 1）。
	conflict := siteDefaultAssignment("op-2")
	conflict.ExpectedRevision = &zero
	_, err := store.ApplyPolicyConfig(context.Background(), "site-a", conflict)
	if status.Code(err) != codes.Aborted || !strings.Contains(err.Error(), "POLICY_REVISION_CONFLICT") {
		t.Fatalf("版本不符应返回 POLICY_REVISION_CONFLICT，实际 %v", err)
	}
	// 失败的 CAS 不推进版本头。
	view, err := store.LoadPolicyConfigView(context.Background(), "site-a", 0, "")
	if err != nil {
		t.Fatalf("读取配置失败: %v", err)
	}
	if view.GetLatestRevision() != 1 {
		t.Fatalf("冲突不应推进版本，实际 latest=%d", view.GetLatestRevision())
	}
}

// TestPolicyApplyCopyForwardSnapshot 每个 revision 都是完整快照：不同 kind 的写入
// 互相继承，旧 revision 不因新写入改变（20 提案 §4.1）。
func TestPolicyApplyCopyForwardSnapshot(t *testing.T) {
	store, _, _ := startScheduler(t, "site-a")
	rev1 := applyPolicy(t, store, "site-a", siteDefaultAssignment("op-1"))
	rev2 := applyPolicy(t, store, "site-a", siteDefaultCharging("op-2"))
	if rev2.Revision != rev1.Revision+1 {
		t.Fatalf("版本应递增: %d → %d", rev1.Revision, rev2.Revision)
	}
	latest, err := store.LoadPolicyConfigView(context.Background(), "site-a", 0, "")
	if err != nil {
		t.Fatalf("读取最新配置失败: %v", err)
	}
	if len(latest.GetConfigs()) != 2 {
		t.Fatalf("最新快照应同时包含两类策略，实际 %d", len(latest.GetConfigs()))
	}
	old, err := store.LoadPolicyConfigView(context.Background(), "site-a", rev1.Revision, "")
	if err != nil {
		t.Fatalf("读取历史配置失败: %v", err)
	}
	if len(old.GetConfigs()) != 1 || old.GetConfigs()[0].GetKind() != "assignment" {
		t.Fatalf("旧 revision 应保持单行快照: %+v", old.GetConfigs())
	}
	cfg, err := store.LoadPolicyConfig(context.Background(), "site-a", 0)
	if err != nil {
		t.Fatalf("调度加载配置失败: %v", err)
	}
	if _, ok := cfg.Resolve("dom-a", contract.KindAssignment); !ok {
		t.Fatal("最新快照应可通过站点默认解析 assignment")
	}
}

// TestPolicyRemoveLastRowEmptySnapshot remove 删除最后一行后版本头推进、空快照可读：
// GET 不报 POLICY_REVISION_NOT_FOUND，调度加载返回空配置（R1）。
func TestPolicyRemoveLastRowEmptySnapshot(t *testing.T) {
	store, _, testURL := startScheduler(t, "site-a")
	rev1 := applyPolicy(t, store, "site-a", siteDefaultAssignment("op-1"))
	removed := applyPolicy(t, store, "site-a", core.PolicyConfigInput{
		OperationID: "op-2", Kind: contract.KindAssignment, Remove: true,
	})
	if removed.Revision != rev1.Revision+1 {
		t.Fatalf("移除应产生新 revision: %d → %d", rev1.Revision, removed.Revision)
	}
	view, err := store.LoadPolicyConfigView(context.Background(), "site-a", 0, "")
	if err != nil {
		t.Fatalf("空快照读取不应报错: %v", err)
	}
	if view.GetPolicyRevision() != removed.Revision || view.GetLatestRevision() != removed.Revision {
		t.Fatalf("空快照版本应为 %d: %d/%d", removed.Revision,
			view.GetPolicyRevision(), view.GetLatestRevision())
	}
	if len(view.GetConfigs()) != 0 {
		t.Fatalf("空快照不应返回配置行: %+v", view.GetConfigs())
	}
	cfg, err := store.LoadPolicyConfig(context.Background(), "site-a", 0)
	if err != nil {
		t.Fatalf("调度加载空快照不应报错: %v", err)
	}
	if cfg.Revision != removed.Revision || len(cfg.ByKind) != 0 {
		t.Fatalf("调度应得到空快照: revision=%d kinds=%d", cfg.Revision, len(cfg.ByKind))
	}
	// 版本头推进、业务行归零。
	var head int64
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT current_revision FROM rcs_core.policy_revision_head WHERE site_id='site-a'`).
		Scan(&head); err != nil {
		t.Fatalf("查询版本头失败: %v", err)
	}
	if uint64(head) != removed.Revision {
		t.Fatalf("版本头应为 %d，实际 %d", removed.Revision, head)
	}
}

// TestPolicyRemoveTargetNotFound 移除目标不存在返回 POLICY_TARGET_NOT_FOUND，
// 不产生版本、不记账；同一 operationId 在目标存在后可重试成功（R3）。
func TestPolicyRemoveTargetNotFound(t *testing.T) {
	store, _, testURL := startScheduler(t, "site-a")
	_, err := store.ApplyPolicyConfig(context.Background(), "site-a", core.PolicyConfigInput{
		OperationID: "op-remove", Kind: contract.KindTraffic, Remove: true,
		PrincipalID: "admin:test", RequestID: "req-remove",
	})
	if status.Code(err) != codes.NotFound || !strings.Contains(err.Error(), "POLICY_TARGET_NOT_FOUND") {
		t.Fatalf("移除目标不存在应返回 POLICY_TARGET_NOT_FOUND，实际 %v", err)
	}
	var n int
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.policy_config_operations WHERE site_id='site-a'`).
		Scan(&n); err != nil {
		t.Fatalf("查询幂等账本失败: %v", err)
	}
	if n != 0 {
		t.Fatalf("失败移除不应记账，实际 %d 条", n)
	}
	// 写入目标后，同一 operationId 重试应重新求值并成功（说明失败未被缓存）。
	applyPolicy(t, store, "site-a", core.PolicyConfigInput{
		OperationID: "op-seed", Kind: contract.KindTraffic,
		PolicyID: "traffic.window", ImplementationVersion: "1.0", Enabled: true,
	})
	removed := applyPolicy(t, store, "site-a", core.PolicyConfigInput{
		OperationID: "op-remove", Kind: contract.KindTraffic, Remove: true,
	})
	if removed.Disposition != rcsv1.SubmissionDisposition_SUBMISSION_CREATED {
		t.Fatalf("重试移除应新写入，实际 %v", removed.Disposition)
	}
}

// TestPolicyGetDomainInheritance 按域查询时域覆盖优先、站点默认补齐并标记
// inherited=true 且 domainId 回填空串（R3）。
func TestPolicyGetDomainInheritance(t *testing.T) {
	store, _, _ := startScheduler(t, "site-a")
	applyPolicy(t, store, "site-a", siteDefaultAssignment("op-1"))
	applyPolicy(t, store, "site-a", siteDefaultCharging("op-2"))
	override := siteDefaultAssignment("op-3")
	override.DomainID = "dom-a"
	override.PolicyID = "baseline.greedy"
	applyPolicy(t, store, "site-a", override)

	view, err := store.LoadPolicyConfigView(context.Background(), "site-a", 0, "dom-a")
	if err != nil {
		t.Fatalf("按域读取失败: %v", err)
	}
	if len(view.GetConfigs()) != 2 {
		t.Fatalf("域有效组合应含两类策略，实际 %d", len(view.GetConfigs()))
	}
	byKind := map[string]*rcsv1.PolicyKindConfig{}
	for _, c := range view.GetConfigs() {
		byKind[c.GetKind()] = c
	}
	assignment := byKind["assignment"]
	if assignment == nil || assignment.GetInherited() || assignment.GetDomainId() != "dom-a" {
		t.Fatalf("assignment 应返回域覆盖: %+v", assignment)
	}
	if assignment.GetPolicyId() != "baseline.greedy" {
		t.Fatalf("域覆盖策略应为 baseline.greedy，实际 %q", assignment.GetPolicyId())
	}
	charging := byKind["charging"]
	if charging == nil || !charging.GetInherited() || charging.GetDomainId() != "" {
		t.Fatalf("charging 应由站点默认补齐并标记 inherited: %+v", charging)
	}
}
