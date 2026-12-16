// Package core 实现 rcs-core 站点调度核心：任务与流程状态机、等待态控制、
// 持久投影与事务 Outbox（D05）。发令与调度在 D13/D14 闭环。
package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// requestDigest 对任务参数做归一化摘要：有序动作、优先级与派车约束。
// 同键同参返回已有结果，同键异参按业务冲突拒绝（09WMS对接架构 §2）。
func requestDigest(t *rcsv1.TaskSpec) (string, error) {
	norm := struct {
		Actions     []string `json:"actions"`
		Priority    int32    `json:"priority"`
		Vehicle     string   `json:"vehicle"`
		MachineType string   `json:"machineType"`
		CarrierNos  []string `json:"carrierNos"`
	}{Priority: int32(t.GetPriorityClass())}
	prog := t.GetProgram()
	if prog != nil {
		norm.Vehicle = prog.GetRequestedVehicleId()
		norm.MachineType = prog.GetRequiredMachineType()
		norm.CarrierNos = append([]string(nil), prog.GetCarrierNos()...)
		sort.Strings(norm.CarrierNos)
	}
	for _, a := range prog.GetActions() {
		norm.Actions = append(norm.Actions, fmt.Sprintf("%d|%s|%d",
			a.GetType(), a.GetExternalStationCode(), a.GetLayer()))
	}
	raw, err := json.Marshal(norm)
	if err != nil {
		return "", fmt.Errorf("归一化摘要失败: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16]), nil
}

// waitLikeState 判断任务处于可等待控制状态：已受理、等待依赖或待调度。
// V2.13 取消与改优先级仅允许 wait 且无生效授权（D05 授权检查由 D13 闭环）。
func waitLikeState(s rcsv1.TaskState) bool {
	switch s {
	case rcsv1.TaskState_TASK_ACCEPTED,
		rcsv1.TaskState_TASK_WAITING_DEPENDENCY,
		rcsv1.TaskState_TASK_READY:
		return true
	}
	return false
}

// terminalState 判断任务是否已进入终态。
func terminalState(s rcsv1.TaskState) bool {
	switch s {
	case rcsv1.TaskState_TASK_SUCCEEDED,
		rcsv1.TaskState_TASK_FAILED,
		rcsv1.TaskState_TASK_CANCELED:
		return true
	}
	return false
}

// wmsStateFor 把内部任务状态映射为 WMS 投影状态。
// 内部暂停、取消处理中保持最近一次已确认投影（02任务模型 §3）。
func wmsStateFor(s rcsv1.TaskState) string {
	switch s {
	case rcsv1.TaskState_TASK_SUCCEEDED:
		return "finished"
	case rcsv1.TaskState_TASK_FAILED:
		return "failed"
	case rcsv1.TaskState_TASK_CANCELED:
		return "cancel"
	default:
		return "wait"
	}
}

// resolveDependencies 校验依赖图：前驱存在且同站点，并检测循环。
// 组内任务用预分配的 taskId 组成依赖图；批次前驱解析为同站点已受理批次。
func resolveDependencies(ctx context.Context, tx store.Tx, siteID string,
	tasks []*rcsv1.TaskSpec, ids map[string]string) (map[string][]string, error) {
	graph := make(map[string][]string) // taskId → 前驱 taskId 列表
	for _, t := range tasks {
		taskID := ids[t.GetExternalTaskId()]
		for _, dep := range t.GetDependencies() {
			switch p := dep.GetPredecessor().(type) {
			case *rcsv1.TaskDependency_TaskId:
				// 组内优先：taskId 字段按组内任务外部键解析为预分配 ID。
				if tid, ok := ids[p.TaskId]; ok {
					graph[taskID] = append(graph[taskID], tid)
					continue
				}
				// 组外引用必须已受理且同站点（跨站点引用拒绝）。
				ok, err := taskExistsInSite(ctx, tx, siteID, p.TaskId)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, status.Errorf(codes.InvalidArgument,
						"INVALID_TASK_DEPENDENCY: 前驱任务 %s 不存在", p.TaskId)
				}
				graph[taskID] = append(graph[taskID], p.TaskId)
			case *rcsv1.TaskDependency_BatchExternalTaskId:
				ok, err := batchExistsInSite(ctx, tx, siteID, p.BatchExternalTaskId)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, status.Errorf(codes.InvalidArgument,
						"INVALID_TASK_DEPENDENCY: 前驱批次 %s 不存在", p.BatchExternalTaskId)
				}
				// 批次前驱的完成条件按批次终态在 D05 简化处理：仅校验存在。
			}
		}
	}
	// 组内任务之间用预分配 ID 建图后 DFS 检测循环。
	if err := detectCycle(graph); err != nil {
		return nil, err
	}
	return graph, nil
}

// detectCycle 在依赖图中检测循环（DFS 三色标记）。
func detectCycle(graph map[string][]string) error {
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := make(map[string]int, len(graph))
	var visit func(string) error
	visit = func(id string) error {
		color[id] = gray
		for _, next := range graph[id] {
			switch color[next] {
			case gray:
				return status.Errorf(codes.InvalidArgument,
					"INVALID_TASK_DEPENDENCY: 依赖成环（%s 依赖 %s）", id, next)
			case white:
				if err := visit(next); err != nil {
					return err
				}
			}
		}
		color[id] = black
		return nil
	}
	// 按稳定顺序访问，保证报错可复现。
	ids := make([]string, 0, len(graph))
	for id := range graph {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if color[id] == white {
			if err := visit(id); err != nil {
				return err
			}
		}
	}
	return nil
}

// taskExistsInSite 检查任务在同站点存在（跨站点引用被拒绝）。
func taskExistsInSite(ctx context.Context, tx store.Tx, siteID, taskID string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM rcs_core.tasks WHERE task_id = $1 AND site_id = $2)`,
		taskID, siteID).Scan(&ok)
	return ok, err
}

// batchExistsInSite 检查批次在同站点存在。
func batchExistsInSite(ctx context.Context, tx store.Tx, siteID, externalBatchID string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM rcs_core.batches WHERE external_batch_id = $1 AND site_id = $2)`,
		externalBatchID, siteID).Scan(&ok)
	return ok, err
}
