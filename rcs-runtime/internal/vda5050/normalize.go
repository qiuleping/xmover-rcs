package vda5050

// 状态与能力归一化（04机器人与设施接入.md §2 统一契约）：把 VDA 5050
// state/connection 报文归一化为 DeviceSnapshot，执行状态按协议证据推断。
// 版本差异（主题、字段）在此收口；非预期版本与旧报文不推进当前状态。

import (
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// 连接与模式映射。
const (
	connOnline  = "ONLINE"
	connOffline = "OFFLINE"
)

// 归一化 operatingMode：MANUAL / AUTOMATIC / SEMI_AUTOMATIC → 内部枚举。
func normalizeMode(operatingMode string) rcsv1.DeviceSnapshot_OperatingMode {
	switch strings.ToUpper(operatingMode) {
	case "MANUAL":
		return rcsv1.DeviceSnapshot_MANUAL
	case "AUTOMATIC", "SEMI_AUTOMATIC":
		return rcsv1.DeviceSnapshot_AUTOMATIC
	default:
		return rcsv1.DeviceSnapshot_OPERATING_MODE_UNSPECIFIED
	}
}

// normalizeLoad 把 VDA 载荷信息归一化为 ObservedLoad。
func normalizeLoad(l loadInfo) *rcsv1.ObservedLoad {
	out := &rcsv1.ObservedLoad{State: rcsv1.ObservedLoad_UNKNOWN}
	switch l.LoadState {
	case "PRESENT":
		out.State = rcsv1.ObservedLoad_PRESENT
		if len(l.Loads) > 0 {
			item := l.Loads[0]
			ref := &rcsv1.LoadReference{LoadId: item.LoadId, LoadType: item.LoadType}
			if item.Weight > 0 {
				w := item.Weight
				ref.MassKg = &w
			}
			out.Load = ref
		}
	case "EMPTY":
		out.State = rcsv1.ObservedLoad_EMPTY
	}
	return out
}

// buildSnapshot 组装设备快照：模式、位姿、电量、载荷、故障与活动协议命令。
func buildSnapshot(d *deviceState) *rcsv1.DeviceSnapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	snap := &rcsv1.DeviceSnapshot{
		Session:     &rcsv1.DeviceSession{DeviceId: d.cfg.ID, SessionGeneration: d.generation},
		SnapshotSeq: d.snapshotSeq,
		Mode:        d.mode,
		Faults:      d.faults,
	}
	if !d.lastStateAt.IsZero() {
		snap.ObservedAt = timestamppb.New(d.lastStateAt)
	}
	if d.pose != nil {
		snap.Pose = d.pose
	}
	if d.soc != nil {
		snap.SocPercent = d.soc
	}
	if d.load != nil {
		snap.Load = d.load
	}
	// 活动协议命令：当前订单引用与进行中的动作（订单证据）。
	if d.lastOrderID != "" {
		snap.ActiveProtocolCommands = append(snap.ActiveProtocolCommands,
			&rcsv1.ProtocolCommandRef{
				ProtocolVersion: d.cfg.Protocol, OrderId: d.lastOrderID,
				OrderUpdateId: protoUint32(uint32(d.lastOrderUpdateID)),
			})
	}
	for actionID, status := range d.actionStates {
		if status == "FINISHED" || status == "FAILED" || status == "ABORTED" {
			continue // 已终态的动作不再活动
		}
		snap.ActiveProtocolCommands = append(snap.ActiveProtocolCommands,
			&rcsv1.ProtocolCommandRef{
				ProtocolVersion: d.cfg.Protocol, ActionId: actionID,
			})
	}
	return snap
}

// applyState 应用状态报文：版本与序号校验通过后更新设备状态（旧状态不推进）。
// 返回是否接受；非预期版本、旧 headerId 与旧订单更新号被拒绝。
func applyState(d *deviceState, s *stateMessage, at time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	// 非预期版本：报文协议版本必须等于设备配置版本。
	if s.Version != d.cfg.Protocol {
		return false
	}
	// 旧状态：headerId 单调递增，重复或更小序号不推进。
	if s.HeaderId > 0 && s.HeaderId <= d.lastHeaderID {
		return false
	}
	// 旧订单更新号：同订单回退更新号不推进当前订单（终态后补发的旧状态忽略）。
	if s.OrderId == d.lastOrderID && s.OrderUpdateId < d.lastOrderUpdateID {
		return false
	}
	if s.HeaderId > 0 {
		d.lastHeaderID = s.HeaderId
	}
	if s.OrderId != "" {
		d.lastOrderID = s.OrderId
		d.lastOrderUpdateID = s.OrderUpdateId
	}
	d.driving = s.Driving
	// 动作进度：合并最新 actionStates（保留各动作最后状态）。
	merged := make(map[string]string, len(s.ActionStates))
	for k, v := range d.actionStates {
		merged[k] = v
	}
	for _, a := range s.ActionStates {
		merged[a.ActionId] = a.ActionStatus
	}
	d.actionStates = merged

	// 模式与故障。
	if s.OperatingMode != "" {
		d.mode = normalizeMode(s.OperatingMode)
	}
	d.faults = nil
	for _, e := range s.Errors {
		subject := e.ErrorType
		d.faults = append(d.faults, &rcsv1.Issue{
			Code: e.ErrorType, Subject: subject, Message: e.ErrorText,
		})
	}
	if len(s.Errors) > 0 {
		d.mode = rcsv1.DeviceSnapshot_FAULTED
	}
	// 位姿、电量、载荷与地图。
	if s.AgvPosition.X != 0 || s.AgvPosition.Y != 0 || s.AgvPosition.MapId != "" {
		d.pose = &rcsv1.Pose{
			MapId: s.AgvPosition.MapId, FrameId: s.AgvPosition.MapId,
			XM: s.AgvPosition.X, YM: s.AgvPosition.Y,
			HeadingRad: protoFloat(s.AgvPosition.Theta),
		}
		d.currentMapID = s.AgvPosition.MapId
	}
	if s.BatteryState != nil {
		d.soc = protoFloat(*s.BatteryState)
	}
	if s.Load.LoadState != "" || len(s.Load.Loads) > 0 {
		d.load = normalizeLoad(s.Load)
	}
	d.lastStateAt = at
	d.snapshotSeq++
	return true
}

// applyConnection 应用连接报文：OFFLINE 置离线模式并保持现场快照，
// ONLINE 递增连接代次（重连恢复基线；会话登记 D13 接核心）。
func applyConnection(d *deviceState, c *connectionMessage, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c.ConnectionState == connOffline {
		d.online = false
		d.mode = rcsv1.DeviceSnapshot_OFFLINE
		return
	}
	if c.ConnectionState == connOnline && !d.online {
		d.online = true
		d.generation++
		// 重连后恢复自动模式基线；旧模式由后续状态报文更新。
		if d.mode == rcsv1.DeviceSnapshot_OFFLINE || d.mode == rcsv1.DeviceSnapshot_OPERATING_MODE_UNSPECIFIED {
			d.mode = rcsv1.DeviceSnapshot_AUTOMATIC
		}
	}
}

// inferOrderState 按设备最新状态推断订单执行状态（订单证据）。
func inferOrderState(d *deviceState, ref *rcsv1.ProtocolCommandRef) rcsv1.ExecutionState {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastOrderID != ref.GetOrderId() {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN // 车辆当前订单不是本命令
	}
	if ref.OrderUpdateId != nil && d.lastOrderUpdateID < int(*ref.OrderUpdateId) {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN // 车辆更新号未达本命令
	}
	for _, status := range d.actionStates {
		switch status {
		case "FAILED", "ABORTED":
			return rcsv1.ExecutionState_EXECUTION_FAILED
		case "RUNNING", "WAITING", "PAUSED":
			return rcsv1.ExecutionState_EXECUTION_RUNNING
		}
	}
	if d.driving {
		return rcsv1.ExecutionState_EXECUTION_RUNNING
	}
	return rcsv1.ExecutionState_EXECUTION_SUCCEEDED
}

// inferActionState 按设备最新动作进度推断即时动作执行状态。
func inferActionState(d *deviceState, actionID string) rcsv1.ExecutionState {
	d.mu.Lock()
	defer d.mu.Unlock()
	status, ok := d.actionStates[actionID]
	if !ok {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN
	}
	switch status {
	case "FINISHED":
		return rcsv1.ExecutionState_EXECUTION_SUCCEEDED
	case "RUNNING", "WAITING", "PAUSED":
		return rcsv1.ExecutionState_EXECUTION_RUNNING
	case "FAILED", "ABORTED":
		return rcsv1.ExecutionState_EXECUTION_FAILED
	default:
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN
	}
}

// protoUint32 构造可选 uint32 字段。
func protoUint32(v uint32) *uint32 { return &v }

// protoFloat 构造可选 double 字段。
func protoFloat(v float64) *float64 { return &v }
