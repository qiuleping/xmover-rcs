package schedbench

// 虚拟时钟调度循环：每步推进设备动作、生成任务到达、执行充电、批量分配、
// 路径规划、首段交通授权、续段放行、死锁检测和等待超时处理。
// 所有决策只读当前内存快照，资源占用由夹具维护；策略调用经 strategies 记录
// 耗时与失败，不改变业务策略实现。

import (
	"sort"
	"time"

	"rcs.local/runtime/internal/core/policy"
	"rcs.local/runtime/internal/core/policy/contract"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// runMetrics 汇总一次运行内的原始计数与延迟样本。
type runMetrics struct {
	latencies        []time.Duration
	arrivals         int
	rejected         int
	waitTimeouts     int
	deadlockDetected int
	deadlockResolved int
	failures         int
	retries          int
	policyErrors     int
	queueMax         int
}

// Run 执行一次固定种子基准并返回结构化结果。
func Run(cfg Config) (Result, error) {
	cfg = cfg.withDefaults()
	s, err := newSite(cfg)
	if err != nil {
		return Result{}, err
	}
	pol, err := newStrategies(cfg.Policy)
	if err != nil {
		return Result{}, err
	}
	m := &runMetrics{}
	horizon := cfg.Warmup + cfg.Duration
	for s.now < horizon {
		s.step(cfg.Tick, pol, m)
		s.now += cfg.Tick
	}
	return s.result(pol, m), nil
}

// step 推进一个虚拟时间步。
func (s *site) step(dt time.Duration, pol *strategies, m *runMetrics) {
	s.advanceVehicles(dt, m)
	s.spawnArrivals(m)
	s.chargingRound(pol, m)
	s.dispatchRound(pol, m)
	s.grantNextSegments(pol, m)
	s.detectDeadlocks(m)
	s.expireTasks(m)
	s.accumulateUtilization(dt)
	if len(s.pending) > m.queueMax {
		m.queueMax = len(s.pending)
	}
}

// advanceVehicles 推进在途/服务/充电车辆：到达边尾、装卸完成或充电完成。
func (s *site) advanceVehicles(dt time.Duration, m *runMetrics) {
	for _, v := range s.vehicles {
		switch v.state {
		case vehicleMoving:
			if v.needsNext || v.needsNode {
				continue // 等待下一段或工位资源，保持当前占用。
			}
			v.edgeRemain -= dt
			if v.edgeRemain > 0 {
				continue
			}
			if v.index >= len(v.route)-1 {
				v.node = v.route[v.index].EndNode
				// 最后一段：先占工位节点，成功后才能释放路段并开始服务。
				if s.reserveNode(v) {
					s.releaseEdge(v)
					v.state = vehicleService
					v.serviceRemain = s.cfg.ServiceTime
					if t := s.tasks[v.taskID]; t != nil {
						t.state = taskService
					}
				} else {
					v.needsNode = true
					v.waitResource = s.nodes[v.node].resourceID
					v.waitSince = s.now
					v.waitLogged = false
				}
				continue
			}
			// 中间节点：窄道车辆停在段内等待（形成真实占位与对向死锁可能）；
			// 普通道路/电梯到达段尾后释放路段，不把在出口排队误算为电梯占用。
			if s.holdOnWait(v.route[v.index]) {
				v.needsNext = true
				v.waitResource = v.route[v.index+1].ResourceID
				v.waitSince = s.now
				v.waitLogged = false
			} else {
				s.releaseEdge(v)
				v.needsNext = true
				v.waitResource = v.route[v.index+1].ResourceID
				v.waitSince = s.now
				v.waitLogged = false
			}
		case vehicleService:
			v.serviceRemain -= dt
			if v.serviceRemain <= 0 {
				s.completeTask(v, m)
			}
		case vehicleCharging:
			v.chargeRemain -= dt
			if v.chargeRemain <= 0 {
				s.finishCharging(v)
			}
		}
	}
}

// spawnArrivals 按预生成到达计划创建任务；队列超限计入口拒绝。
func (s *site) spawnArrivals(m *runMetrics) {
	for s.arrivalIdx < len(s.arrivals) && s.arrivals[s.arrivalIdx].at <= s.now {
		a := s.arrivals[s.arrivalIdx]
		s.arrivalIdx++
		measure := a.at >= s.cfg.Warmup
		if measure {
			m.arrivals++
		}
		if len(s.pending) >= s.cfg.QueueLimit {
			if measure {
				m.rejected++
				m.failures++
			}
			continue
		}
		id := taskID(s.arrivalIdx)
		t := &task{id: id, priority: a.priority, arrival: a.at, target: a.target, state: taskWaiting}
		s.tasks[id] = t
		s.pending = append(s.pending, t)
	}
}

// taskID 生成稳定任务 ID（序号从 1 开始）。
func taskID(seq int) string {
	return "T-" + pad5(seq)
}

// pad5 把序号补零到 5 位，保证任务 ID 排序稳定。
func pad5(n int) string {
	out := make([]byte, 5)
	for i := 4; i >= 0; i-- {
		out[i] = byte('0' + n%10)
		n /= 10
	}
	return string(out)
}

// chargingRound 调用充电策略并按桩位/供电配额启动补电；强制补电车辆本轮排除业务分配。
func (s *site) chargingRound(pol *strategies, m *runMetrics) {
	if len(s.chargers) == 0 {
		return
	}
	vehicles := make([]*contract.VehicleState, 0, len(s.vehicles))
	now := virtualEpoch.Add(s.now)
	for _, v := range s.vehicles {
		soc := v.soc
		vehicles = append(vehicles, &contract.VehicleState{
			VehicleID: v.id, DomainID: v.domain, MachineType: v.machineType,
			Mode: rcsv1.DeviceSnapshot_AUTOMATIC, PositionNode: v.node,
			SocPercent: &soc, ObservedAt: now,
		})
	}
	sort.Slice(vehicles, func(i, j int) bool { return vehicles[i].VehicleID < vehicles[j].VehicleID })
	chargers := make([]*contract.ChargerView, 0, len(s.chargers))
	for _, ch := range s.chargers {
		r := s.resources[ch.resourceID]
		state := "RELEASED"
		if r != nil && len(r.holders) > 0 {
			state = "RESERVED"
		}
		cv := &contract.ChargerView{
			ChargerID: ch.id, ResourceID: ch.resourceID, MachineTypes: ch.machineTypes,
			PowerQuotaID: ch.powerQuotaID, State: state,
			// 配额容量随配置贯通到策略：-quota-capacity 不只影响夹具模型。
			PowerQuotaCapacity: int32(s.cfg.QuotaCapacity),
		}
		if r != nil {
			cv.Capacity = int32(r.capacity)
			cv.Used = r.used()
		}
		chargers = append(chargers, cv)
	}
	sort.Slice(chargers, func(i, j int) bool { return chargers[i].ChargerID < chargers[j].ChargerID })
	in := contract.ChargingInput{
		SiteID: "bench-site", DomainID: "dom-main", Vehicles: vehicles, Chargers: chargers,
		Params: contract.ChargingParams{
			ReserveThreshold: s.cfg.ReserveThreshold, IdleThreshold: s.cfg.IdleThreshold,
			LeaveTarget: 90, MinChargeTime: s.cfg.ChargeDuration,
			EnergyPerTask: s.cfg.EnergyPerTask, PredictionError: 1,
			PredictionWindow: 30 * time.Minute,
		},
		Budget: policyBudget, Now: now,
	}
	res, err := pol.recommend(in)
	if err != nil {
		m.policyErrors++
		return
	}
	s.forced = make(map[string]bool)
	for _, rj := range res.Rejected {
		if rj.Forced {
			s.forced[rj.VehicleID] = true
		}
	}
	for _, d := range res.Decisions {
		if d.Forced {
			s.forced[d.VehicleID] = true
		}
		v := s.vehicleByID(d.VehicleID)
		if v == nil || v.state != vehicleIdle {
			continue // 在途/服务车辆下一轮再处理，避免抢占业务占用。
		}
		ch := s.chargerByID(d.ChargerID)
		if ch == nil {
			continue
		}
		key := "charge:" + v.id
		holder := contract.Holder{VehicleID: v.id}
		cr := s.resources[ch.resourceID]
		if cr == nil || !cr.reserve(key, holder) {
			continue
		}
		if ch.powerQuotaID != "" {
			qr := s.resources[ch.powerQuotaID]
			if qr == nil || !qr.reserve(key, holder) {
				cr.release(key)
				continue
			}
		}
		v.state = vehicleCharging
		v.chargeRemain = s.cfg.ChargeDuration
		v.chargerID = ch.id
		v.taskID = ""
	}
}

// finishCharging 结束补电并释放桩位/配额。
func (s *site) finishCharging(v *vehicle) {
	key := "charge:" + v.id
	if ch := s.chargerByID(v.chargerID); ch != nil {
		if r := s.resources[ch.resourceID]; r != nil {
			r.release(key)
		}
		if ch.powerQuotaID != "" {
			if r := s.resources[ch.powerQuotaID]; r != nil {
				r.release(key)
			}
		}
	}
	v.state = vehicleIdle
	v.chargerID = ""
	v.chargeRemain = 0
	v.soc = 90
}

// dispatchRound 对等待队列执行批量分配、路径规划与首段交通授权。
func (s *site) dispatchRound(pol *strategies, m *runMetrics) {
	if len(s.pending) == 0 {
		return
	}
	sort.SliceStable(s.pending, func(i, j int) bool {
		// 与 core 的 SQL 排序一致：priority_class 数值升序（HIGH=1 先于 NORMAL=2）。
		if s.pending[i].priority != s.pending[j].priority {
			return s.pending[i].priority < s.pending[j].priority
		}
		if s.pending[i].arrival != s.pending[j].arrival {
			return s.pending[i].arrival < s.pending[j].arrival
		}
		return s.pending[i].id < s.pending[j].id
	})
	limit := s.cfg.MaxTasksPerRound
	if limit > len(s.pending) {
		limit = len(s.pending)
	}
	batch := append([]*task(nil), s.pending[:limit]...)
	snap := s.snapshot()
	now := virtualEpoch.Add(s.now)

	// 可用车辆：空闲、非强制补电、未在充电。
	eligible := make([]*contract.VehicleState, 0, len(s.vehicles))
	for _, v := range s.vehicles {
		if v.state != vehicleIdle || s.forced[v.id] {
			continue
		}
		eligible = append(eligible, snap.Vehicles[v.id])
	}
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].VehicleID < eligible[j].VehicleID })
	if len(eligible) == 0 {
		for _, t := range batch {
			t.attempts++
			m.retries++
		}
		return
	}

	tasks := make([]*contract.TaskState, 0, len(batch))
	candidates := make(map[string][]string, len(batch))
	costs := make(map[string]map[string]time.Duration, len(batch))
	params := policy.AssignmentParamsOf(map[string]any{
		"maxCandidatesPerTask": float64(s.cfg.MaxCandidates),
	})
	type cand struct {
		id   string
		cost time.Duration
	}
	for _, t := range batch {
		tasks = append(tasks, snap.Tasks[t.id])
		var cs []cand
		for _, v := range eligible {
			cost, ok := s.pathCost(snap, v.PositionNode, t.target, v.MachineType)
			if !ok {
				continue
			}
			cs = append(cs, cand{id: v.VehicleID, cost: cost})
		}
		if s.cfg.CandidatePick == "cost" {
			sort.Slice(cs, func(i, j int) bool {
				if cs[i].cost != cs[j].cost {
					return cs[i].cost < cs[j].cost
				}
				return cs[i].id < cs[j].id
			})
		} else {
			sort.Slice(cs, func(i, j int) bool { return cs[i].id < cs[j].id })
		}
		if len(cs) > int(params.MaxCandidatesPerTask) {
			cs = cs[:params.MaxCandidatesPerTask]
		}
		costs[t.id] = make(map[string]time.Duration, len(cs))
		ids := make([]string, 0, len(cs))
		for _, c := range cs {
			ids = append(ids, c.id)
			costs[t.id][c.id] = c.cost
		}
		candidates[t.id] = ids
	}
	res, err := pol.assign(contract.AssignmentInput{
		SiteID: "bench-site", DomainID: "dom-main", Tasks: tasks, Vehicles: eligible,
		Candidates: candidates, Costs: costs, Params: params, Budget: policyBudget, Now: now,
	})
	if err != nil {
		m.policyErrors++
		for _, t := range batch {
			t.attempts++
			m.retries++
		}
		return
	}

	assigned := make(map[string]bool, len(res.Assignments))
	type routePair struct {
		task *task
		veh  *vehicle
		r    *contract.Route
	}
	var pairs []routePair
	var requests []*contract.TrafficRequest
	for _, a := range res.Assignments {
		t := s.tasks[a.TaskID]
		v := s.vehicleByID(a.VehicleID)
		if t == nil || v == nil || v.state != vehicleIdle {
			continue
		}
		// 路径策略对起点即目标返回 0 代价空路线；无需交通授权，直接进入装卸。
		rr, rerr := pol.plan(contract.RouteInput{
			SiteID: "bench-site", Snapshot: snap, Vehicle: snap.Vehicles[v.id],
			GoalNode: t.target, MachineType: v.machineType, K: 2,
			Budget: policyBudget, Now: now,
		})
		if rerr != nil {
			m.policyErrors++
			continue
		}
		if len(rr.Routes) == 0 {
			continue
		}
		route := rr.Routes[0]
		if len(route.Edges) == 0 {
			v.taskID = t.id
			if !s.reserveNode(v) {
				v.taskID = ""
				continue
			}
			assigned[t.id] = true
			t.state = taskService
			t.vehicleID = v.id
			v.state = vehicleService
			v.serviceRemain = s.cfg.ServiceTime
			continue
		}
		pairs = append(pairs, routePair{task: t, veh: v, r: route})
		requests = append(requests, &contract.TrafficRequest{
			TaskID: t.id, VehicleID: v.id, Route: route, Priority: int32(t.priority),
			WaitAge: s.now - t.arrival,
		})
	}
	if len(requests) > 0 {
		tr, terr := pol.schedule(contract.TrafficInput{
			SiteID: "bench-site", DomainID: "dom-main", Snapshot: snap,
			Requests: requests, Now: now, Horizon: 5 * time.Minute,
		})
		if terr != nil {
			m.policyErrors++
		} else {
			grant := make(map[string]bool, len(tr.Grants))
			for _, g := range tr.Grants {
				grant[g.TaskID] = true
			}
			for _, p := range pairs {
				if !grant[p.task.id] {
					continue
				}
				first := p.r.Edges[0]
				key := p.task.id
				holder := contract.Holder{TaskID: p.task.id, VehicleID: p.veh.id}
				rr := s.resources[first.ResourceID]
				if rr == nil || !rr.reserve(key, holder) {
					continue
				}
				if first.WaitPointID != "" {
					wr := s.resources["wp:"+first.WaitPointID]
					if wr != nil && !wr.reserve(key+"#wp", holder) {
						rr.release(key)
						continue
					}
				}
				assigned[p.task.id] = true
				p.task.state = taskEnroute
				p.task.vehicleID = p.veh.id
				p.veh.state = vehicleMoving
				p.veh.taskID = p.task.id
				p.veh.route = p.r.Edges
				p.veh.index = 0
				p.veh.edgeRemain = first.Cost
				p.veh.holdEdge = first
				p.veh.needsNext = false
				p.veh.needsNode = false
			}
		}
	}
	// 未获授权的任务保持等待并累计重试。
	for _, t := range batch {
		if assigned[t.id] {
			continue
		}
		t.attempts++
		m.retries++
	}
	// 从等待队列移除已放行任务。
	keep := s.pending[:0]
	for _, t := range s.pending {
		if !assigned[t.id] {
			keep = append(keep, t)
		}
	}
	s.pending = keep
}

// grantNextSegments 为到达边尾的车辆申请下一段；工位被占时保持当前路段等待。
func (s *site) grantNextSegments(pol *strategies, m *runMetrics) {
	snap := s.snapshot()
	now := virtualEpoch.Add(s.now)
	var requests []*contract.TrafficRequest
	byTask := make(map[string]*vehicle)
	for _, v := range s.vehicles {
		if v.state != vehicleMoving {
			continue
		}
		if v.needsNode {
			// 工位节点容量检查：成功则释放路段并开始服务。
			if s.reserveNode(v) {
				s.releaseEdge(v)
				v.needsNode = false
				v.waitLogged = false
				v.waitSince = 0
				v.state = vehicleService
				v.serviceRemain = s.cfg.ServiceTime
				if t := s.tasks[v.taskID]; t != nil {
					t.state = taskService
				}
			} else if !v.waitLogged {
				v.waitLogged = true
				m.retries++
			}
			continue
		}
		if !v.needsNext || v.index+1 >= len(v.route) {
			continue
		}
		next := v.route[v.index+1]
		route := &contract.Route{Edges: []*contract.GraphEdge{next}, Cost: next.Cost,
			ResourceIDs: []string{next.ResourceID}}
		if next.WaitPointID != "" {
			route.WaitPoints = []string{next.WaitPointID}
		}
		t := s.tasks[v.taskID]
		if t == nil {
			continue
		}
		byTask[t.id] = v
		requests = append(requests, &contract.TrafficRequest{
			TaskID: t.id, VehicleID: v.id, Route: route,
			Priority: int32(t.priority), WaitAge: s.now - t.arrival,
		})
	}
	if len(requests) == 0 {
		return
	}
	tr, err := pol.schedule(contract.TrafficInput{
		SiteID: "bench-site", DomainID: "dom-main", Snapshot: snap,
		Requests: requests, Now: now, Horizon: 5 * time.Minute,
	})
	if err != nil {
		m.policyErrors++
		m.retries += len(requests)
		return
	}
	grant := make(map[string]bool, len(tr.Grants))
	for _, g := range tr.Grants {
		grant[g.TaskID] = true
	}
	for _, req := range requests {
		v := byTask[req.TaskID]
		if v == nil || !grant[req.TaskID] {
			if v != nil && !v.waitLogged {
				v.waitLogged = true
				m.retries++
			}
			continue
		}
		next := v.route[v.index+1]
		key := req.TaskID
		holder := contract.Holder{TaskID: key, VehicleID: v.id}
		rr := s.resources[next.ResourceID]
		if rr == nil || !rr.reserve(key, holder) {
			if !v.waitLogged {
				v.waitLogged = true
				m.retries++
			}
			continue
		}
		if next.WaitPointID != "" {
			wr := s.resources["wp:"+next.WaitPointID]
			if wr != nil && !wr.reserve(key+"#wp", holder) {
				rr.release(key)
				if !v.waitLogged {
					v.waitLogged = true
					m.retries++
				}
				continue
			}
		}
		s.releaseEdge(v)
		v.index++
		v.edgeRemain = next.Cost
		v.holdEdge = next
		v.needsNext = false
		v.waitResource = ""
		v.waitLogged = false
		v.waitSince = 0
	}
}

// holdOnWait 判断车辆在边尾等待下一段时是否仍占用当前路段：
// 仅窄道（hotspot）按段内停车建模；普通道路与电梯到达段尾即释放。
func (s *site) holdOnWait(e *contract.GraphEdge) bool {
	if e == nil {
		return false
	}
	r := s.resources[e.ResourceID]
	return r != nil && r.class == classHotspot
}

// reserveNode 尝试占用车辆当前工位节点资源；普通路段节点不占容量。
func (s *site) reserveNode(v *vehicle) bool {
	n := s.nodes[v.node]
	if n == nil || n.capacity == 0 {
		return true
	}
	r := s.resources[n.resourceID]
	if r == nil {
		return true
	}
	return r.reserve(v.taskID, contract.Holder{TaskID: v.taskID, VehicleID: v.id})
}

// releaseEdge 释放车辆当前路段与关联等待点（不改变车辆位置）。
func (s *site) releaseEdge(v *vehicle) {
	if v.holdEdge == nil {
		return
	}
	if r := s.resources[v.holdEdge.ResourceID]; r != nil {
		r.release(v.taskID)
	}
	if v.holdEdge.WaitPointID != "" {
		if r := s.resources["wp:"+v.holdEdge.WaitPointID]; r != nil {
			r.release(v.taskID + "#wp")
		}
	}
	v.holdEdge = nil
}

// completeTask 完成装卸：释放工位，回收车辆并扣减电量。
func (s *site) completeTask(v *vehicle, m *runMetrics) {
	t := s.tasks[v.taskID]
	if t != nil {
		if r := s.resources["node:"+v.node]; r != nil {
			r.release(t.id)
		}
		t.state = taskDone
		t.completedAt = s.now
		measure := t.arrival >= s.cfg.Warmup && s.now >= s.cfg.Warmup
		if measure {
			m.latencies = append(m.latencies, s.now-t.arrival)
		}
	}
	v.state = vehicleIdle
	v.serviceRemain = 0
	v.taskID = ""
	v.route = nil
	v.index = 0
	v.soc -= s.cfg.EnergyPerTask
	if v.soc < 0 {
		v.soc = 0
	}
}

// detectDeadlocks 构造车辆等待图并解除闭环：撤销低优先级任务的占用并置失败。
func (s *site) detectDeadlocks(m *runMetrics) {
	wait := make(map[string][]string)
	for _, v := range s.vehicles {
		if v.state != vehicleMoving {
			continue
		}
		var resourceID string
		switch {
		case v.needsNext && v.index+1 < len(v.route):
			resourceID = v.route[v.index+1].ResourceID
		case v.needsNode:
			if n := s.nodes[v.node]; n != nil {
				resourceID = n.resourceID
			}
		default:
			continue
		}
		r := s.resources[resourceID]
		if r == nil || len(r.holders) == 0 {
			continue
		}
		for _, h := range r.holdHolders() {
			if h.VehicleID != "" && h.VehicleID != v.id {
				wait[v.id] = append(wait[v.id], h.VehicleID)
			}
		}
		sort.Strings(wait[v.id])
	}
	cycles := findCycles(wait)
	for _, cyc := range cycles {
		if s.now >= s.cfg.Warmup {
			m.deadlockDetected++
		}
		victim := s.pickVictim(cyc)
		if victim == nil {
			continue
		}
		s.failTask(victim, "死锁解除：撤销等待闭环中的低优先级任务", m)
		if s.now >= s.cfg.Warmup {
			m.deadlockResolved++
		}
	}
}

// findCycles 返回等待图中的车辆闭环（每环按节点集合去重，节点稳定排序）。
func findCycles(wait map[string][]string) [][]string {
	color := make(map[string]int) // 0 未访问，1 栈中，2 完成
	var stack []string
	var out [][]string
	seen := make(map[string]bool)
	var dfs func(string)
	dfs = func(u string) {
		color[u] = 1
		stack = append(stack, u)
		for _, w := range wait[u] {
			if color[w] == 0 {
				dfs(w)
			} else if color[w] == 1 {
				// 找到栈中从 w 到 u 的闭环。
				idx := len(stack) - 1
				for idx >= 0 && stack[idx] != w {
					idx--
				}
				if idx >= 0 {
					cyc := append([]string(nil), stack[idx:]...)
					sort.Strings(cyc)
					key := ""
					for _, id := range cyc {
						key += id + "|"
					}
					if !seen[key] {
						seen[key] = true
						out = append(out, cyc)
					}
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[u] = 2
	}
	ids := make([]string, 0, len(wait))
	for id := range wait {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if color[id] == 0 {
			dfs(id)
		}
	}
	return out
}

// pickVictim 选择闭环中优先级最低（枚举值最大）、到达最晚的车辆作为解除对象。
func (s *site) pickVictim(cycle []string) *vehicle {
	var victim *vehicle
	for _, id := range cycle {
		v := s.vehicleByID(id)
		if v == nil {
			continue
		}
		t := s.tasks[v.taskID]
		if victim == nil {
			victim = v
			continue
		}
		vt := s.tasks[victim.taskID]
		if t == nil && vt != nil {
			continue
		}
		if vt == nil && t != nil {
			victim = v
			continue
		}
		if t == nil && vt == nil {
			if v.id > victim.id {
				victim = v
			}
			continue
		}
		if t.priority > vt.priority ||
			(t.priority == vt.priority && t.arrival > vt.arrival) ||
			(t.priority == vt.priority && t.arrival == vt.arrival && v.id > victim.id) {
			victim = v
		}
	}
	return victim
}

// expireTasks 统计等待超时并强制失败超过最大等待的任务。
func (s *site) expireTasks(m *runMetrics) {
	ids := make([]string, 0, len(s.tasks))
	for id := range s.tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		t := s.tasks[id]
		if t.state == taskDone || t.state == taskFailed {
			continue
		}
		waited := s.now - t.arrival
		if !t.waitCounted && waited > s.cfg.WaitTimeout {
			t.waitCounted = true
			if t.arrival >= s.cfg.Warmup {
				m.waitTimeouts++
			}
		}
		if waited > s.cfg.MaxWait {
			s.failTaskByID(t, "超过最大等待时间", m)
		}
	}
	keep := s.pending[:0]
	for _, t := range s.pending {
		if t.state == taskWaiting {
			keep = append(keep, t)
		}
	}
	s.pending = keep
}

// failTaskByID 按任务 ID 解除占用并置失败。
func (s *site) failTaskByID(t *task, reason string, m *runMetrics) {
	if t == nil || t.state == taskDone || t.state == taskFailed {
		return
	}
	if v := s.vehicleByID(t.vehicleID); v != nil {
		s.releaseEdge(v)
		if r := s.resources["node:"+v.node]; r != nil {
			r.release(t.id)
		}
		v.state = vehicleIdle
		v.taskID = ""
		v.route = nil
		v.index = 0
		v.needsNext = false
		v.needsNode = false
		v.waitResource = ""
		v.waitLogged = false
		v.waitSince = 0
	}
	t.state = taskFailed
	t.failReason = reason
	if t.arrival >= s.cfg.Warmup && s.now >= s.cfg.Warmup {
		m.failures++
	}
}

// failTask 按车辆解除占用并置任务失败（死锁解除路径）。
func (s *site) failTask(v *vehicle, reason string, m *runMetrics) {
	if v == nil {
		return
	}
	t := s.tasks[v.taskID]
	if t == nil {
		return
	}
	s.failTaskByID(t, reason, m)
}

// accumulateUtilization 按当前占用累计资源忙碌时长（仅测量窗口）。
func (s *site) accumulateUtilization(dt time.Duration) {
	if s.now < s.cfg.Warmup {
		return
	}
	for _, id := range s.sortedResourceIDs() {
		r := s.resources[id]
		n := time.Duration(len(r.holders)) * dt
		s.busyByResource[id] += n
		s.busyByClass[r.class] += n
	}
}

// vehicleByID 按 ID 查车辆。
func (s *site) vehicleByID(id string) *vehicle {
	for _, v := range s.vehicles {
		if v.id == id {
			return v
		}
	}
	return nil
}

// chargerByID 按 ID 查充电桩。
func (s *site) chargerByID(id string) *chargerDef {
	for _, ch := range s.chargers {
		if ch.id == id {
			return ch
		}
	}
	return nil
}
