package integration

// D15 智能充电与算法策略集成测试（真 PG）：四类策略配置热加载、批量最优匹配、
// 电量保护与桩失联、充电高峰争用（共享供电配额）、主策略超时基线接替、非法
// 配置拒绝与旧任务资源保护（05智能充电算法插件与Lua.md、13算法插件化设计 §6）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/core"
	"rcs.local/runtime/internal/core/policy"
	"rcs.local/runtime/internal/core/policy/contract"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// reportVehicleWithSOC 会话登记并上报自动模式设备状态（位置节点 + 电量）。
func reportVehicleWithSOC(t *testing.T, store *core.Store, siteID, vehicleID, node string, soc float64) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.StartDeviceSession(ctx, siteID, nil, vehicleID, "conn-"+vehicleID, "sim.v1", 0, "", ""); err != nil {
		t.Fatalf("会话登记失败: %v", err)
	}
	socPct := soc
	if _, err := store.ReportDeviceState(ctx, siteID, &rcsv1.ReportDeviceStateRequest{
		Context: devCtx(siteID),
		Snapshot: &rcsv1.DeviceSnapshot{
			Session:     &rcsv1.DeviceSession{DeviceId: vehicleID, SessionGeneration: 1},
			SnapshotSeq: 1, ObservedAt: timestamppb.Now(),
			Mode:       rcsv1.DeviceSnapshot_AUTOMATIC,
			Pose:       &rcsv1.Pose{FrameId: node},
			SocPercent: &socPct,
		},
	}); err != nil {
		t.Fatalf("设备状态上报失败: %v", err)
	}
}

// seedCharger 插入充电桩（兼容车型与共享供电配额）。
func seedCharger(t *testing.T, testURL, siteID, chargerID, resourceID string, machineTypes []string, quotaID string) {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	mts := "ARRAY["
	for i, mt := range machineTypes {
		if i > 0 {
			mts += ","
		}
		mts += "'" + mt + "'"
	}
	mts += "]"
	q := "NULL"
	if quotaID != "" {
		q = "'" + quotaID + "'"
	}
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO rcs_core.chargers (charger_id, site_id, resource_id, machine_types, power_quota_id)
		 VALUES ($1,$2,$3,`+mts+`,`+q+`)
		 ON CONFLICT (charger_id) DO UPDATE
		 SET resource_id=$3, machine_types=`+mts+`, power_quota_id=`+q,
		chargerID, siteID, resourceID); err != nil {
		t.Fatalf("插入充电桩失败: %v", err)
	}
}

// setChargingConfig 设置站点充电策略配置（固定阈值主策略 + 参数）。
func setChargingConfig(t *testing.T, store *core.Store, siteID string, threshold, energy, errMargin float64) uint64 {
	t.Helper()
	rev, err := store.SetPolicyConfig(context.Background(), siteID, core.PolicyConfigInput{
		Kind: contract.KindCharging, PolicyID: "baseline.fixed", ImplementationVersion: "1.0",
		FallbackPolicyID: "baseline.fixed", FallbackImplementationVersion: "1.0",
		Parameters: map[string]any{
			"reserveThreshold": threshold, "idleThreshold": 60.0,
			"leaveTarget": 90.0, "energyPerTask": energy, "predictionError": errMargin,
		},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("设置充电配置失败: %v", err)
	}
	return rev
}

// taskPolicyRevision 查询任务绑定的策略版本。
func taskPolicyRevision(t *testing.T, testURL, taskID string) uint64 {
	t.Helper()
	conn := pgxMustConn(t, testURL)
	var rev int64
	if err := conn.QueryRow(context.Background(),
		`SELECT policy_revision FROM rcs_core.tasks WHERE task_id=$1`, taskID).Scan(&rev); err != nil {
		t.Fatalf("查询任务策略版本失败: %v", err)
	}
	return uint64(rev)
}

// TestPolicyBatchOptimalCommit 批量最优匹配：同层任务最小费用匹配并提交（13 §3.1
// 批量最优匹配用例：每车每任务各一次，总代价最小）。
func TestPolicyBatchOptimalCommit(t *testing.T) {
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedVehicle(t, testURL, "site-a", "V-A", "dom-a", "agv")
	seedVehicle(t, testURL, "site-a", "V-B", "dom-a", "agv")
	// 代价：T1 到 V-A=1s、V-B=3s；T2 到 V-A=3s、V-B=1s → 最优匹配 T1→V-A、T2→V-B。
	seedGraphEdge(t, testURL, "site-a", "E1", "N-A", "STA-1", 1, "road-A", "cg-A", "WP-1", 1)
	seedGraphEdge(t, testURL, "site-a", "E2", "N-B", "STA-2", 1, "road-B", "cg-B", "WP-2", 1)
	seedGraphEdge(t, testURL, "site-a", "E3", "N-A", "STA-2", 3, "road-C", "cg-C", "WP-2", 1)
	seedGraphEdge(t, testURL, "site-a", "E4", "N-B", "STA-1", 3, "road-D", "cg-D", "WP-1", 1)
	for _, r := range []string{"road-A", "road-B", "road-C", "road-D"} {
		seedResourceAuth(t, testURL, "site-a", r, 1, "cg-"+strings.TrimPrefix(r, "road-"))
	}
	reportAutoVehicle(t, store, "site-a", "V-A", "N-A")
	reportAutoVehicle(t, store, "site-a", "V-B", "N-B")
	// 站点默认启用批量最优主策略。
	if _, err := store.SetPolicyConfig(ctx, "site-a", core.PolicyConfigInput{
		Kind: contract.KindAssignment, PolicyID: "batch.mincost", ImplementationVersion: "1.0",
		FallbackPolicyID: "baseline.greedy", FallbackImplementationVersion: "1.0",
		Parameters: map[string]any{"maxCandidatesPerTask": 8.0, "priorityWeight": 1.0},
		Enabled:    true,
	}); err != nil {
		t.Fatalf("设置分配配置失败: %v", err)
	}
	t1 := submitTaskAt(t, store, "site-a", "T1", "STA-1")
	t2 := submitTaskAt(t, store, "site-a", "T2", "STA-2")

	r, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{t1, t2})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	for _, d := range r.Tasks {
		if d.Status != "granted" {
			t.Fatalf("批量最优匹配应全部放行: %s %s", d.Status, d.Reason)
		}
	}
	// 每车每任务各一次：两个任务各有一条首段预约，两个车辆各自绑定。
	if n := activeReservationsOn(t, testURL, "road-A"); n != 1 {
		t.Fatalf("road-A 应有 1 条预约（T1→V-A）: %d", n)
	}
	if n := activeReservationsOn(t, testURL, "road-B"); n != 1 {
		t.Fatalf("road-B 应有 1 条预约（T2→V-B）: %d", n)
	}
}

// TestPolicyChargingProtection 电量保护与桩失联：预测扣减后低于保留阈值强制补电
// 并排除业务分配；桩失联维持占用保护（05 §1、13 §3.4 电量保护用例）。
func TestPolicyChargingProtection(t *testing.T) {
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedVehicle(t, testURL, "site-a", "V-A", "dom-a", "agv")
	seedGraphEdge(t, testURL, "site-a", "E1", "N-A", "STA", 30, "road-A", "cg-A", "WP-A", 1)
	seedResourceAuth(t, testURL, "site-a", "road-A", 1, "cg-A")
	seedResourceAuth(t, testURL, "site-a", "res-c1", 1, "cg-c1")
	seedCharger(t, testURL, "site-a", "C1", "res-c1", []string{"agv"}, "")
	// 20 - 5 - 1 = 14 < 15 → 强制补电。
	reportVehicleWithSOC(t, store, "site-a", "V-A", "N-A", 20)
	setChargingConfig(t, store, "site-a", 15, 5, 1)

	t1 := submitTaskAt(t, store, "site-a", "T1", "STA")
	r, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{t1})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	d := decisionOf(t, r, t1)
	if d.Status != "wait" || !strings.Contains(d.Reason, "候选") {
		t.Fatalf("强制补电车辆应被排除业务分配: %s %s", d.Status, d.Reason)
	}
	if n := activeReservationsOn(t, testURL, "res-c1"); n != 1 {
		t.Fatalf("强制补电应提交桩位预约: %d", n)
	}

	// 桩失联：实占保护使桩不可用，强制补电车辆落选且仍排除业务分配（05 §1.3）。
	seedVehicle(t, testURL, "site-a", "V-B", "dom-a", "agv")
	seedGraphEdge(t, testURL, "site-a", "E2", "N-B", "STA", 30, "road-B", "cg-B", "WP-B", 1)
	seedResourceAuth(t, testURL, "site-a", "road-B", 1, "cg-B")
	seedResourceAuth(t, testURL, "site-a", "res-c2", 1, "cg-c2")
	seedCharger(t, testURL, "site-a", "C2", "res-c2", []string{"agv"}, "")
	seedOccupancy(t, testURL, "site-a", "res-c2", "unknown") // 桩失联（实占保护）
	reportVehicleWithSOC(t, store, "site-a", "V-B", "N-B", 20)
	t2 := submitTaskAt(t, store, "site-a", "T2", "STA")
	r2, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{t2})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	if d2 := decisionOf(t, r2, t2); d2.Status != "wait" {
		t.Fatalf("桩失联时强制补电车辆应排除业务分配: %s %s", d2.Status, d2.Reason)
	}
	// 失联桩不新增预约（占用保护保持）。
	if n := activeReservationsOn(t, testURL, "res-c2"); n != 0 {
		t.Fatalf("失联桩不应新增预约: %d", n)
	}
}

// TestPolicyChargingContention 充电高峰争用：共享供电配额（容量 1）跨域统一计数，
// 同一配额只允许一台车充电（13 §3.4 充电高峰争用）。
func TestPolicyChargingContention(t *testing.T) {
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedVehicle(t, testURL, "site-a", "V-A", "dom-a", "agv")
	seedVehicle(t, testURL, "site-a", "V-B", "dom-b", "agv")
	seedResourceAuth(t, testURL, "site-a", "res-c1", 1, "cg-c1")
	seedResourceAuth(t, testURL, "site-a", "res-c2", 1, "cg-c2")
	seedResourceAuth(t, testURL, "site-a", "quota-1", 1, "cg-q")
	// 两个桩共享同一供电配额（同一容量对所有桩计数，03 §4）。
	seedCharger(t, testURL, "site-a", "C1", "res-c1", []string{"agv"}, "quota-1")
	seedCharger(t, testURL, "site-a", "C2", "res-c2", []string{"agv"}, "quota-1")
	reportVehicleWithSOC(t, store, "site-a", "V-A", "N-A", 20)
	reportVehicleWithSOC(t, store, "site-a", "V-B", "N-B", 21)
	setChargingConfig(t, store, "site-a", 15, 5, 1)

	// 域 A 车辆强制补电 → 占用桩 1 与共享配额。
	ta := submitTaskAt(t, store, "site-a", "TA", "STA-A")
	if _, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{ta}); err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	if n := activeReservationsOn(t, testURL, "quota-1"); n != 1 {
		t.Fatalf("配额应只允许 1 台车充电: %d", n)
	}
	// 域 B 车辆同样强制补电 → 配额已满，跨域统一计数后落选。
	tb := submitTaskAt(t, store, "site-a", "TB", "STA-B")
	if _, err := sched.ScheduleDomain(ctx, "site-a", "dom-b", []string{tb}); err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	if n := activeReservationsOn(t, testURL, "quota-1"); n != 1 {
		t.Fatalf("跨域争用后配额预约应仍为 1: %d", n)
	}
}

// slowAssignPolicy 阻塞型分配策略（超时基线接替测试注入）。
type slowAssignPolicy struct {
	calls int
}

// Assign 阻塞至预算耗尽后返回空结果（模拟主策略超时）。
func (s *slowAssignPolicy) Assign(ctx context.Context, in contract.AssignmentInput) (contract.AssignmentResult, error) {
	s.calls++
	select {
	case <-time.After(150 * time.Millisecond):
	case <-ctx.Done():
	}
	return contract.AssignmentResult{}, nil
}

// TestPolicyTimeoutFallbackIntegration 主策略阻塞超时 → 基线在预算内接替并提交，
// 晚到主策略结果不写入（13 §4.2 超时迟到结果用例）。
func TestPolicyTimeoutFallbackIntegration(t *testing.T) {
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, "site-a")
	slow := &slowAssignPolicy{}
	if err := sched.RegisterPolicy(policy.Implementation{
		ID:         contract.PolicyID{Kind: contract.KindAssignment, PolicyID: "slow", ImplementationVersion: "1.0"},
		Assignment: slow,
	}); err != nil {
		t.Fatalf("注册慢策略失败: %v", err)
	}
	sched.SetPolicyBudget(30 * time.Millisecond)
	if _, err := store.SetPolicyConfig(ctx, "site-a", core.PolicyConfigInput{
		Kind: contract.KindAssignment, PolicyID: "slow", ImplementationVersion: "1.0",
		FallbackPolicyID: "baseline.greedy", FallbackImplementationVersion: "1.0",
		Parameters: map[string]any{"maxCandidatesPerTask": 8.0},
		Enabled:    true,
	}); err != nil {
		t.Fatalf("设置分配配置失败: %v", err)
	}
	seedDomain(t, testURL, "site-a", "dom-a")
	seedVehicle(t, testURL, "site-a", "V-A", "dom-a", "agv")
	seedGraphEdge(t, testURL, "site-a", "E1", "N-A", "STA", 30, "road-A", "cg-A", "WP-A", 1)
	seedResourceAuth(t, testURL, "site-a", "road-A", 1, "cg-A")
	reportAutoVehicle(t, store, "site-a", "V-A", "N-A")
	t1 := submitTaskAt(t, store, "site-a", "T1", "STA")

	r, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{t1})
	if err != nil {
		t.Fatalf("调度失败: %v", err)
	}
	if d := decisionOf(t, r, t1); d.Status != "granted" {
		t.Fatalf("主策略超时后基线应接替放行: %s %s", d.Status, d.Reason)
	}
	if slow.calls != 1 {
		t.Fatalf("主策略应被调用一次（超时丢弃），实际 %d", slow.calls)
	}
	if n := activeReservationsOn(t, testURL, "road-A"); n != 1 {
		t.Fatalf("基线接替应提交首段预约: %d", n)
	}
}

// TestPolicyHotSwapAndOldTaskProtection 热加载切换/调参：配置版本递增、新任务绑定
// 新版本、旧任务保持原版本且其授权继续受保护（13 §5.1、§5.2）。
func TestPolicyHotSwapAndOldTaskProtection(t *testing.T) {
	ctx := context.Background()
	store, sched, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedVehicle(t, testURL, "site-a", "V-A", "dom-a", "agv")
	seedVehicle(t, testURL, "site-a", "V-B", "dom-a", "agv")
	seedGraphEdge(t, testURL, "site-a", "E1", "N-A", "STA-1", 30, "road-A", "cg-A", "WP-1", 1)
	seedGraphEdge(t, testURL, "site-a", "E2", "N-B", "STA-2", 30, "road-B", "cg-B", "WP-2", 1)
	seedResourceAuth(t, testURL, "site-a", "road-A", 1, "cg-A")
	seedResourceAuth(t, testURL, "site-a", "road-B", 1, "cg-B")
	reportAutoVehicle(t, store, "site-a", "V-A", "N-A")
	reportAutoVehicle(t, store, "site-a", "V-B", "N-B")

	// 版本 1：主策略批量最优。
	rev1, err := store.SetPolicyConfig(ctx, "site-a", core.PolicyConfigInput{
		Kind: contract.KindAssignment, PolicyID: "batch.mincost", ImplementationVersion: "1.0",
		FallbackPolicyID: "baseline.greedy", FallbackImplementationVersion: "1.0",
		Parameters: map[string]any{"maxCandidatesPerTask": 8.0},
		Enabled:    true,
	})
	if err != nil {
		t.Fatalf("设置配置失败: %v", err)
	}
	// 版本 1 下受理并调度 T1（绑定 rev1）。
	t1 := submitTaskAt(t, store, "site-a", "T1", "STA-1")
	r1, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{t1})
	if err != nil || decisionOf(t, r1, t1).Status != "granted" {
		t.Fatalf("旧版本任务应放行: %v %+v", err, r1.Tasks[0])
	}
	if got := taskPolicyRevision(t, testURL, t1); got != rev1 {
		t.Fatalf("T1 应绑定版本 %d，实际 %d", rev1, got)
	}

	// 热切换（调参/换主策略）：版本递增。
	rev2, err := store.SetPolicyConfig(ctx, "site-a", core.PolicyConfigInput{
		Kind: contract.KindAssignment, PolicyID: "baseline.greedy", ImplementationVersion: "1.0",
		FallbackPolicyID: "baseline.greedy", FallbackImplementationVersion: "1.0",
		Parameters: map[string]any{"maxCandidatesPerTask": 8.0},
		Enabled:    true,
	})
	if err != nil {
		t.Fatalf("热切换失败: %v", err)
	}
	if rev2 != rev1+1 {
		t.Fatalf("热切换应递增版本: %d → %d", rev1, rev2)
	}
	// 新版本下受理并调度 T2（绑定 rev2）。
	t2 := submitTaskAt(t, store, "site-a", "T2", "STA-2")
	r2, err := sched.ScheduleDomain(ctx, "site-a", "dom-a", []string{t2})
	if err != nil || decisionOf(t, r2, t2).Status != "granted" {
		t.Fatalf("新版本任务应放行: %v %+v", err, r2.Tasks[0])
	}
	if got := taskPolicyRevision(t, testURL, t2); got != rev2 {
		t.Fatalf("T2 应绑定版本 %d，实际 %d", rev2, got)
	}
	// 旧任务资源授权继续受保护（road-A 预约仍有效）。
	if n := activeReservationsOn(t, testURL, "road-A"); n != 1 {
		t.Fatalf("旧任务授权应保持: %d", n)
	}
}

// TestPolicyInvalidConfigRejected 非法或冲突配置拒绝：未注册策略、非法参数均被
// 拒绝，当前版本保持不变（13 §5.1 非法或冲突激活被拒绝）。
func TestPolicyInvalidConfigRejected(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")

	// 未注册策略拒绝。
	if _, err := store.SetPolicyConfig(ctx, "site-a", core.PolicyConfigInput{
		Kind: contract.KindAssignment, PolicyID: "no-such-policy", ImplementationVersion: "1.0",
		FallbackPolicyID: "baseline.greedy", FallbackImplementationVersion: "1.0",
		Enabled: true,
	}); err == nil || !strings.Contains(err.Error(), "POLICY_NOT_FOUND") {
		t.Fatalf("未注册策略应拒绝: %v", err)
	}
	// 非法参数（保留阈值 > 空闲阈值）拒绝。
	if _, err := store.SetPolicyConfig(ctx, "site-a", core.PolicyConfigInput{
		Kind: contract.KindCharging, PolicyID: "baseline.fixed", ImplementationVersion: "1.0",
		FallbackPolicyID: "baseline.fixed", FallbackImplementationVersion: "1.0",
		Parameters: map[string]any{"reserveThreshold": 20.0, "idleThreshold": 15.0},
		Enabled:    true,
	}); err == nil || !strings.Contains(err.Error(), "INVALID_PARAMS") {
		t.Fatalf("非法参数应拒绝: %v", err)
	}
	// 基线未注册拒绝（主实现停用时需兼容基线）。
	if _, err := store.SetPolicyConfig(ctx, "site-a", core.PolicyConfigInput{
		Kind: contract.KindTraffic, PolicyID: "traffic.window", ImplementationVersion: "1.0",
		FallbackPolicyID: "no-fallback", FallbackImplementationVersion: "1.0",
		Enabled: true,
	}); err == nil || !strings.Contains(err.Error(), "POLICY_NOT_FOUND") {
		t.Fatalf("未注册基线应拒绝: %v", err)
	}
	// 版本保持 0（无配置写入成功）。
	cfg, err := store.LoadPolicyConfig(ctx, "site-a", 0)
	if err != nil {
		t.Fatalf("加载配置失败: %v", err)
	}
	if cfg.Revision != 0 {
		t.Fatalf("非法配置后版本应保持 0，实际 %d", cfg.Revision)
	}
	conn := pgxMustConn(t, testURL)
	var n int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.policy_runtime_configs WHERE site_id='site-a'`).Scan(&n); err != nil {
		t.Fatalf("查询配置失败: %v", err)
	}
	if n != 0 {
		t.Fatalf("非法配置不应落库: %d", n)
	}
}
