package schedbench

// 三类争用场景夹具：
//   hotspot  —— 右侧窄道容量 1 + 4 个工位，验证热点入口与工位排队；
//   elevator —— 两层路网仅通过容量 1 的电梯连通，验证跨层瓶颈；
//   charger  —— 低电量车队 + 4 个桩位共享供电配额（容量由 Config.QuotaCapacity 给定，缺省 1），验证补电争用。
// 路网全部为有向边，正反向共用同一物理资源；普通道路容量 3，窄道/电梯容量 1。

import (
	"fmt"
	"sort"
	"time"
)

// buildScenario 按配置生成路网、工位、充电桩与车辆起点池。
func (s *site) buildScenario() error {
	switch s.cfg.Scenario {
	case ScenarioHotspot:
		s.buildHotspot()
	case ScenarioElevator:
		s.buildElevator()
	case ScenarioCharger:
		s.buildCharger()
	default:
		return fmt.Errorf("未知基准场景 %q（可用 hotspot/elevator/charger）", s.cfg.Scenario)
	}
	return nil
}

// buildGrid 在矩形区域生成双向网格路网；capOf 返回该坐标处边容量，classOf 返回资源类别。
func (s *site) buildGrid(x0, y0, w, h int, capOf func(x, y int) int, classOf func(x, y int) string) {
	// 节点。
	for y := y0; y < y0+h; y++ {
		for x := x0; x < x0+w; x++ {
			id := nodeID(x, y)
			if _, ok := s.nodes[id]; !ok {
				s.addNode(id, 0, "road")
			}
		}
	}
	// 水平边。
	for y := y0; y < y0+h; y++ {
		for x := x0; x < x0+w-1; x++ {
			cap := capOf(x, y)
			class := classOf(x, y)
			wait := int32(8)
			if cap <= 1 {
				wait = 2
			}
			s.addBidi(fmt.Sprintf("H-%d-%d", x, y), nodeID(x, y), nodeID(x+1, y),
				3*time.Second, fmt.Sprintf("seg-H-%d-%d", x, y),
				fmt.Sprintf("cg-H-%d-%d", x, y), fmt.Sprintf("wp-H-%d-%d", x, y),
				wait, class, cap)
		}
	}
	// 垂直边。
	for y := y0; y < y0+h-1; y++ {
		for x := x0; x < x0+w; x++ {
			cap := capOf(x, y)
			class := classOf(x, y)
			wait := int32(8)
			if cap <= 1 {
				wait = 2
			}
			s.addBidi(fmt.Sprintf("V-%d-%d", x, y), nodeID(x, y), nodeID(x, y+1),
				3*time.Second, fmt.Sprintf("seg-V-%d-%d", x, y),
				fmt.Sprintf("cg-V-%d-%d", x, y), fmt.Sprintf("wp-V-%d-%d", x, y),
				wait, class, cap)
		}
	}
}

// nodeID 返回网格节点 ID。
func nodeID(x, y int) string { return fmt.Sprintf("N-%d-%d", x, y) }

// buildHotspot 热点场景：左侧停车区与右侧 4 个工位之间只有一条容量 1 的窄道，
// 上下两侧存在更长绕行，用于观察窄道排队、等待超时与对向死锁。
func (s *site) buildHotspot() {
	capOf := func(x, y int) int {
		// x>=8 为主通道，中段 y=3..7 为容量 1 的窄道；上下两行保留容量 3 的绕行。
		if x >= 8 && y >= 3 && y <= 7 {
			return 1
		}
		return 3
	}
	classOf := func(x, y int) string {
		if x >= 8 && y >= 3 && y <= 7 {
			return classHotspot
		}
		return classRoad
	}
	s.buildGrid(0, 0, 16, 10, capOf, classOf)
	for _, y := range []int{4, 5, 6, 7} {
		s.addStation(nodeID(15, y))
	}
	// 车辆从左侧停车区出发，避免初始就落在热点区。
	for y := 0; y < 10; y++ {
		for x := 0; x < 3; x++ {
			s.startPool = append(s.startPool, nodeID(x, y))
		}
	}
	sort.Strings(s.startPool)
}

// buildElevator 跨层场景：两层网格仅由一台容量 1 的电梯连接，工位分布在两层，
// 70% 任务目标在上层，用于观察电梯成为全站吞吐上限。
func (s *site) buildElevator() {
	normalCap := func(_, _ int) int { return 3 }
	normalClass := func(_, _ int) string { return classRoad }
	s.buildGrid(0, 0, 10, 6, normalCap, normalClass)
	s.buildGrid(0, 10, 10, 6, normalCap, normalClass)
	// 电梯：唯一跨层资源，正反向共享 lift-1。
	s.addBidi("LIFT", nodeID(5, 5), nodeID(5, 10), 20*time.Second,
		"lift-1", "cg-lift", "wp-lift", 1, classLift, 1)
	// 工位：下层 6 个，上层 6 个。
	for x := 2; x <= 7; x++ {
		s.addStation(nodeID(x, 2))
		s.addStation(nodeID(x, 13))
	}
	// 车辆从下层停车区出发。
	for x := 0; x < 10; x++ {
		s.startPool = append(s.startPool, nodeID(x, 0))
	}
	sort.Strings(s.startPool)
}

// buildCharger 充电场景：普通仓储网格 + 4 个桩位，桩位共享供电配额 quota-1
// （容量取 cfg.QuotaCapacity，缺省 1），车队初始电量偏低，用于观察强制补电对
// 可用车数和任务吞吐的影响。
func (s *site) buildCharger() {
	s.buildGrid(0, 0, 14, 10,
		func(_, _ int) int { return 3 },
		func(_, _ int) string { return classRoad })
	// 右侧工位。
	for y := 2; y <= 7; y++ {
		for x := 11; x <= 13; x++ {
			s.addStation(nodeID(x, y))
		}
	}
	// 左侧充电桩：桩位资源容量 1，四个桩共享 quota-1（容量取 cfg.QuotaCapacity）。
	for i := 1; i <= 4; i++ {
		id := fmt.Sprintf("C-%d", i)
		res := "charger:" + id
		s.addResource(res, classCharger, 1)
		s.chargers = append(s.chargers, &chargerDef{
			id: id, resourceID: res, powerQuotaID: "quota-1", machineTypes: []string{"agv"},
		})
	}
	s.addResource("quota-1", classQuota, s.cfg.QuotaCapacity)
	for x := 0; x <= 3; x++ {
		for y := 4; y <= 8; y++ {
			s.startPool = append(s.startPool, nodeID(x, y))
		}
	}
	sort.Strings(s.startPool)
}

// pickTarget 按场景选择任务目标工位；同一随机源保证不同策略看到相同任务。
func (s *site) pickTarget(rng *lockedRand) string {
	if len(s.stations) == 0 {
		return ""
	}
	switch s.cfg.Scenario {
	case ScenarioElevator:
		// 70% 目标在上层（y>=10），制造持续跨层需求。
		var upper, lower []string
		for _, id := range s.stations {
			var x, y int
			if _, err := fmt.Sscanf(id, "N-%d-%d", &x, &y); err != nil {
				continue
			}
			if y >= 10 {
				upper = append(upper, id)
			} else {
				lower = append(lower, id)
			}
		}
		if rng.Float64() < 0.7 && len(upper) > 0 {
			return upper[int(rng.Float64()*float64(len(upper)))%len(upper)]
		}
		if len(lower) > 0 {
			return lower[int(rng.Float64()*float64(len(lower)))%len(lower)]
		}
	}
	return s.stations[int(rng.Float64()*float64(len(s.stations)))%len(s.stations)]
}

// fixtureSummary 返回夹具规模摘要，写入结果文件便于复核。
func (s *site) fixtureSummary() map[string]any {
	resourceCount := len(s.resources)
	edgeCount := len(s.edges)
	var capacities = map[string]int{}
	for _, c := range s.chargers {
		capacities[c.id] = 1
	}
	return map[string]any{
		"scenario":          s.cfg.Scenario,
		"vehicles":          len(s.vehicles),
		"nodes":             len(s.nodes),
		"directedEdges":     edgeCount,
		"resources":         resourceCount,
		"stations":          len(s.stations),
		"chargers":          len(s.chargers),
		"arrivalsPlanned":   len(s.arrivals),
		"arrivalPerMin":     s.cfg.ArrivalPerVehiclePerMin * float64(s.cfg.Vehicles),
		"serviceTimeSec":    s.cfg.ServiceTime.Seconds(),
		"chargeDurationSec": s.cfg.ChargeDuration.Seconds(),
		"initialSOC":        []float64{s.cfg.InitialSOCMin, s.cfg.InitialSOCMax},
		"chargerCapacity":   capacities,
		"quotaCapacity":     s.cfg.QuotaCapacity,
	}
}
