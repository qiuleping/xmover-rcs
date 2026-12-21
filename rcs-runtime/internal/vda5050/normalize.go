package vda5050

// 状态与能力归一化（04机器人与设施接入.md §2 统一契约）：把 VDA 5050
// state/connection 报文归一化为 DeviceSnapshot，执行状态按协议证据推断。
// 版本差异（主题、字段）在此收口；非预期版本与旧报文不推进当前状态。

import (
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/vda5050/gateway"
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
// 位姿仅在定位有效且未超期时输出（心跳刷新不会让旧位姿看起来新鲜）；活动订单
// 仅保留车辆当前声明的订单（订单为空表示订单未知）。
func buildSnapshot(d *deviceState) *rcsv1.DeviceSnapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	snap := &rcsv1.DeviceSnapshot{
		Session:     &rcsv1.DeviceSession{DeviceId: d.cfg.ID, SessionGeneration: d.generation},
		SnapshotSeq: d.snapshotSeq,
		Mode:        d.mode,
		Faults:      d.faults,
	}
	// 订单契约判定台账随快照上报（observe 记“本应拒绝”，enforce 记实际拒绝）。
	if len(d.contractNotes) > 0 {
		snap.Faults = append(append([]*rcsv1.Issue{}, d.faults...), d.contractNotes...)
	}
	// 地图版本能力 N/A 证据随快照上报：验收按 N/A 记录，不得当作 pass。
	if len(d.revisionNotes) > 0 {
		snap.Faults = append(append([]*rcsv1.Issue{}, snap.Faults...), d.revisionNotes...)
	}
	if !d.lastStateAt.IsZero() {
		snap.ObservedAt = timestamppb.New(d.lastStateAt)
	}
	if d.pose != nil && (d.staleAfter <= 0 || time.Since(d.poseAt) <= d.staleAfter) {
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
	// R02 完成证据随快照上报：核心据此判定订单是否真正到达终点，缺省保持为空。
	snap.NodeStates = d.nodeStates
	snap.EdgeStates = d.edgeStates
	if d.lastNodeSequenceID != nil {
		seq := uint32(*d.lastNodeSequenceID)
		snap.LastNodeSequenceId = &seq
	}
	snap.LastNodeId = d.lastNodeID
	// 地图版本证据（R02）：车端最近声明的已装载地图版本，供核心判定同 mapId 版本。
	if len(d.mapVersions) > 0 {
		ids := make([]string, 0, len(d.mapVersions))
		for mapID := range d.mapVersions {
			ids = append(ids, mapID)
		}
		sort.Strings(ids)
		snap.Maps = make([]*rcsv1.DeviceMapRef, 0, len(ids))
		for _, mapID := range ids {
			snap.Maps = append(snap.Maps, &rcsv1.DeviceMapRef{
				MapId: mapID, MapVersion: d.mapVersions[mapID],
			})
		}
	}
	return snap
}

// positionValid 判断状态报文定位是否有效：显式 positionInitialized 以其为准；
// 旧报文缺省时按地图标识或非零坐标判定（全零且无地图视为定位未知）。
func positionValid(p pos) bool {
	if p.PositionInitialized != nil {
		return *p.PositionInitialized
	}
	return p.MapId != "" || p.X != 0 || p.Y != 0
}

// parseStateTime 解析状态报文声明的可信时间；空或格式非法返回零值。
func parseStateTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// firstNonEmpty 返回第一个非空字符串，全部为空时返回空串（位置图节点回退用）。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// applyState 应用状态报文：版本、可信时间与序号校验通过后更新设备状态（旧状态不推进）。
// 返回是否接受；非预期版本、旧 headerId、旧可信时间与旧订单更新号被拒绝。
func applyState(d *deviceState, s *stateMessage, at time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	// 非预期版本：报文协议版本必须等于设备配置版本。
	if s.Version != d.cfg.Protocol {
		return false
	}
	// 可信时间：报文声明的状态时间回退视为乱序旧状态（时钟不可信或迟到）拒绝。
	if msgAt := parseStateTime(s.Timestamp); !msgAt.IsZero() {
		if !d.lastStateMsgAt.IsZero() && msgAt.Before(d.lastStateMsgAt) {
			return false
		}
		d.lastStateMsgAt = msgAt
	}
	// 旧状态：headerId 单调递增，重复或更小序号不推进。
	if s.HeaderId > 0 && s.HeaderId <= d.lastHeaderID {
		return false
	}
	// 旧订单更新号：同订单回退更新号不推进当前订单（终态后补发的旧状态忽略）。
	if s.OrderId != "" && s.OrderId == d.lastOrderID && s.OrderUpdateId < d.lastOrderUpdateID {
		return false
	}
	if s.HeaderId > 0 {
		d.lastHeaderID = s.HeaderId
	}
	// 活动订单以车辆当前声明为准：orderId 为空表示订单未知，清除旧订单证据。
	if s.OrderId != "" {
		d.lastOrderID = s.OrderId
		d.lastOrderUpdateID = s.OrderUpdateId
	} else {
		d.lastOrderID = ""
		d.lastOrderUpdateID = 0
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
	// 位姿只在定位有效时更新；心跳或无定位报文不刷新位姿时间（旧位姿按期失效）。
	// FrameId 优先用车辆最后已知图节点（lastNodeId，调度位置基线），缺省回退地图标识
	// （Q01 生产闭环：仿真/真实 VDA 车按图节点上报位置，调度图可达性判定才有意义）。
	if positionValid(s.AgvPosition) {
		// LOAD_CONFIRM 是事件型证据（TTL=0）：地图切换后旧的装载确认失效，
		// 必须由新地图的 state.maps[] 重新声明，不能沿用上一张图的版本。
		if s.AgvPosition.MapId != "" && d.currentMapID != "" && s.AgvPosition.MapId != d.currentMapID {
			d.mapVersions = nil
		}
		d.pose = &rcsv1.Pose{
			MapId: s.AgvPosition.MapId, FrameId: firstNonEmpty(s.LastNodeId, s.AgvPosition.MapId),
			XM: s.AgvPosition.X, YM: s.AgvPosition.Y,
			HeadingRad: protoFloat(s.AgvPosition.Theta),
		}
		d.poseAt = at
		d.currentMapID = s.AgvPosition.MapId
	}
	if s.BatteryState != nil {
		d.soc = protoFloat(*s.BatteryState)
	}
	if s.Load.LoadState != "" || len(s.Load.Loads) > 0 {
		d.load = normalizeLoad(s.Load)
	}
	// R02 完成证据：本帧未上报即视为不可证明，清空旧值，禁止复用上一帧的
	// 节点/边/序号证据（缺证据帧只能是 UNKNOWN，I02）。
	d.lastNodeID = s.LastNodeId
	if s.LastNodeSequenceId != nil {
		seq := *s.LastNodeSequenceId
		d.lastNodeSequenceID = &seq
	} else {
		d.lastNodeSequenceID = nil
	}
	if len(s.NodeStates) > 0 {
		d.nodeStates = make([]*rcsv1.ProtocolNodeState, 0, len(s.NodeStates))
		for _, n := range s.NodeStates {
			d.nodeStates = append(d.nodeStates, &rcsv1.ProtocolNodeState{
				NodeId: n.NodeId, SequenceId: uint32(n.SequenceId), Released: n.Released,
				ObservedAt: timestamppb.New(at.UTC()),
			})
		}
	} else {
		d.nodeStates = nil
	}
	if len(s.EdgeStates) > 0 {
		d.edgeStates = make([]*rcsv1.ProtocolEdgeState, 0, len(s.EdgeStates))
		for _, e := range s.EdgeStates {
			d.edgeStates = append(d.edgeStates, &rcsv1.ProtocolEdgeState{
				EdgeId: e.EdgeId, SequenceId: uint32(e.SequenceId), Released: e.Released,
				ObservedAt: timestamppb.New(at.UTC()),
			})
		}
	} else {
		d.edgeStates = nil
	}
	// 地图版本证据（R02）：车端 maps[] 声明已装载地图版本。空集合表示未上报，
	// 保留最近已知版本（地图装载版本不会逐帧变化，心跳帧常省略该数组）。
	if len(s.Maps) > 0 {
		versions := make(map[string]string, len(s.Maps))
		for _, m := range s.Maps {
			if m.MapId == "" {
				continue
			}
			versions[m.MapId] = m.MapVersion
		}
		d.mapVersions = versions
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
		// LOAD_CONFIRM 是会话级事件（TTL=0）：重连即失效，地图版本必须由
		// 新会话的 state.maps[] 重新声明后才构成完成证据。
		d.mapVersions = nil
		// 重连后恢复自动模式基线；旧模式由后续状态报文更新。
		if d.mode == rcsv1.DeviceSnapshot_OFFLINE || d.mode == rcsv1.DeviceSnapshot_OPERATING_MODE_UNSPECIFIED {
			d.mode = rcsv1.DeviceSnapshot_AUTOMATIC
		}
	}
}

// mapRevisionVerdict 是订单地图版本的证据判定（ACC-R02-03）。
type mapRevisionVerdict int

const (
	// mapRevisionMatch：车端声明了同 mapId 的同版本，构成完成证据。
	mapRevisionMatch mapRevisionVerdict = iota
	// mapRevisionMismatch：车端声明了地图版本但与订单不一致（旧版本/其他版本）。
	mapRevisionMismatch
	// mapRevisionCapabilityNA：车型 profile 声明不提供地图版本能力（或来源本期未启用）。
	// 该情况下“版本一致”无法被证明，能力记为 N/A，绝不能记为 pass。
	mapRevisionCapabilityNA
	// mapRevisionNotDeclared：车型支持地图版本，但车端当前未声明 maps[]，
	// 证据缺失（UNKNOWN），不等于能力 N/A。
	mapRevisionNotDeclared
)

// mapRevisionVerdictOf 判定订单声明版本与车端 maps[] 声明的关系（调用方须持锁）。
//
// 能力 N/A 以车型 profile 为依据：只有 SupportsMapRevision=false 或来源本期未启用
// 才记 N/A；车型声明支持但车端未上报 maps[] 属于证据缺失（UNKNOWN）。
func (d *deviceState) mapRevisionVerdictOf(mapID, revision string) mapRevisionVerdict {
	if !d.mapRevisionSupported {
		return mapRevisionCapabilityNA
	}
	switch d.mapRevisionSource {
	case gateway.MapRevisionSourceLoadConfirm:
		if d.mapRevisionTTL != 0 {
			return mapRevisionCapabilityNA // 事件型证据配置非法，按能力不生效处理
		}
		if len(d.mapVersions) == 0 {
			return mapRevisionNotDeclared
		}
		if mapID != "" && d.mapVersions[mapID] == revision {
			return mapRevisionMatch
		}
		return mapRevisionMismatch
	case gateway.MapRevisionSourceFactsheet:
		// 本期 factsheet 来源顺延：保留枚举但不生效。
		return mapRevisionCapabilityNA
	default:
		return mapRevisionCapabilityNA
	}
}

// noteRevisionCapabilityNA 记录“车型不提供地图版本能力”的证据（按订单去重）：
// 能力 N/A 只用于验收台账与运维定位，不得据此放宽完成判定（仍回退 UNKNOWN）。
func (d *deviceState) noteRevisionCapabilityNA(orderID string) {
	d.noteRevisionIssue(orderID, "MAP_REVISION_CAPABILITY_NA",
		"车型 profile 声明不提供地图版本证据，能力记为 N/A（不判成功）")
}

// noteRevisionIssue 记录地图版本证据缺口（按订单+业务码去重，最多保留 4 条）：
// 只用于验收台账与运维定位，不改变判定以外的业务结果。
func (d *deviceState) noteRevisionIssue(orderID, code, message string) {
	if orderID == "" {
		return
	}
	key := orderID + ":" + code
	if d.revisionNANoted == key {
		return
	}
	d.revisionNANoted = key
	d.revisionNotes = append(d.revisionNotes, &rcsv1.Issue{
		Code: code, Subject: orderID, Message: message,
	})
	if len(d.revisionNotes) > 4 {
		d.revisionNotes = d.revisionNotes[len(d.revisionNotes)-4:]
	}
}

// inferOrderState 按设备最新状态推断订单执行状态（订单证据，R02）。
//
// 成功判定必须同时满足（23Q0 §2.1，任一不满足即 EXECUTION_UNKNOWN）：
//  1. 订单号与更新号与当前命令一致；
//  2. 期望终点序号已声明，且车端 lastNodeSequenceId ≥ 该序号；
//  3. 本订单已释放的边全部出现在车端 edgeStates 中（且标记已释放）；
//  4. 本订单的动作全部到达 FINISHED（缺失视为不可证明）；
//  5. 车辆未在行驶，且位姿可信、新鲜、与订单地图一致、停在终点节点；
//  6. 订单声明 mapRevision 时，车端 maps[] 必须声明同 mapId 的同版本（ACC-R02-03）。
//
// 禁止用“车辆已停 + 无活动动作”推断成功（I01）：这类停车帧只能得到 UNKNOWN。
func inferOrderState(d *deviceState, ref *rcsv1.ProtocolCommandRef) rcsv1.ExecutionState {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastOrderID != ref.GetOrderId() {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN // 车辆当前订单不是本命令
	}
	if ref.OrderUpdateId != nil && d.lastOrderUpdateID < int(*ref.OrderUpdateId) {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN // 车辆更新号未达本命令
	}
	// 失败与运行中优先于完成判定。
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
	// ---- 到达终点的完成证据（R02）：任一缺失即不可证明，回退 UNKNOWN ----
	ev := d.orderEvidence
	if !ev.has || ev.orderID != ref.GetOrderId() {
		// 适配器不认识本订单（重启/换实例）时，边与动作证据无从回证。
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN
	}
	// 期望终点序号：订单声明优先；命令显式声明（含单节点 0）覆盖订单声明。
	// “未声明”与“声明为 0”必须区分：单节点订单的期望终点序号就是 0。
	expected := ev.terminalSeq
	declared := ev.terminalSeqDeclared
	if ref.ExpectedLastNodeSequenceId != nil {
		expected = int(ref.GetExpectedLastNodeSequenceId())
		declared = true
	}
	if !declared || expected < 0 {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN
	}
	// 车端必须上报 LastNodeSequenceId，且不早于期望终点。
	if d.lastNodeSequenceID == nil || *d.lastNodeSequenceID < expected {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN
	}
	// 本订单已释放的边必须全部出现在车端 EdgeStates（并标记已释放）。
	reached := make(map[string]bool, len(d.edgeStates))
	for _, e := range d.edgeStates {
		if e.GetReleased() {
			reached[e.GetEdgeId()] = true
		}
	}
	for _, edgeID := range ev.releasedEdges {
		if !reached[edgeID] {
			return rcsv1.ExecutionState_EXECUTION_UNKNOWN
		}
	}
	// 本订单动作必须全部 FINISHED（缺失即不可证明）。
	for _, actionID := range ev.actionIDs {
		if d.actionStates[actionID] != "FINISHED" {
			return rcsv1.ExecutionState_EXECUTION_UNKNOWN
		}
	}
	// 位置证据：位姿可信且新鲜，并停在终点节点与同一地图。
	if d.pose == nil || d.poseAt.IsZero() {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN
	}
	if d.staleAfter > 0 && time.Since(d.poseAt) > d.staleAfter {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN
	}
	if ev.terminalNodeID != "" && d.lastNodeID != "" && d.lastNodeID != ev.terminalNodeID {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN
	}
	if ev.mapID != "" && d.pose.GetMapId() != "" && d.pose.GetMapId() != ev.mapID {
		return rcsv1.ExecutionState_EXECUTION_UNKNOWN
	}
	// 地图版本证据（ACC-R02-03）：订单声明版本时，车端必须声明同 mapId 的同版本；
	// 缺声明（能力 N/A）或版本不一致都不可证明，不得以“同 mapId + 停车 + 到达节点”
	// 判成功。能力 N/A 只登记证据，不构成 pass。
	if ev.mapRevision != "" {
		switch d.mapRevisionVerdictOf(ev.mapID, ev.mapRevision) {
		case mapRevisionMatch:
		case mapRevisionCapabilityNA:
			d.noteRevisionIssue(ev.orderID, "MAP_REVISION_CAPABILITY_NA",
				"车型 profile 声明不提供地图版本证据：能力 N/A，不判成功")
			return rcsv1.ExecutionState_EXECUTION_UNKNOWN
		case mapRevisionNotDeclared:
			d.noteRevisionIssue(ev.orderID, "MAP_REVISION_NOT_DECLARED",
				"车型支持地图版本但车端未声明 maps[]：证据缺失，不判成功")
			return rcsv1.ExecutionState_EXECUTION_UNKNOWN
		default:
			d.noteRevisionIssue(ev.orderID, "MAP_REVISION_MISMATCH",
				"车端地图版本与订单声明不一致，完成判定保持 UNKNOWN")
			return rcsv1.ExecutionState_EXECUTION_UNKNOWN
		}
	}
	// 订单未声明版本：按 v2 标记分流（不读 DB、不加线协议字段）。
	//   - required（新核心订单带 StartSequence）：版本不可证明，绝不判成功；
	//   - 非 required（legacy 直接订单）：按其余证据判定，成功时记录 LEGACY_NO_REVISION，
	//     R02 记 N/A 不记 pass。
	if ev.mapRevision == "" {
		if ev.revisionRequired {
			d.noteRevisionIssue(ev.orderID, "MAP_REVISION_MISSING",
				"订单未声明地图版本但属新核心订单（带起始序号），完成判定保持 UNKNOWN")
			return rcsv1.ExecutionState_EXECUTION_UNKNOWN
		}
		d.noteRevisionIssue(ev.orderID, "LEGACY_NO_REVISION",
			"legacy 订单未声明地图版本：R02 记为 N/A，不构成版本匹配证据")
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
