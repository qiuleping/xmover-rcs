package policy

// 智能充电（05 §1、13 §3.4）：先标记逼近保护下限的车辆为强制补电，再比较机会
// 补电与等待。业务分配使用“当前 SoC − 任务预计耗电 − 到桩耗电 − 估算误差余量
// ≥ 车型保留阈值”；SoC 或位姿过期时暂停该车的新业务分配。基线用固定阈值，
// 主策略按电量紧迫度排序并逐项扣减候选容量（桩位、供电配额与车辆可用容量）。

import (
	"context"
	"sort"
	"time"

	"rcs.local/runtime/internal/core/policy/contract"
)

// 车辆状态新鲜度（05 §1：SoC 或位姿过期时暂停该车的新业务分配）。
const vehicleStateFreshness = 30 * time.Second

// predictedSOC 预测扣减后的荷电状态：当前 SoC − 任务预计耗电 − 估算误差余量
// （05 §1 公式）；无电量观测返回 false（过期或未知，暂停业务分配）。
func predictedSOC(v *contract.VehicleState, p contract.ChargingParams) (float64, bool) {
	if v.SocPercent == nil {
		return 0, false
	}
	pred := *v.SocPercent - p.EnergyPerTask - p.PredictionError
	if pred < 0 {
		pred = 0
	}
	return pred, true
}

// vehicleFresh 判断车辆电量/位姿观测新鲜（过期暂停新业务分配）。
func vehicleFresh(v *contract.VehicleState, now time.Time) bool {
	return !v.ObservedAt.IsZero() && now.Sub(v.ObservedAt) <= vehicleStateFreshness
}

// powerQuotaCapacity 返回共享供电配额的有效容量：容量取自快照/配置，缺省或
// 非法值（<=0）回落到 1，保持既有“单配额串行补电”语义（03 §4、05 §1.3）。
func powerQuotaCapacity(ch *contract.ChargerView) int32 {
	if ch.PowerQuotaCapacity > 0 {
		return ch.PowerQuotaCapacity
	}
	return 1
}

// chargerCompatible 判断车桩兼容且桩位/供电配额有容量（逐项扣减候选容量；
// 配额容量按快照值比较，失联桩维持占用保护，不参与候选，05 §1.3）。
func chargerCompatible(ch *contract.ChargerView, v *contract.VehicleState, used map[string]int32) bool {
	if ch.State == "OCCUPIED" || ch.State == "UNKNOWN" {
		return false // 桩失联/实占：维持占用保护
	}
	okType := false
	for _, mt := range ch.MachineTypes {
		if mt == v.MachineType {
			okType = true
			break
		}
	}
	if !okType {
		return false
	}
	if ch.Used+used[ch.ChargerID]+1 > ch.Capacity {
		return false
	}
	// 供电配额资源（共享时同一配额对所有桩计数，03 §4 同一容量）。
	if ch.PowerQuotaID != "" && used[ch.PowerQuotaID] >= powerQuotaCapacity(ch) {
		return false
	}
	return true
}

// pickCharger 按稳定顺序选择兼容且有容量的桩（先逼近保护下限的车辆，05 §1.3）。
func pickCharger(in contract.ChargingInput, v *contract.VehicleState, used map[string]int32) *contract.ChargerView {
	chargers := append([]*contract.ChargerView(nil), in.Chargers...)
	sort.SliceStable(chargers, func(i, j int) bool { return chargers[i].ChargerID < chargers[j].ChargerID })
	for _, ch := range chargers {
		if chargerCompatible(ch, v, used) {
			return ch
		}
	}
	return nil
}

// FixedThresholdCharging 是充电策略基线（policyId "baseline.fixed"）：
// 固定阈值保留充电下限、空闲补电与离桩目标（05 §1、13 §3.4 固定阈值基线）。
type FixedThresholdCharging struct{}

// NewFixedThresholdCharging 构造固定阈值充电基线。
func NewFixedThresholdCharging() *FixedThresholdCharging { return &FixedThresholdCharging{} }

// Recommend 按固定阈值判断强制/机会补电并选择兼容桩。
func (f *FixedThresholdCharging) Recommend(ctx context.Context, in contract.ChargingInput) (contract.ChargingResult, error) {
	res := contract.ChargingResult{}
	used := make(map[string]int32)
	vehicles := append([]*contract.VehicleState(nil), in.Vehicles...)
	sort.SliceStable(vehicles, func(i, j int) bool { return vehicles[i].VehicleID < vehicles[j].VehicleID })
	for _, v := range vehicles {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		pred, ok := predictedSOC(v, in.Params)
		if !ok || !vehicleFresh(v, in.Now) {
			res.Rejected = append(res.Rejected, &contract.ChargingReject{
				VehicleID: v.VehicleID, Reason: "电量或位姿过期，暂停新业务分配",
			})
			continue
		}
		var forced bool
		var reason string
		switch {
		case pred < in.Params.ReserveThreshold:
			forced, reason = true, "低于保留阈值（强制补电）"
		case pred < in.Params.IdleThreshold:
			forced, reason = false, "空闲补电阈值内（机会补电）"
		default:
			continue // 电量健康，无需补电
		}
		ch := pickCharger(in, v, used)
		if ch == nil {
			res.Rejected = append(res.Rejected, &contract.ChargingReject{
				VehicleID: v.VehicleID, Reason: "无可用兼容充电桩或配额", Forced: forced,
			})
			continue
		}
		used[ch.ChargerID]++
		if ch.PowerQuotaID != "" {
			used[ch.PowerQuotaID]++ // 按容量单位累计配额占用，供后续车辆比较剩余容量
		}
		res.Decisions = append(res.Decisions, &contract.ChargingDecision{
			VehicleID: v.VehicleID, ChargerID: ch.ChargerID, Reason: reason, Forced: forced,
		})
	}
	return res, nil
}

// RollingCharging 是充电策略主策略（policyId "charging.rolling"）：滚动预测窗口内
// 按电量紧迫度排序，先安排逼近保护下限的车辆，再为其余车桩组合逐项扣减容量
// （13 §3.4.2）。
type RollingCharging struct{}

// NewRollingCharging 构造滚动预测充电主策略。
func NewRollingCharging() *RollingCharging { return &RollingCharging{} }

// Recommend 按电量紧迫度排序（预测 SoC 升序、稳定 ID）逐车决策并扣减容量。
func (r *RollingCharging) Recommend(ctx context.Context, in contract.ChargingInput) (contract.ChargingResult, error) {
	res := contract.ChargingResult{}
	used := make(map[string]int32)
	vehicles := append([]*contract.VehicleState(nil), in.Vehicles...)
	sort.SliceStable(vehicles, func(i, j int) bool {
		pi, oki := predictedSOC(vehicles[i], in.Params)
		pj, okj := predictedSOC(vehicles[j], in.Params)
		switch {
		case oki != okj:
			return !oki // 无观测的车辆排后（暂停业务分配）
		case !oki:
			return vehicles[i].VehicleID < vehicles[j].VehicleID
		case pi != pj:
			return pi < pj // 电量紧迫度：预测 SoC 升序
		}
		return vehicles[i].VehicleID < vehicles[j].VehicleID
	})
	for _, v := range vehicles {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		pred, ok := predictedSOC(v, in.Params)
		if !ok || !vehicleFresh(v, in.Now) {
			res.Rejected = append(res.Rejected, &contract.ChargingReject{
				VehicleID: v.VehicleID, Reason: "电量或位姿过期，暂停新业务分配",
			})
			continue
		}
		var forced bool
		var reason string
		switch {
		case pred < in.Params.ReserveThreshold:
			forced, reason = true, "低于保留阈值（强制补电）"
		case pred < in.Params.IdleThreshold:
			forced, reason = false, "空闲补电阈值内（机会补电）"
		default:
			continue
		}
		ch := pickCharger(in, v, used)
		if ch == nil {
			res.Rejected = append(res.Rejected, &contract.ChargingReject{
				VehicleID: v.VehicleID, Reason: "无可用兼容充电桩或配额", Forced: forced,
			})
			continue
		}
		used[ch.ChargerID]++
		if ch.PowerQuotaID != "" {
			used[ch.PowerQuotaID]++ // 按容量单位累计配额占用，供后续车辆比较剩余容量
		}
		res.Decisions = append(res.Decisions, &contract.ChargingDecision{
			VehicleID: v.VehicleID, ChargerID: ch.ChargerID, Reason: reason, Forced: forced,
		})
	}
	return res, nil
}
