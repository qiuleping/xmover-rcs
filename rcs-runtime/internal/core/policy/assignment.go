package policy

// 任务分配（13 §3.1）：基线按任务顺序贪心匹配并剔除已选择车辆；主策略对同层
// 任务用带容量 1 的最小费用最大流，先提高可分配数再降低总成本。同分候选稳定
// 排序，输入顺序无关，保证可重复计算。

import (
	"context"
	"sort"
	"time"

	"rcs.local/runtime/internal/core/policy/contract"
)

// ---------- 基线：贪心匹配 ----------

// GreedyAssignment 是任务分配基线（policyId "baseline.greedy"，13 §3.1 执行基线）。
type GreedyAssignment struct{}

// NewGreedyAssignment 构造贪心分配基线。
func NewGreedyAssignment() *GreedyAssignment { return &GreedyAssignment{} }

// Assign 按业务优先级升序逐任务取最小代价候选车辆（HIGH=1 先于 NORMAL=2；同分按车辆 ID 稳定排序）。
func (g *GreedyAssignment) Assign(ctx context.Context, in contract.AssignmentInput) (contract.AssignmentResult, error) {
	res := contract.AssignmentResult{}
	tasks := append([]*contract.TaskState(nil), in.Tasks...)
	sort.SliceStable(tasks, func(i, j int) bool {
		if tasks[i].Priority != tasks[j].Priority {
			return tasks[i].Priority < tasks[j].Priority
		}
		return tasks[i].TaskID < tasks[j].TaskID
	})
	assigned := make(map[string]bool)
	for _, t := range tasks {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		best, bestCost := "", time.Duration(0)
		cands := in.Candidates[t.TaskID]
		sort.Strings(cands)
		for _, vid := range cands {
			if assigned[vid] {
				continue
			}
			cost, ok := in.Costs[t.TaskID][vid]
			if !ok {
				continue
			}
			if best == "" || cost < bestCost || (cost == bestCost && vid < best) {
				best, bestCost = vid, cost
			}
		}
		if best == "" {
			res.Unassigned = append(res.Unassigned, &contract.UnassignedReason{
				TaskID: t.TaskID, Reason: "无可用候选车辆",
			})
			continue
		}
		res.Assignments = append(res.Assignments, &contract.Assignment{
			TaskID: t.TaskID, VehicleID: best, EstimatedCost: bestCost,
		})
		res.TotalCost += bestCost
		assigned[best] = true
	}
	return res, nil
}

// ---------- 主策略：稀疏批量最优匹配 ----------

// BatchAssignment 是任务分配主策略（policyId "batch.mincost"）：同层任务的最小
// 费用最大流（容量 1），先提高可分配数，再降低总成本（13 §3.1 批量最优匹配）。
type BatchAssignment struct{}

// NewBatchAssignment 构造批量匹配主策略。
func NewBatchAssignment() *BatchAssignment { return &BatchAssignment{} }

// Assign 在同层任务集合上求解最小费用最大匹配（任务与车辆容量 1；同层按 HIGH=1 优先）。
func (b *BatchAssignment) Assign(ctx context.Context, in contract.AssignmentInput) (contract.AssignmentResult, error) {
	res := contract.AssignmentResult{}
	tasks := append([]*contract.TaskState(nil), in.Tasks...)
	sort.SliceStable(tasks, func(i, j int) bool {
		if tasks[i].Priority != tasks[j].Priority {
			return tasks[i].Priority < tasks[j].Priority
		}
		return tasks[i].TaskID < tasks[j].TaskID
	})
	// 按业务优先级分层：同层求解最小费用最大流；高优先级层已占用的车辆
	// 不再进入低优先级层，避免同一车辆被跨层重复匹配。
	usedVeh := make(map[string]bool)
	for i := 0; i < len(tasks); {
		j := i
		for j < len(tasks) && tasks[j].Priority == tasks[i].Priority {
			j++
		}
		layer := tasks[i:j]
		if err := b.assignLayer(ctx, in, layer, usedVeh, &res); err != nil {
			return res, err
		}
		i = j
	}
	return res, nil
}

// assignLayer 为同层任务求解最小费用最大匹配；usedVeh 记录高优先级层已占用车辆。
func (b *BatchAssignment) assignLayer(ctx context.Context, in contract.AssignmentInput,
	layer []*contract.TaskState, usedVeh map[string]bool, res *contract.AssignmentResult) error {
	taskIDs := make([]string, 0, len(layer))
	for _, t := range layer {
		taskIDs = append(taskIDs, t.TaskID)
	}
	// 候选车辆并集（排除高优先级层已占用车辆，稳定排序）。
	vehSet := make(map[string]bool)
	for _, t := range layer {
		for _, vid := range in.Candidates[t.TaskID] {
			if !usedVeh[vid] {
				vehSet[vid] = true
			}
		}
	}
	vehicleIDs := make([]string, 0, len(vehSet))
	for vid := range vehSet {
		vehicleIDs = append(vehicleIDs, vid)
	}
	sort.Strings(vehicleIDs)

	cost := func(task, vehicle string) (time.Duration, bool) {
		if c, ok := in.Costs[task][vehicle]; ok {
			return c, true
		}
		return 0, false
	}
	matching, total := minCostMatching(ctx, taskIDs, vehicleIDs, cost)
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, taskID := range taskIDs {
		vid, ok := matching[taskID]
		if !ok {
			res.Unassigned = append(res.Unassigned, &contract.UnassignedReason{
				TaskID: taskID, Reason: "批量匹配无可用候选车辆",
			})
			continue
		}
		// 备选：同任务未选中的候选车辆（排除本次及高优先级层已占用，稳定排序，至多 2）。
		alts := make([]string, 0, 2)
		for _, c := range in.Candidates[taskID] {
			if c != vid && !usedVeh[c] {
				alts = append(alts, c)
			}
		}
		sort.Strings(alts)
		if len(alts) > 2 {
			alts = alts[:2]
		}
		res.Assignments = append(res.Assignments, &contract.Assignment{
			TaskID: taskID, VehicleID: vid,
			EstimatedCost:       in.Costs[taskID][vid],
			AlternativeVehicles: alts,
		})
		usedVeh[vid] = true
	}
	res.TotalCost += total
	return nil
}

// ---------- 最小费用最大匹配（容量 1 的稀疏二分图） ----------

// minCostMatching 在任务-车辆稀疏二分图上求最大匹配最小代价（13 §3.1 带容量 1
// 的最小费用最大流，逐条最短路增广；代价非负且同层，结果稳定）。
func minCostMatching(ctx context.Context, tasks, vehicles []string,
	cost func(task, vehicle string) (time.Duration, bool)) (map[string]string, time.Duration) {
	nT, nV := len(tasks), len(vehicles)
	// 节点编号：0 源点；1..nT 任务；nT+1..nT+nV 车辆；nT+nV+1 汇点。
	src := 0
	sink := nT + nV + 1
	n := sink + 1
	type mEdge struct {
		to, cap, rev int
		cost         time.Duration
	}
	graph := make([][]mEdge, n)
	addEdge := func(from, to, cap int, c time.Duration) {
		graph[from] = append(graph[from], mEdge{to: to, cap: cap, rev: len(graph[to]), cost: c})
		graph[to] = append(graph[to], mEdge{to: from, cap: 0, rev: len(graph[from]) - 1, cost: -c})
	}
	for i := range tasks {
		addEdge(src, 1+i, 1, 0)
	}
	for i, t := range tasks {
		for j, v := range vehicles {
			if c, ok := cost(t, v); ok {
				addEdge(1+i, 1+nT+j, 1, c)
			}
		}
	}
	for j := range vehicles {
		addEdge(1+nT+j, sink, 1, 0)
	}

	matching := make(map[string]string)
	var total time.Duration
	for {
		if err := ctx.Err(); err != nil {
			break
		}
		// SPFA 最短路（残余图上允许负边）。
		const inf = time.Duration(1<<62 - 1)
		dist := make([]time.Duration, n)
		inQueue := make([]bool, n)
		prevV, prevE := make([]int, n), make([]int, n)
		for i := range dist {
			dist[i] = inf
		}
		dist[src] = 0
		queue := []int{src}
		inQueue[src] = true
		for len(queue) > 0 {
			u := queue[0]
			queue = queue[1:]
			inQueue[u] = false
			for ei, e := range graph[u] {
				if e.cap > 0 && dist[u]+e.cost < dist[e.to] {
					dist[e.to] = dist[u] + e.cost
					prevV[e.to] = u
					prevE[e.to] = ei
					if !inQueue[e.to] {
						inQueue[e.to] = true
						queue = append(queue, e.to)
					}
				}
			}
		}
		if dist[sink] == inf {
			break // 无可增广路径：最大匹配完成
		}
		// 沿增广路径推送 1 单位流量并更新残余图。
		v := sink
		for v != src {
			u := prevV[v]
			ei := prevE[v]
			graph[u][ei].cap--
			rev := graph[u][ei].rev
			graph[v][rev].cap++
			v = u
		}
		total += dist[sink]
	}
	// 由任务→车辆边的最终流量识别配对（已推流边 cap 为 0；残余图反向边可能重排）。
	for i, t := range tasks {
		for _, e := range graph[1+i] {
			if e.to >= 1+nT && e.to <= nT+nV && e.cap == 0 {
				matching[t] = vehicles[e.to-(1+nT)]
				break
			}
		}
	}
	return matching, total
}
