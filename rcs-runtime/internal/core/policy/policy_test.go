package policy

// D15 策略单测（无 PG）：注册表（重复键装配错误/参数校验）、有界执行（超时转
// 基线/panic 恢复/持续超限暂停）、批量最优匹配、稳定排序、A* 绕行与充电阈值/配额。

import (
	"context"
	"testing"
	"time"

	"rcs.local/runtime/internal/core/policy/contract"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// newTestRegistry 构造带内置实现的注册表。
func newTestRegistry(t *testing.T) *Registry {
	t.Helper()
	reg := NewRegistry()
	if err := RegisterDefaults(reg); err != nil {
		t.Fatalf("注册内置策略失败: %v", err)
	}
	return reg
}

// TestRegistryDuplicate 重复注册同一完整策略键 → 装配错误（13 §2）。
func TestRegistryDuplicate(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(Implementation{
		ID:         contract.PolicyID{Kind: contract.KindAssignment, PolicyID: "x", ImplementationVersion: "1.0"},
		Assignment: NewGreedyAssignment(),
	}); err != nil {
		t.Fatalf("首次注册失败: %v", err)
	}
	if err := reg.Register(Implementation{
		ID:         contract.PolicyID{Kind: contract.KindAssignment, PolicyID: "x", ImplementationVersion: "1.0"},
		Assignment: NewGreedyAssignment(),
	}); err == nil {
		t.Fatalf("重复注册应报装配错误")
	}
	// 类别接口缺失。
	if err := reg.Register(Implementation{
		ID: contract.PolicyID{Kind: contract.KindRoute, PolicyID: "y", ImplementationVersion: "1.0"},
	}); err == nil {
		t.Fatalf("缺失路径接口应报装配错误")
	}
	// 未注册查找。
	if _, ok := reg.Lookup(contract.KindAssignment, "none", "1.0", "v1"); ok {
		t.Fatalf("未注册策略不应找到")
	}
}

// TestRegistryParamsValidation 参数校验：充电阈值相互约束（05 §1）。
func TestRegistryParamsValidation(t *testing.T) {
	reg := newTestRegistry(t)
	if err := reg.ValidateParams(contract.KindCharging, "charging.rolling", "1.0", "v1",
		map[string]any{"reserveThreshold": 20.0, "idleThreshold": 15.0}); err == nil {
		t.Fatalf("reserve > idle 应校验失败")
	}
	if err := reg.ValidateParams(contract.KindCharging, "charging.rolling", "1.0", "v1",
		map[string]any{"reserveThreshold": 15.0, "idleThreshold": 60.0, "energyPerTask": 5.0}); err != nil {
		t.Fatalf("合法参数应通过: %v", err)
	}
}

// slowAssignment 阻塞型分配策略（超时测试注入）。
type slowAssignment struct {
	block time.Duration
	calls int
}

func (s *slowAssignment) Assign(ctx context.Context, in contract.AssignmentInput) (contract.AssignmentResult, error) {
	s.calls++
	select {
	case <-time.After(s.block):
	case <-ctx.Done():
		return contract.AssignmentResult{}, ctx.Err()
	}
	return contract.AssignmentResult{}, nil
}

// TestExecutorTimeoutFallback 主策略阻塞超时 → 基线接替，晚到结果丢弃（13 §4.2）。
func TestExecutorTimeoutFallback(t *testing.T) {
	reg := newTestRegistry(t)
	slow := &slowAssignment{block: 150 * time.Millisecond}
	if err := reg.Register(Implementation{
		ID:         contract.PolicyID{Kind: contract.KindAssignment, PolicyID: "slow", ImplementationVersion: "1.0"},
		Assignment: slow,
	}); err != nil {
		t.Fatalf("注册慢策略失败: %v", err)
	}
	exec := NewExecutor()
	in := contract.AssignmentInput{
		Tasks:      []*contract.TaskState{{TaskID: "T1", Priority: rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL}},
		Candidates: map[string][]string{"T1": {"V1"}},
		Costs:      map[string]map[string]time.Duration{"T1": {"V1": time.Second}},
		Params:     contract.AssignmentParams{MaxCandidatesPerTask: 8},
		Now:        time.Now(),
	}
	// 主策略超时 → 转基线（基线贪心完成匹配）。
	res, outcome, err := exec.Assignment(context.Background(),
		contract.PolicyID{Kind: contract.KindAssignment, PolicyID: "slow", ImplementationVersion: "1.0"}.Key(),
		30*time.Millisecond,
		func(ctx context.Context) (contract.AssignmentResult, error) { return slow.Assign(ctx, in) })
	if outcome != OutcomeTimeout {
		t.Fatalf("慢策略应超时: outcome=%v err=%v", outcome, err)
	}
	// 基线接替：任务 T1 分配到 V1。
	baseline, _ := reg.Lookup(contract.KindAssignment, "baseline.greedy", "1.0", "v1")
	bref := contract.AssignmentInput{
		Tasks:      []*contract.TaskState{{TaskID: "T1", Priority: rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL}},
		Candidates: map[string][]string{"T1": {"V1"}},
		Costs:      map[string]map[string]time.Duration{"T1": {"V1": time.Second}},
		Params:     contract.AssignmentParams{MaxCandidatesPerTask: 8},
		Now:        time.Now(),
	}
	// 晚到结果不写入（outcome 为 timeout，调用方不采纳主策略结果）。
	if len(res.Assignments) != 0 {
		t.Fatalf("超时结果应丢弃: %+v", res)
	}
	bres, err := baseline.Assignment.Assign(context.Background(), bref)
	if err != nil || len(bres.Assignments) != 1 || bres.Assignments[0].VehicleID != "V1" {
		t.Fatalf("基线应接替分配: %v %+v", err, bres)
	}
}

// TestExecutorPanic 策略调用内 panic 在调用边界恢复（13 §4.1）。
func TestExecutorPanic(t *testing.T) {
	exec := NewExecutor()
	_, outcome, _ := exec.Assignment(context.Background(), "panic-key", 100*time.Millisecond,
		func(ctx context.Context) (contract.AssignmentResult, error) {
			panic("boom")
		})
	if outcome != OutcomePanic {
		t.Fatalf("panic 应分类为 OutcomePanic，实际 %v", outcome)
	}
}

// TestExecutorSuspension 连续超限后暂停接收该实现（转基线，13 §4.1）。
func TestExecutorSuspension(t *testing.T) {
	exec := NewExecutor()
	blocking := func(ctx context.Context) (contract.AssignmentResult, error) {
		select {
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
		}
		return contract.AssignmentResult{}, nil
	}
	for i := 0; i < maxConsecutiveFailures; i++ {
		_, outcome, _ := exec.Assignment(context.Background(), "sus-key", 20*time.Millisecond, blocking)
		if outcome != OutcomeTimeout {
			t.Fatalf("第 %d 次应超时: %v", i+1, outcome)
		}
	}
	// 达到连续失败上限后暂停：新请求直接返回 OutcomeSuspended。
	_, outcome, _ := exec.Assignment(context.Background(), "sus-key", 20*time.Millisecond, blocking)
	if outcome != OutcomeSuspended {
		t.Fatalf("持续超限后应暂停接收: %v", outcome)
	}
}

// TestAssignmentBatchOptimal 批量最优匹配：T1 配 V2、T2 配 V1，总代价最小（13 §3.1）。
func TestAssignmentBatchOptimal(t *testing.T) {
	b := NewBatchAssignment()
	in := contract.AssignmentInput{
		Tasks: []*contract.TaskState{
			{TaskID: "T1", Priority: rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL},
			{TaskID: "T2", Priority: rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL},
		},
		Candidates: map[string][]string{"T1": {"V1", "V2"}, "T2": {"V1", "V2"}},
		Costs: map[string]map[string]time.Duration{
			"T1": {"V1": time.Second, "V2": 2 * time.Second},
			"T2": {"V1": 3 * time.Second, "V2": 20 * time.Second},
		},
		Params: contract.AssignmentParams{MaxCandidatesPerTask: 8},
		Now:    time.Now(),
	}
	res, err := b.Assign(context.Background(), in)
	if err != nil {
		t.Fatalf("批量匹配失败: %v", err)
	}
	got := map[string]string{}
	for _, a := range res.Assignments {
		got[a.TaskID] = a.VehicleID
	}
	if got["T1"] != "V2" || got["T2"] != "V1" {
		t.Fatalf("最优匹配应为 T1→V2、T2→V1，实际 %+v", got)
	}
	if res.TotalCost != 5*time.Second {
		t.Fatalf("总代价应为 5s，实际 %v", res.TotalCost)
	}
	if len(res.Unassigned) != 0 {
		t.Fatalf("不应有未分配: %+v", res.Unassigned)
	}
}

// TestAssignmentGreedyStable 同分车辆颠倒输入顺序候选次序一致（可重复计算）。
func TestAssignmentGreedyStable(t *testing.T) {
	g := NewGreedyAssignment()
	mk := func(taskOrder []string) contract.AssignmentResult {
		tasks := make([]*contract.TaskState, 0, len(taskOrder))
		for _, id := range taskOrder {
			tasks = append(tasks, &contract.TaskState{TaskID: id, Priority: rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL})
		}
		in := contract.AssignmentInput{
			Tasks: tasks,
			Candidates: map[string][]string{
				"T1": {"V1", "V2"}, "T2": {"V1", "V2"},
			},
			Costs: map[string]map[string]time.Duration{
				"T1": {"V1": time.Second, "V2": time.Second},
				"T2": {"V1": time.Second, "V2": time.Second},
			},
			Params: contract.AssignmentParams{MaxCandidatesPerTask: 8},
			Now:    time.Now(),
		}
		res, err := g.Assign(context.Background(), in)
		if err != nil {
			t.Fatalf("贪心分配失败: %v", err)
		}
		return res
	}
	r1 := mk([]string{"T1", "T2"})
	r2 := mk([]string{"T2", "T1"})
	key := func(r contract.AssignmentResult) string {
		out := ""
		for _, a := range r.Assignments {
			out += a.TaskID + "->" + a.VehicleID + ";"
		}
		return out
	}
	if key(r1) != key(r2) {
		t.Fatalf("输入顺序颠倒候选次序应一致: %s vs %s", key(r1), key(r2))
	}
}

// TestAssignmentPriorityHighFirst 高优先级先分配：HIGH=1 必须先于 NORMAL=2，
// 只有一台候选车时 NORMAL 任务应保持未分配（proto 优先级枚举与核心 SQL 均为升序）。
func TestAssignmentPriorityHighFirst(t *testing.T) {
	for _, tc := range []struct {
		name string
		pol  contract.AssignmentPolicy
	}{
		{name: "greedy", pol: NewGreedyAssignment()},
		{name: "batch", pol: NewBatchAssignment()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := contract.AssignmentInput{
				Tasks: []*contract.TaskState{
					{TaskID: "T-normal", Priority: rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL},
					{TaskID: "T-high", Priority: rcsv1.TaskPriorityClass_TASK_PRIORITY_HIGH},
				},
				Candidates: map[string][]string{
					"T-normal": {"V1"},
					"T-high":   {"V1"},
				},
				Costs: map[string]map[string]time.Duration{
					"T-normal": {"V1": time.Second},
					"T-high":   {"V1": time.Second},
				},
				Params: contract.AssignmentParams{MaxCandidatesPerTask: 8},
				Now:    time.Now(),
			}
			res, err := tc.pol.Assign(context.Background(), in)
			if err != nil {
				t.Fatalf("分配失败: %v", err)
			}
			if len(res.Assignments) != 1 || res.Assignments[0].TaskID != "T-high" {
				t.Fatalf("应只分配高优先级任务 T-high，实际 %+v", res.Assignments)
			}
		})
	}
}

// TestTrafficPriorityHighFirst 交通请求排序与 proto 一致：HIGH=1 先于 NORMAL=2。
func TestTrafficPriorityHighFirst(t *testing.T) {
	got := orderRequests(contract.TrafficInput{Requests: []*contract.TrafficRequest{
		{TaskID: "T-normal", Priority: int32(rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL)},
		{TaskID: "T-high", Priority: int32(rcsv1.TaskPriorityClass_TASK_PRIORITY_HIGH)},
	}})
	if len(got) != 2 || got[0].TaskID != "T-high" {
		t.Fatalf("交通请求应高优先级在前，实际 %+v", got)
	}
}

// testSnapshot 构造一个两节点两通道的小快照（路径测试用）。
func testSnapshot(t *testing.T) *contract.Snapshot {
	t.Helper()
	snap := &contract.Snapshot{
		SiteID:     "site-a",
		Domains:    map[string]*contract.DomainState{},
		Tasks:      map[string]*contract.TaskState{},
		Vehicles:   map[string]*contract.VehicleState{},
		GraphEdges: map[string]*contract.GraphEdge{},
		Resources:  map[string]*contract.ResourceView{},
		WaitPoints: map[string]*contract.WaitPointView{},
		Chargers:   map[string]*contract.ChargerView{},
	}
	// 主通道 N-A → N-B（资源 r1）与绕行 N-A → N-C → N-B（资源 r2/r3）。
	snap.GraphEdges["e1"] = &contract.GraphEdge{EdgeID: "e1", StartNode: "N-A", EndNode: "N-B", Cost: time.Second, ResourceID: "r1", ConflictGroupID: "cg1", WaitPointID: "WP-B", WaitCapacity: 1}
	snap.GraphEdges["e2"] = &contract.GraphEdge{EdgeID: "e2", StartNode: "N-A", EndNode: "N-C", Cost: 3 * time.Second, ResourceID: "r2", ConflictGroupID: "cg2", WaitPointID: "WP-C", WaitCapacity: 1}
	snap.GraphEdges["e3"] = &contract.GraphEdge{EdgeID: "e3", StartNode: "N-C", EndNode: "N-B", Cost: 2 * time.Second, ResourceID: "r3", ConflictGroupID: "cg2", WaitPointID: "WP-B", WaitCapacity: 1}
	for _, rid := range []string{"r1", "r2", "r3"} {
		snap.Resources[rid] = &contract.ResourceView{ResourceID: rid, Capacity: 1, State: "RELEASED"}
	}
	return snap
}

// TestRouteAStarBlocked 封闭原最短边保留备选通道：A* 绕行（13 §3.2）。
func TestRouteAStarBlocked(t *testing.T) {
	snap := testSnapshot(t)
	a := NewAStarRoute()
	v := &contract.VehicleState{VehicleID: "V1", PositionNode: "N-A", MachineType: "agv"}
	in := contract.RouteInput{
		Snapshot: snap, Vehicle: v, GoalNode: "N-B", MachineType: "agv",
		Blocked: map[string]bool{"r1": true}, K: 2, Now: time.Now(),
	}
	res, err := a.Plan(context.Background(), in)
	if err != nil || len(res.Routes) == 0 {
		t.Fatalf("A* 应找到绕行路径: %v %+v", err, res)
	}
	first := res.Routes[0]
	if first.Edges[0].EdgeID != "e2" {
		t.Fatalf("封闭主通道后应走 e2 绕行，实际首边 %s", first.Edges[0].EdgeID)
	}
	if first.Cost != 5*time.Second {
		t.Fatalf("绕行代价应为 5s，实际 %v", first.Cost)
	}
	// 主通道未封时走最短边。
	res2, err := a.Plan(context.Background(), contract.RouteInput{
		Snapshot: snap, Vehicle: v, GoalNode: "N-B", MachineType: "agv", K: 2, Now: time.Now(),
	})
	if err != nil || len(res2.Routes) == 0 || res2.Routes[0].Edges[0].EdgeID != "e1" {
		t.Fatalf("未封路应走最短边 e1: %v %+v", err, res2)
	}
}

// TestRouteSameNodeCompletes 起点即目标时返回 0 代价空路线，而不是“无可行路径”。
// 覆盖 Dijkstra 与 A* 两个实现，避免车辆原地接同工位任务时反复重试到超时。
func TestRouteSameNodeCompletes(t *testing.T) {
	snap := testSnapshot(t)
	v := &contract.VehicleState{VehicleID: "V1", PositionNode: "N-A", MachineType: "agv"}
	for _, tc := range []struct {
		name string
		pol  contract.RoutePlanner
	}{
		{name: "dijkstra", pol: NewDijkstraRoute()},
		{name: "astar", pol: NewAStarRoute()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tc.pol.Plan(context.Background(), contract.RouteInput{
				Snapshot: snap, Vehicle: v, GoalNode: "N-A", MachineType: "agv", K: 2, Now: time.Now(),
			})
			if err != nil {
				t.Fatalf("同节点路径失败: %v", err)
			}
			if res.Reason != "" {
				t.Fatalf("同节点不应返回无解原因: %s", res.Reason)
			}
			if len(res.Routes) != 1 {
				t.Fatalf("同节点应返回一条空路线，实际 %d 条", len(res.Routes))
			}
			if len(res.Routes[0].Edges) != 0 || res.Routes[0].Cost != 0 {
				t.Fatalf("同节点路线应为 0 代价空边集，实际 %+v", res.Routes[0])
			}
		})
	}
}

// TestChargingFixedThreshold 固定阈值：低于保留阈值强制补电、健康不补、过期暂停
// 业务分配（05 §1、13 §3.4 电量保护）。
func TestChargingFixedThreshold(t *testing.T) {
	f := NewFixedThresholdCharging()
	now := time.Now()
	in := contract.ChargingInput{
		SiteID: "site-a", DomainID: "dom-a", Now: now,
		Params: contract.ChargingParams{ReserveThreshold: 15, IdleThreshold: 60, EnergyPerTask: 5, PredictionError: 1},
		Chargers: []*contract.ChargerView{
			{ChargerID: "C1", ResourceID: "res-c1", MachineTypes: []string{"agv"}, Capacity: 1, Used: 0},
		},
		Vehicles: []*contract.VehicleState{
			// 20 - 5 - 1 = 14 < 15 → 强制补电。
			{VehicleID: "V-low", MachineType: "agv", SocPercent: ptrFloat(20), ObservedAt: now},
			// 70 - 5 - 1 = 64 ≥ 60 → 健康不补。
			{VehicleID: "V-ok", MachineType: "agv", SocPercent: ptrFloat(70), ObservedAt: now},
			// 电量观测过期 → 暂停业务分配。
			{VehicleID: "V-stale", MachineType: "agv", SocPercent: ptrFloat(10), ObservedAt: now.Add(-time.Minute)},
		},
	}
	res, err := f.Recommend(context.Background(), in)
	if err != nil {
		t.Fatalf("充电策略失败: %v", err)
	}
	var lowForced, okCount, staleRejected bool
	for _, d := range res.Decisions {
		if d.VehicleID == "V-low" && d.Forced {
			lowForced = true
		}
		if d.VehicleID == "V-ok" {
			okCount = true
		}
	}
	for _, r := range res.Rejected {
		if r.VehicleID == "V-stale" {
			staleRejected = true
		}
	}
	if !lowForced {
		t.Fatalf("V-low（预测 14%%）应强制补电: %+v", res.Decisions)
	}
	if okCount {
		t.Fatalf("V-ok（预测 64%%）不应补电: %+v", res.Decisions)
	}
	if !staleRejected {
		t.Fatalf("过期电量车辆应暂停业务分配: %+v", res.Rejected)
	}
}

// TestChargingRollingQuota 充电高峰争用：共享供电配额（容量 1）只允许一台车同时
// 充电，第二台落选（13 §3.4、05 §1.3）。
func TestChargingRollingQuota(t *testing.T) {
	r := NewRollingCharging()
	now := time.Now()
	in := contract.ChargingInput{
		SiteID: "site-a", DomainID: "dom-a", Now: now,
		Params: contract.ChargingParams{ReserveThreshold: 15, IdleThreshold: 60, EnergyPerTask: 5, PredictionError: 1},
		Chargers: []*contract.ChargerView{
			{ChargerID: "C1", ResourceID: "res-c1", MachineTypes: []string{"agv"}, Capacity: 1, PowerQuotaID: "quota-1"},
			{ChargerID: "C2", ResourceID: "res-c2", MachineTypes: []string{"agv"}, Capacity: 1, PowerQuotaID: "quota-1"},
		},
		Vehicles: []*contract.VehicleState{
			{VehicleID: "V1", MachineType: "agv", SocPercent: ptrFloat(20), ObservedAt: now},
			{VehicleID: "V2", MachineType: "agv", SocPercent: ptrFloat(21), ObservedAt: now},
		},
	}
	res, err := r.Recommend(context.Background(), in)
	if err != nil {
		t.Fatalf("充电策略失败: %v", err)
	}
	if len(res.Decisions) != 1 {
		t.Fatalf("共享配额只允许一台车充电，实际 %d: %+v", len(res.Decisions), res.Decisions)
	}
	rejected := false
	for _, rj := range res.Rejected {
		if rj.Reason != "" {
			rejected = true
		}
	}
	if !rejected {
		t.Fatalf("第二台车应因配额落选: %+v", res.Rejected)
	}
}

// TestChargingQuotaCapacity 配额容量取自快照：容量 2 时两台车可并行补电、第三台因
// 配额落选；容量缺省或非法（<=0）回落到 1，保持既有单配额串行语义（AL21-04、N09）。
func TestChargingQuotaCapacity(t *testing.T) {
	policies := []struct {
		name string
		p    contract.ChargingPolicy
	}{
		{name: "fixed", p: NewFixedThresholdCharging()},
		{name: "rolling", p: NewRollingCharging()},
	}
	cases := []struct {
		name     string
		capacity int32
		want     int // 预期本轮可补电台数
	}{
		{name: "容量2", capacity: 2, want: 2},
		{name: "容量1", capacity: 1, want: 1},
		{name: "缺省回落到1", capacity: 0, want: 1},
		{name: "非法负值回落到1", capacity: -3, want: 1},
	}
	for _, pol := range policies {
		for _, c := range cases {
			now := time.Now()
			chargers := []*contract.ChargerView{
				{ChargerID: "C1", ResourceID: "res-c1", MachineTypes: []string{"agv"},
					Capacity: 1, PowerQuotaID: "quota-1", PowerQuotaCapacity: c.capacity},
				{ChargerID: "C2", ResourceID: "res-c2", MachineTypes: []string{"agv"},
					Capacity: 1, PowerQuotaID: "quota-1", PowerQuotaCapacity: c.capacity},
				{ChargerID: "C3", ResourceID: "res-c3", MachineTypes: []string{"agv"},
					Capacity: 1, PowerQuotaID: "quota-1", PowerQuotaCapacity: c.capacity},
			}
			in := contract.ChargingInput{
				SiteID: "site-a", DomainID: "dom-a", Now: now, Chargers: chargers,
				Params: contract.ChargingParams{ReserveThreshold: 15, IdleThreshold: 60, EnergyPerTask: 5, PredictionError: 1},
				Vehicles: []*contract.VehicleState{
					{VehicleID: "V1", MachineType: "agv", SocPercent: ptrFloat(20), ObservedAt: now},
					{VehicleID: "V2", MachineType: "agv", SocPercent: ptrFloat(21), ObservedAt: now},
					{VehicleID: "V3", MachineType: "agv", SocPercent: ptrFloat(22), ObservedAt: now},
				},
			}
			res, err := pol.p.Recommend(context.Background(), in)
			if err != nil {
				t.Fatalf("%s/%s: 充电策略失败: %v", pol.name, c.name, err)
			}
			if len(res.Decisions) != c.want {
				t.Fatalf("%s/%s: 应有 %d 台车补电，实际 %d: %+v", pol.name, c.name, c.want, len(res.Decisions), res.Decisions)
			}
			if want := 3 - c.want; len(res.Rejected) != want {
				t.Fatalf("%s/%s: 应有 %d 台车落选，实际 %d: %+v", pol.name, c.name, want, len(res.Rejected), res.Rejected)
			}
		}
	}
}

// ptrFloat 构造 float64 指针。
func ptrFloat(v float64) *float64 { return &v }

// TestTrafficBlockerVehicleLess cargoTransfer 无车持有：资源容量被占时必须带出
// 预约/交接单身份，不能只留“容量已满”而没有阻塞者（D12-P1-a）。
func TestTrafficBlockerVehicleLess(t *testing.T) {
	snap := &contract.Snapshot{
		Resources: map[string]*contract.ResourceView{
			"clift-platform-01": {
				ResourceID: "clift-platform-01", Capacity: 1, Used: 1, State: "RESERVED",
				// 无车持有：源车已退出，平台由运输单持有。
				Holders: []contract.Holder{{
					ReservationID: "res-ct-1", HandoffID: "ho-ct-1",
				}},
			},
		},
	}
	in := contract.TrafficInput{
		Snapshot: snap,
		Now:      time.Now(),
		Requests: []*contract.TrafficRequest{{
			TaskID: "T-1", VehicleID: "AGV-1", Priority: 2,
			Route: &contract.Route{Edges: []*contract.GraphEdge{{
				EdgeID: "E-1", ResourceID: "clift-platform-01", Cost: time.Second,
			}}},
		}},
	}
	res, err := NewSequentialTraffic().Schedule(context.Background(), in)
	if err != nil {
		t.Fatalf("交通调度失败: %v", err)
	}
	if len(res.Waits) != 1 || len(res.Grants) != 0 {
		t.Fatalf("容量已满应等待: %+v", res)
	}
	w := res.Waits[0]
	if w.BlockerVehicleID != "" || w.BlockerTaskID != "" {
		t.Fatalf("无车持有不应伪造车辆/任务: %+v", w)
	}
	if w.BlockerReservationID != "res-ct-1" || w.BlockerHandoffID != "ho-ct-1" {
		t.Fatalf("无车持有身份丢失: %+v", w)
	}
}
