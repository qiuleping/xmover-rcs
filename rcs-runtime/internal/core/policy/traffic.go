package policy

// 交通管制（13 §3.3）：滚动时域内计算多车进入顺序、资源预约候选与等待方案。
// 基线按优先级逐车申请可合法停靠的最短可执行段；主策略对整批请求统一协调
// （先采纳区间对其余候选可见，13 §3.3.3）。跨域共享资源按物理 resourceId 计数
// （03 §4 同一容量对所有任务计数）。

import (
	"context"
	"sort"
	"time"

	"rcs.local/runtime/internal/core/policy/contract"
)

// 交通管制清空时间（进入许可时窗覆盖车辆与载荷通过及必要清空时间，13 §3.3.2）。
const trafficClearance = 2 * time.Second

// firstSegmentGrant 对候选路径首段生成可预约的进入许可候选（只读快照，03 §3.2）。
// 放行条件：资源容量水位、冲突组互斥、段末合法等待点容量与时窗。
func firstSegmentGrant(snap *contract.Snapshot, route *contract.Route, now time.Time) (*contract.SegmentGrant, *contract.TrafficError) {
	if route == nil || len(route.Edges) == 0 {
		return nil, &contract.TrafficError{Code: contract.TrafficErrNoRoute}
	}
	first := route.Edges[0]
	rv := snap.Resources[first.ResourceID]
	if rv == nil {
		return nil, &contract.TrafficError{Code: contract.TrafficErrResourceUnknown, ResourceID: first.ResourceID}
	}
	// 资源保护：实占/未知期间不可放行（03 §2）。
	if rv.State == "OCCUPIED" || rv.State == "UNKNOWN" {
		return nil, &contract.TrafficError{Code: contract.TrafficErrProtected, ResourceID: first.ResourceID}
	}
	// 冲突组互斥：同组其他资源处于保护时不可放行（跨版本统一互斥空间，03 §1）。
	for _, other := range snap.ConflictGroups[first.ConflictGroupID] {
		if other == first.ResourceID {
			continue
		}
		if orv := snap.Resources[other]; orv != nil && (orv.State == "OCCUPIED" || orv.State == "UNKNOWN") {
			return nil, &contract.TrafficError{Code: contract.TrafficErrConflictGroup, ResourceID: first.ResourceID}
		}
	}
	// 容量水位：预约+授权+实占+未知（各计一次）。
	if rv.Used+1 > rv.Capacity {
		te := &contract.TrafficError{Code: contract.TrafficErrCapacity, ResourceID: first.ResourceID}
		if b := rv.Blocker(); b != nil {
			te.BlockerTaskID = b.TaskID
			te.BlockerVehicleID = b.VehicleID
			te.BlockerReservationID = b.ReservationID
			te.BlockerHandoffID = b.HandoffID
		}
		return nil, te
	}
	// 段末等待点容量（放行需合法段末等待点，03 §2）。
	if wp := snap.WaitPoints[first.WaitPointID]; wp != nil && wp.Used+1 > first.WaitCapacity {
		return nil, &contract.TrafficError{
			Code: contract.TrafficErrWaitPointFull, ResourceID: first.ResourceID, WaitPointID: first.WaitPointID,
		}
	}
	// 时窗：进入 = now，占用覆盖整段通过及清空时间。
	end := now.Add(first.Cost + trafficClearance)
	return &contract.SegmentGrant{
		ResourceID:          first.ResourceID,
		ConflictGroupID:     first.ConflictGroupID,
		WaitPointID:         first.WaitPointID,
		WaitPointCapacity:   first.WaitCapacity,
		CapacityUnit:        1,
		WindowStart:         now,
		WindowEnd:           end,
		ExpectedAuthVersion: rv.AuthorizationVersion,
		ExpectedCapacity:    rv.Capacity,
	}, nil
}

// checker 是带调用内占用叠加的放行检查器：先采纳区间对其余候选可见（13 §3.3.3）。
type checker struct {
	snap    *contract.Snapshot
	now     time.Time
	resUsed map[string]int32 // 调用内已采纳的资源占用量
	wpUsed  map[string]int32 // 调用内已采纳的等待点占用量
}

// newChecker 构造放行检查器。
func newChecker(snap *contract.Snapshot, now time.Time) *checker {
	return &checker{snap: snap, now: now, resUsed: make(map[string]int32), wpUsed: make(map[string]int32)}
}

// check 对候选首段做容量/等待点/保护检查（快照水位 + 调用内已采纳）。
func (c *checker) check(route *contract.Route) (*contract.SegmentGrant, *contract.TrafficError) {
	g, terr := firstSegmentGrant(c.snap, route, c.now)
	if terr != nil {
		return nil, terr
	}
	// 调用内叠加：资源与等待点在本批已采纳的占用量。
	if c.snap.Resources[g.ResourceID].Used+c.resUsed[g.ResourceID]+g.CapacityUnit > c.snap.Resources[g.ResourceID].Capacity {
		return nil, &contract.TrafficError{Code: contract.TrafficErrCapacity, ResourceID: g.ResourceID}
	}
	if wp := c.snap.WaitPoints[g.WaitPointID]; wp != nil &&
		wp.Used+c.wpUsed[g.WaitPointID]+g.CapacityUnit > g.WaitPointCapacity {
		return nil, &contract.TrafficError{
			Code: contract.TrafficErrWaitPointFull, ResourceID: g.ResourceID, WaitPointID: g.WaitPointID,
		}
	}
	return g, nil
}

// adopt 采纳一个许可候选（其区间对其余候选可见）。
func (c *checker) adopt(g *contract.SegmentGrant) {
	c.resUsed[g.ResourceID] += g.CapacityUnit
	if g.WaitPointID != "" {
		c.wpUsed[g.WaitPointID] += g.CapacityUnit
	}
}

// orderRequests 按任务优先级升序、等待龄期降序与稳定任务 ID 排序（13 §3.3 排序规则）。
func orderRequests(in contract.TrafficInput) []*contract.TrafficRequest {
	reqs := append([]*contract.TrafficRequest(nil), in.Requests...)
	sort.SliceStable(reqs, func(i, j int) bool {
		if reqs[i].Priority != reqs[j].Priority {
			return reqs[i].Priority < reqs[j].Priority
		}
		if reqs[i].WaitAge != reqs[j].WaitAge {
			return reqs[i].WaitAge > reqs[j].WaitAge
		}
		return reqs[i].TaskID < reqs[j].TaskID
	})
	return reqs
}

// SequentialTraffic 是交通管制基线（policyId "baseline.sequential"）：
// 按优先级逐车申请可合法停靠的最短可执行段（13 §3.3.4）。
type SequentialTraffic struct{}

// NewSequentialTraffic 构造逐车交通基线。
func NewSequentialTraffic() *SequentialTraffic { return &SequentialTraffic{} }

// Schedule 按优先级逐车放行，先采纳区间对其余候选可见。
func (s *SequentialTraffic) Schedule(ctx context.Context, in contract.TrafficInput) (contract.TrafficResult, error) {
	res := contract.TrafficResult{}
	c := newChecker(in.Snapshot, in.Now)
	for _, req := range orderRequests(in) {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		g, terr := c.check(req.Route)
		if terr != nil {
			res.Waits = append(res.Waits, &contract.TrafficWait{
				TaskID: req.TaskID, ResourceID: terr.ResourceID, WaitPointID: terr.WaitPointID,
				Reason: terr.Error(), BlockerTaskID: terr.BlockerTaskID, BlockerVehicleID: terr.BlockerVehicleID,
				BlockerReservationID: terr.BlockerReservationID, BlockerHandoffID: terr.BlockerHandoffID,
			})
			continue
		}
		c.adopt(g)
		res.Grants = append(res.Grants, &contract.TrafficGrant{TaskID: req.TaskID, Grant: g, WaitPointID: g.WaitPointID})
	}
	return res, nil
}

// WindowTraffic 是交通管制主策略（policyId "traffic.window"）：滚动时域统一协调
// 整批请求的进入顺序与等待方案（13 §3.3.2 时空预约：按资源索引与等待规则排序）。
type WindowTraffic struct{}

// NewWindowTraffic 构造滚动时窗交通主策略。
func NewWindowTraffic() *WindowTraffic { return &WindowTraffic{} }

// Schedule 整批请求在滚动时域内统一排序放行（同基线规则 + 调用内叠加）。
func (w *WindowTraffic) Schedule(ctx context.Context, in contract.TrafficInput) (contract.TrafficResult, error) {
	res := contract.TrafficResult{}
	c := newChecker(in.Snapshot, in.Now)
	for _, req := range orderRequests(in) {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		g, terr := c.check(req.Route)
		if terr != nil {
			res.Waits = append(res.Waits, &contract.TrafficWait{
				TaskID: req.TaskID, ResourceID: terr.ResourceID, WaitPointID: terr.WaitPointID,
				Reason: terr.Error(), BlockerTaskID: terr.BlockerTaskID, BlockerVehicleID: terr.BlockerVehicleID,
				BlockerReservationID: terr.BlockerReservationID, BlockerHandoffID: terr.BlockerHandoffID,
			})
			continue
		}
		c.adopt(g)
		res.Grants = append(res.Grants, &contract.TrafficGrant{TaskID: req.TaskID, Grant: g, WaitPointID: g.WaitPointID})
	}
	return res, nil
}
