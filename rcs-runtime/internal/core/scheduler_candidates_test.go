package core

// D15 候选车选择回归：候选必须按到达代价升序截断，K 读取调度配置
// maxCandidatesPerTask，而不是按车辆 ID 取前 K。

import (
	"testing"
	"time"

	"rcs.local/runtime/internal/core/policy/contract"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// candidateSnapshot 构造 10 台同域自动车，V10 离目标最近、V01 最远。
func candidateSnapshot(now time.Time) *contract.Snapshot {
	snap := &contract.Snapshot{
		SiteID:     "site-a",
		BuiltAt:    now,
		Tasks:      map[string]*contract.TaskState{},
		Vehicles:   map[string]*contract.VehicleState{},
		GraphEdges: map[string]*contract.GraphEdge{},
		Resources:  map[string]*contract.ResourceView{},
		WaitPoints: map[string]*contract.WaitPointView{},
	}
	for i := 1; i <= 10; i++ {
		vid := "V" + twoDigits(i)
		snap.Vehicles[vid] = &contract.VehicleState{
			VehicleID:    vid,
			DomainID:     "dom-a",
			MachineType:  "agv",
			Mode:         rcsv1.DeviceSnapshot_AUTOMATIC,
			PositionNode: "P" + twoDigits(i),
			ObservedAt:   now,
		}
		snap.GraphEdges["e-"+vid] = &contract.GraphEdge{
			EdgeID: "e-" + vid, StartNode: "P" + twoDigits(i), EndNode: "S",
			Cost: time.Duration(11-i) * time.Second, ResourceID: "r-" + vid,
			WaitPointID: "wp-S", WaitCapacity: 10,
		}
	}
	return snap
}

// twoDigits 返回 01..10 的稳定编号，避免字符串排序与数值排序混淆。
func twoDigits(n int) string {
	if n < 10 {
		return "0" + string(rune('0'+n))
	}
	return "10"
}

// TestBuildAssignmentMatrixCostFirst 候选按代价升序截断，K 来自配置。
func TestBuildAssignmentMatrixCostFirst(t *testing.T) {
	now := time.Now()
	snap := candidateSnapshot(now)
	task := &contract.TaskState{TaskID: "T1", StationNode: "S", Priority: rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL}
	sc := &Scheduler{}

	for _, tc := range []struct {
		name string
		k    int32
		want []string
	}{
		{name: "k3", k: 3, want: []string{"V10", "V09", "V08"}},
		{name: "k8", k: 8, want: []string{"V10", "V09", "V08", "V07", "V06", "V05", "V04", "V03"}},
		{name: "default-zero", k: 0, want: []string{"V10", "V09", "V08", "V07", "V06", "V05", "V04", "V03"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cands, costs := sc.buildAssignmentMatrix(snap, "dom-a", []*TaskState{task}, nil, now,
				contract.AssignmentParams{MaxCandidatesPerTask: tc.k})
			got := cands["T1"]
			if len(got) != len(tc.want) {
				t.Fatalf("候选数应为 %d，实际 %v", len(tc.want), got)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("第 %d 个候选应为 %s，实际 %v", i, tc.want[i], got)
				}
			}
			for _, vid := range got {
				if _, ok := costs["T1"][vid]; !ok {
					t.Fatalf("候选 %s 缺少代价", vid)
				}
			}
		})
	}
}
