package core

// 运营态势只读服务（D22，V1.1「运营只读版」）。
//
// 只读约束：本文件的方法不写业务表、不改资源状态、不递增版本；成功读取不落审计，
// 仅鉴权失败按 22 契约 §3.3 写拒绝审计（由 consoleAuthorize 完成）。
// 授权沿用 ConsoleOps 的站点级动作码判定（fail-closed）：任务 task.read、
// 车辆/设施/资源/等待图 fleet.read、告警 alarm.read、生产控制面 system.read。
//
// 聚合失败语义：任务详情与生产控制面按子块独立查询，单个子块失败只写入
// blockErrors/unavailableBlocks 并照常返回其余子块，避免整页 500。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
	"rcs.local/runtime/internal/store"
)

// 只读动作码（与前端权限码对齐，见 console_grants）。
const (
	consoleActionTaskRead   = "task.read"
	consoleActionFleetRead  = "fleet.read"
	consoleActionAlarmRead  = "alarm.read"
	consoleActionSystemRead = "system.read"
	// D-06 字段级可见性：生产态势敏感字段（操作者/审批人/票据/租约持有者/
	// 降级授权范围与隔离证据）单独授权，仅运维持有。
	consoleActionSystemReadSensitive = "system.read.sensitive"
)

// D-06 打码字段路径（与契约 22-1 第 11 节一致，前端按路径灰锁展示）。
const (
	redactedModeUpdatedBy   = "mode.updatedBy"
	redactedEpochTimelineID = "epoch.timelineId"
	redactedEpochPromotedBy = "epoch.promotedBy"
	redactedEpochReason     = "epoch.reason"
	redactedGateApprovers   = "gates[].approvers"
	redactedGateScope       = "gates[].scope"
	redactedGateTicket      = "gates[].ticket"
	redactedGateActor       = "gates[].actor"
	redactedGateBootID      = "gates[].bootId"
	redactedLeaseHolderNode = "lease.holderNode"
	redactedLeaseHolderInst = "lease.holderInstance"
	redactedLeaseGrantID    = "lease.grantId"
	redactedGrantScopeJSON  = "degradedGrant.scopeJson"
	redactedGrantApprovedBy = "degradedGrant.approvedBy"
	redactedGrantTicket     = "degradedGrant.ticket"
	redactedBlockIsolation  = "isolationEvidence"
)

// 只读查询预算与默认阈值（站点暂无配置项，先固定并在契约中标注）。
const (
	consoleQueryMaxRunes       = 64               // query 关键字长度上限
	consoleDeviceStaleAfter    = 90 * time.Second // 3× 约定上报周期 30s（06 §3）
	consoleAlarmOfflineAfter   = 90 * time.Second // 设备离线判定窗
	consoleAlarmWaitTimeout    = 10 * time.Minute // 任务等待超时判定窗
	consoleAlarmBatteryPercent = 20.0             // 低电量阈值（百分比）
	consoleAlarmBacklogPending = 100              // 单目的端未确认积压阈值
	consoleAlarmMaxItems       = 2000             // 告警派生上限（防全表扫描放大）
	consoleDetailStepLimit     = 500              // 详情步骤上限
	consoleDetailHandoverLimit = 100              // 详情交接上限
	consoleFacilityActionAge   = 24 * time.Hour   // 设施未决动作回看窗口
	consoleIsolationFile       = "fence-evidence.json"
)

// 任务非终态（用于"卡滞/未闭环"口径）：与 activation.go 的终态集合保持一致。
const consoleTerminalStatesSQL = "(9,10,11)"

// consoleQueryError 构造只读参数错误（稳定 INVALID_REQUEST）。
func consoleQueryError(message string) error {
	return consoleError(codes.InvalidArgument, "INVALID_REQUEST", message, nil)
}

// validateConsoleQuery 校验模糊查询关键字长度（不解释通配符）。
func validateConsoleQuery(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if len([]rune(value)) > consoleQueryMaxRunes {
		return "", consoleQueryError("query 超过 64 字符")
	}
	return value, nil
}

// parseTaskStateFilter 解析 TASK_* 状态名；空串表示不过滤。
func parseTaskStateFilter(raw string) (int32, bool, error) {
	value := strings.ToUpper(strings.TrimSpace(raw))
	if value == "" {
		return 0, false, nil
	}
	if value == "TASK_STATE_UNSPECIFIED" {
		return 0, false, nil
	}
	v, ok := rcsv1.TaskState_value[value]
	if !ok {
		return 0, false, consoleQueryError("state 非法: " + raw)
	}
	return v, true, nil
}

// taskStateName 返回任务状态的契约枚举名。
func taskStateName(v int32) string {
	if name, ok := rcsv1.TaskState_name[v]; ok {
		return name
	}
	return "TASK_STATE_UNSPECIFIED"
}

// taskPriorityName 返回优先级类别的契约枚举名。
func taskPriorityName(v int32) string {
	if name, ok := rcsv1.TaskPriorityClass_name[v]; ok {
		return name
	}
	return "TASK_PRIORITY_CLASS_UNSPECIFIED"
}

// taskActionTypeName 返回任务动作类型的契约枚举名。
func taskActionTypeName(v int32) string {
	if name, ok := rcsv1.TaskAction_Type_name[v]; ok {
		return name
	}
	return "TYPE_UNSPECIFIED"
}

// blockError 构造子块失败说明。
func blockError(block, code, message string) *rcsv1.BlockError {
	return &rcsv1.BlockError{Block: block, Code: code, Message: message}
}

// mapBlockError 把存储错误映射为稳定的子块错误码。
func mapBlockError(block string, err error) *rcsv1.BlockError {
	st, ok := status.FromError(err)
	if !ok {
		return blockError(block, "BLOCK_UNAVAILABLE", "子块读取失败")
	}
	switch st.Code() {
	case codes.InvalidArgument:
		return blockError(block, "BLOCK_INVALID", st.Message())
	case codes.NotFound:
		return blockError(block, "BLOCK_NOT_FOUND", st.Message())
	default:
		return blockError(block, "BLOCK_UNAVAILABLE", "子块读取失败")
	}
}

// ---------- 任务列表 ----------

// ListTasks 分页查询任务（服务端筛选 + 总数 + 下一页游标）。
func (s *Service) ListTasks(ctx context.Context, req *rcsv1.ListTasksRequest) (*rcsv1.ListTasksReply, error) {
	if _, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionTaskRead, false); err != nil {
		return nil, err
	}
	query, err := validateConsoleQuery(req.GetQuery())
	if err != nil {
		return nil, err
	}
	state, hasState, err := parseTaskStateFilter(req.GetState())
	if err != nil {
		return nil, err
	}
	return s.store.listConsoleTasks(ctx, s.siteID, req, query, state, hasState)
}

// ---------- 任务详情聚合 ----------

// GetTaskDetail 聚合任务概要、步骤、版本组合、载荷与交接；子块失败部分返回。
func (s *Service) GetTaskDetail(ctx context.Context, req *rcsv1.GetTaskDetailRequest) (*rcsv1.TaskDetailView, error) {
	if _, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionTaskRead, false); err != nil {
		return nil, err
	}
	taskID := strings.TrimSpace(req.GetTaskId())
	if taskID == "" {
		return nil, consoleQueryError("缺少 taskId")
	}
	view, err := s.store.consoleTaskDetail(ctx, s.siteID, taskID, req.GetIncludePayload())
	if err != nil {
		return nil, err
	}
	return view, nil
}

// ---------- 车辆清单 ----------

// ListDevices 返回车辆清单、在线状态、位姿与派发门禁只读投影。
func (s *Service) ListDevices(ctx context.Context, req *rcsv1.ListDevicesRequest) (*rcsv1.ListDevicesReply, error) {
	if _, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionFleetRead, false); err != nil {
		return nil, err
	}
	query, err := validateConsoleQuery(req.GetQuery())
	if err != nil {
		return nil, err
	}
	var dispatchable *bool
	if raw := strings.TrimSpace(req.GetDispatchable()); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, consoleQueryError("dispatchable 只接受 true/false")
		}
		dispatchable = &v
	}
	return s.store.listConsoleDevices(ctx, s.siteID, req, query, dispatchable)
}

// ---------- 设施清单 ----------

// ListFacilities 返回设施清单与未决动作（只读派生，无设施主数据表）。
func (s *Service) ListFacilities(ctx context.Context, req *rcsv1.ListFacilitiesRequest) (*rcsv1.ListFacilitiesReply, error) {
	if _, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionFleetRead, false); err != nil {
		return nil, err
	}
	query, err := validateConsoleQuery(req.GetQuery())
	if err != nil {
		return nil, err
	}
	kind := strings.ToUpper(strings.TrimSpace(req.GetKind()))
	// V1.2：设施种类统一大写；LIFT 仅作入参别名归一为 ELEVATOR（24 §1：机器人电梯与
	// 货物提升机语义独立，对外不再暴露 LIFT），输出不出现两个电梯类。
	if kind == "LIFT" {
		kind = "ELEVATOR"
	}
	switch kind {
	case "", "CHARGER", "RESOURCE", "UNKNOWN", "GATE", "ELEVATOR", "CARGO_LIFT", "CONVEYOR":
	default:
		return nil, consoleQueryError("kind 非法: " + req.GetKind())
	}
	return s.store.listConsoleFacilities(ctx, s.siteID, req, query, kind)
}

// ---------- 资源账本 ----------

// GetResourceLedger 返回资源授权账本（占用、预约、冻结）。
func (s *Service) GetResourceLedger(ctx context.Context, req *rcsv1.GetResourceLedgerRequest) (*rcsv1.ResourceLedgerView, error) {
	if _, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionFleetRead, false); err != nil {
		return nil, err
	}
	query, err := validateConsoleQuery(req.GetQuery())
	if err != nil {
		return nil, err
	}
	return s.store.consoleResourceLedger(ctx, s.siteID, req, query)
}

// ---------- 等待图 ----------

// GetWaitingGraph 返回等待图只读快照（含 2 环风险标记）。
func (s *Service) GetWaitingGraph(ctx context.Context, req *rcsv1.GetWaitingGraphRequest) (*rcsv1.WaitingGraphView, error) {
	if _, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionFleetRead, false); err != nil {
		return nil, err
	}
	return s.store.consoleWaitingGraph(ctx, s.siteID, req)
}

// ---------- 告警 ----------

// ListAlarms 返回四类告警的只读派生视图（无告警实体表，见 gaps）。
func (s *Service) ListAlarms(ctx context.Context, req *rcsv1.ListAlarmsRequest) (*rcsv1.ListAlarmsReply, error) {
	if _, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionAlarmRead, false); err != nil {
		return nil, err
	}
	category := strings.ToUpper(strings.TrimSpace(req.GetCategory()))
	switch category {
	case "", "DEVICE_OFFLINE", "TASK_WAIT_TIMEOUT", "OUTBOX_BACKLOG", "BATTERY_CHARGER":
	default:
		return nil, consoleQueryError("category 非法: " + req.GetCategory())
	}
	stateFilter := strings.ToUpper(strings.TrimSpace(req.GetState()))
	switch stateFilter {
	case "", "PRODUCED", "ACKNOWLEDGED", "RECOVERED":
	default:
		return nil, consoleQueryError("state 非法: " + req.GetState())
	}
	thresholds := alarmThresholds(req)
	return s.store.listConsoleAlarms(ctx, s.siteID, req, category, stateFilter, thresholds)
}

// alarmThresholds 归一化告警阈值（0 = 服务端缺省）。
func alarmThresholds(req *rcsv1.ListAlarmsRequest) *rcsv1.AlarmThresholds {
	out := &rcsv1.AlarmThresholds{
		OfflineAfterSeconds: uint32(consoleAlarmOfflineAfter / time.Second),
		WaitTimeoutSeconds:  uint32(consoleAlarmWaitTimeout / time.Second),
		BatteryThreshold:    consoleAlarmBatteryPercent,
		BacklogThreshold:    consoleAlarmBacklogPending,
	}
	if v := req.GetOfflineAfterSeconds(); v > 0 {
		out.OfflineAfterSeconds = v
	}
	if v := req.GetWaitTimeoutSeconds(); v > 0 {
		out.WaitTimeoutSeconds = v
	}
	if v := req.GetBatteryThreshold(); v > 0 {
		out.BatteryThreshold = v
	}
	if v := req.GetBacklogThreshold(); v > 0 {
		out.BacklogThreshold = v
	}
	return out
}

// ---------- 生产控制面 ----------

// GetProductionState 返回 D18 六视图只读快照；子块失败部分返回。
// D-06：页面闸为 system.read（调度员可见），敏感字段需 system.read.sensitive；
// 缺少敏感授权时按字段打码返回 200，不做整页 403。
func (s *Service) GetProductionState(ctx context.Context, req *rcsv1.GetProductionStateRequest) (*rcsv1.ProductionStateView, error) {
	principal, err := s.consoleAuthorize(ctx, req.GetContext(), req.GetActor(),
		consoleActionSystemRead, false)
	if err != nil {
		return nil, err
	}
	// 敏感可见性是可选授权：查询失败按 fail-closed 打码处理，但授权表整体不可读
	// 属基础设施故障，返回 503 以便前端区分重试与无权限。
	sensitive, err := s.store.HasConsoleGrant(ctx, s.siteID, principal,
		consoleActionSystemReadSensitive)
	if err != nil {
		s.logger.Warn("console sensitive grant lookup failed", "error", err)
		return nil, consoleError(codes.Unavailable, "AUTH_STORE_UNAVAILABLE",
			"授权存储不可读，请稍后重试", nil)
	}
	view := &rcsv1.ProductionStateView{HaEnabled: s.ha.Enabled()}
	now := time.Now().UTC()

	// 视图 1：生产模式。
	if state, err := s.store.GetProductionState(ctx, s.siteID); err != nil {
		view.BlockErrors = append(view.BlockErrors, mapBlockError("mode", err))
		view.UnavailableBlocks = append(view.UnavailableBlocks, "mode")
	} else {
		view.Mode = &rcsv1.ProductionModeView{
			Exists: state.Exists, Mode: state.Mode, ReconcilePhase: state.ReconcilePhase,
			ProtectionLevel: state.ProtectionLevel, Reason: state.Reason,
			SiteEpoch: state.SiteEpoch, DegradedGrantId: state.DegradedGrantID,
			UpdatedBy: state.UpdatedBy, UpdatedAt: tsOrNil(state.UpdatedAt),
			LeaseTokenPresent: state.LeaseToken != "",
		}
	}

	// 视图 2：站点代次（当前代次 + 强制策略）。
	if snap, err := s.store.loadEpochSnapshot(ctx, s.store.db, s.siteID); err != nil {
		view.BlockErrors = append(view.BlockErrors, mapBlockError("epoch", err))
		view.UnavailableBlocks = append(view.UnavailableBlocks, "epoch")
	} else {
		epoch := &rcsv1.EpochView{
			Epoch: snap.Epoch, TimelineId: snap.TimelineID,
			HasEpoch: snap.HasEpoch, Enforcement: snap.Enforcement,
		}
		if detail, err := s.store.currentEpochDetail(ctx, s.siteID); err != nil {
			// 代次明细（晋升人/时间/原因）读取失败不能静默丢字段：
			// 基础代次照常返回，明细按子块标注不可用。
			view.BlockErrors = append(view.BlockErrors, mapBlockError("epochDetail", err))
			view.UnavailableBlocks = append(view.UnavailableBlocks, "epochDetail")
		} else if detail != nil {
			epoch.PromotedAt = tsOrNil(detail.PromotedAt)
			epoch.PromotedBy = detail.PromotedBy
			epoch.Reason = detail.Reason
		}
		view.Epoch = epoch
	}

	// 视图 3：三重门禁——本地 ingress/dispatch 门禁文件读取快照（判定逻辑仍在核心）。
	// 未启用 HA 时不下发门禁（契约 22-1 §9：haEnabled=false 时 gates 为空）。
	// 门禁读取失败同时保留两种表现：gates[].error 给逐项细节，blockErrors[block=gates]
	// 供写入态派生判 UNKNOWN（契约 22-1 §9.2）；门禁按单一子块登记，两条同时失败只记一次，
	// 且不写 unavailableBlocks（门禁仍完整下发，只是逐项降级）。
	if s.ha.Enabled() {
		readings := s.ha.gates.Status()
		gateFailed := false
		for _, name := range []string{ha.GateIngress, ha.GateDispatch} {
			reading := readings[name]
			gate := &rcsv1.LocalGateView{
				Gate: name, Approved: reading.Approved, SiteId: reading.SiteID,
				BootId: reading.BootID, Actor: reading.Actor, Ticket: reading.Ticket,
				Approvers: reading.Approvers, Scope: reading.Scope,
				ApprovedAt: tsOrNil(reading.ApprovedAt), ExpiresAt: tsOrNilPtr(reading.ExpiresAt),
				Reason: reading.Reason,
			}
			if reading.Epoch != nil {
				v := *reading.Epoch
				gate.Epoch = &v
			}
			if reading.Err != nil {
				gate.Error = reading.Err.Error()
				if !gateFailed {
					// 门禁条目仍完整下发、只是逐项带 error，故不列入 unavailableBlocks，
					// 避免前端误判整块未取到而隐藏门禁行；只在 blockErrors 标注该块读失败，
					// 供写入态派生判 UNKNOWN（契约 22-1 §9/§9.2）。
					view.BlockErrors = append(view.BlockErrors, blockError("gates", "BLOCK_UNAVAILABLE",
						"门禁 "+reading.Name+" 读取失败"))
					gateFailed = true
				}
			}
			view.Gates = append(view.Gates, gate)
		}
	}

	// 视图 4：生产租约（不返回租约令牌原文）。
	if lease, found, err := queryLease(ctx, s.store.db, s.siteID); err != nil {
		view.BlockErrors = append(view.BlockErrors, mapBlockError("lease", err))
		view.UnavailableBlocks = append(view.UnavailableBlocks, "lease")
	} else if found {
		view.Lease = &rcsv1.LeaseView{
			Found: true, Active: lease.Active(now), HolderNode: lease.NodeID,
			HolderInstance: lease.BootID, Mode: lease.Mode,
			ProtectionTier: lease.ProtectionTier, GrantId: lease.GrantID,
			Epoch: lease.Epoch, HeartbeatAt: tsOrNil(lease.HeartbeatAt),
			ExpiresAt: tsOrNil(lease.ExpiresAt),
		}
	} else {
		view.Lease = &rcsv1.LeaseView{Found: false}
	}

	// 视图 5：降级授权（当前生效或最近一条）。
	if snap, err := s.store.loadEpochSnapshot(ctx, s.store.db, s.siteID); err == nil {
		grant, found, err := queryLatestDegradedGrant(ctx, s.store.db, s.siteID)
		if err != nil {
			view.BlockErrors = append(view.BlockErrors, mapBlockError("degradedGrant", err))
			view.UnavailableBlocks = append(view.UnavailableBlocks, "degradedGrant")
		} else if !found {
			view.DegradedGrant = &rcsv1.DegradedGrantView{Found: false}
		} else {
			valid, reason := grant.ValidAt(now, snap.Epoch, snap.TimelineID)
			scopeJSON := "{}"
			if raw, err := json.Marshal(grant.Scope); err == nil {
				scopeJSON = string(raw)
			}
			view.DegradedGrant = &rcsv1.DegradedGrantView{
				Found: true, GrantId: grant.GrantID, State: grant.State,
				ProtectionLevel: grant.ProtectionLevel, ApprovedBy: grant.ApprovedBy,
				RequestedBy: grant.RequestedBy, Ticket: grant.Ticket,
				GrantedAt: tsOrNil(grant.GrantedAt), ExpiresAt: tsOrNil(grant.ExpiresAt),
				RevokedAt: tsOrNilPtr(grant.RevokedAt), ValidNow: valid,
				InvalidReason: reason, ScopeJson: scopeJSON,
			}
		}
	} else {
		view.BlockErrors = append(view.BlockErrors, mapBlockError("degradedGrant", err))
		view.UnavailableBlocks = append(view.UnavailableBlocks, "degradedGrant")
	}

	// 视图 6：隔离证据（接管演练统一落盘为 fence-evidence.json）。
	view.IsolationEvidence = s.readIsolationEvidence()

	// 视图 7：在途对账（未终态任务、结果未知命令、未知占用、在途交接与回传）。
	if recon, err := s.store.consoleReconciliation(ctx, s.siteID); err != nil {
		view.BlockErrors = append(view.BlockErrors, mapBlockError("reconciliation", err))
		view.UnavailableBlocks = append(view.UnavailableBlocks, "reconciliation")
	} else {
		view.Reconciliation = recon
	}
	// D-06：非运维主体按策略打码（读失败优先，已失败的子块不重复计入 redacted）。
	s.redactProductionState(view, sensitive)
	return view, nil
}

// redactProductionState 按 D-06 口径打码敏感字段并登记 redactedFields/redactedBlocks。
// 只处理读取成功的子块：读失败已进 blockErrors/unavailableBlocks，不重复登记。
func (s *Service) redactProductionState(view *rcsv1.ProductionStateView, sensitive bool) {
	if sensitive {
		return
	}
	if view.Mode != nil {
		view.Mode.UpdatedBy = ""
		view.RedactedFields = append(view.RedactedFields, redactedModeUpdatedBy)
	}
	if view.Epoch != nil {
		view.Epoch.TimelineId = 0
		view.RedactedFields = append(view.RedactedFields, redactedEpochTimelineID)
		// 代次明细读失败时 promotedBy/reason 归 blockErrors，不再计入 redacted。
		if !productionBlocked(view, "epochDetail") {
			view.Epoch.PromotedBy = ""
			view.Epoch.Reason = ""
			view.RedactedFields = append(view.RedactedFields,
				redactedEpochPromotedBy, redactedEpochReason)
		}
	}
	// 门禁敏感字段始终按 fail-closed 清零；但只有门禁实际下发且整块未被判读失败时
	// 才登记打码路径（契约 22-1 §9.1 读失败优先）：haEnabled=false 或任一门禁读失败时，
	// 前端应按“暂不可用”处理，不能显示成“无权限”灰锁。
	for _, gate := range view.Gates {
		gate.Approvers = nil
		gate.Scope = ""
		gate.Ticket = ""
		gate.Actor = ""
		gate.BootId = ""
	}
	if len(view.Gates) > 0 && !productionBlockErrored(view, "gates") {
		view.RedactedFields = append(view.RedactedFields,
			redactedGateApprovers, redactedGateScope, redactedGateTicket,
			redactedGateActor, redactedGateBootID)
	}
	if view.Lease != nil && view.Lease.Found {
		view.Lease.HolderNode = ""
		view.Lease.HolderInstance = ""
		view.Lease.GrantId = ""
		view.RedactedFields = append(view.RedactedFields,
			redactedLeaseHolderNode, redactedLeaseHolderInst, redactedLeaseGrantID)
	}
	if view.DegradedGrant != nil && view.DegradedGrant.Found {
		view.DegradedGrant.ScopeJson = ""
		view.DegradedGrant.ApprovedBy = nil
		view.DegradedGrant.Ticket = ""
		view.RedactedFields = append(view.RedactedFields,
			redactedGrantScopeJSON, redactedGrantApprovedBy, redactedGrantTicket)
	}
	// 隔离证据整块仅运维可见：直接不下发（不是读取失败）。
	if view.IsolationEvidence != nil {
		view.IsolationEvidence = nil
		view.RedactedBlocks = append(view.RedactedBlocks, redactedBlockIsolation)
	}
}

// productionBlocked 判断子块是否已因读失败进入 unavailableBlocks。
func productionBlocked(view *rcsv1.ProductionStateView, block string) bool {
	for _, name := range view.UnavailableBlocks {
		if name == block {
			return true
		}
	}
	return false
}

// productionBlockErrored 判断子块是否已因读失败进入 blockErrors。
// 门禁读失败只进 blockErrors（不写 unavailableBlocks），故单独用它判断读失败优先。
func productionBlockErrored(view *rcsv1.ProductionStateView, block string) bool {
	for _, item := range view.BlockErrors {
		if item.GetBlock() == block {
			return true
		}
	}
	return false
}

// readIsolationEvidence 读取 HA 门禁目录下的隔离证据文件；缺失不算错误。
// 隔离证据是 HA 专属视图：守卫存在但未启用 HA 时视为不适用，不下发路径与错误。
func (s *Service) readIsolationEvidence() *rcsv1.IsolationEvidenceView {
	out := &rcsv1.IsolationEvidenceView{ReadAt: tsOrNil(time.Now().UTC())}
	if !s.ha.Enabled() {
		return out
	}
	dir := strings.TrimSpace(s.ha.cfg.GateDir)
	if dir == "" {
		out.Error = "未配置 HA 门禁目录（RCS_HA_GATE_DIR）"
		return out
	}
	path := filepath.Join(dir, consoleIsolationFile)
	out.Path = path
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			out.Error = "读取隔离证据失败"
		}
		return out
	}
	out.Present = true
	if json.Valid(raw) {
		out.ContentJson = string(raw)
	} else {
		out.ContentJson = strconv.Quote(string(raw))
		out.Error = "隔离证据不是合法 JSON，已按字符串返回"
	}
	return out
}

// epochDetail 是当前代次的补充展示字段。
type epochDetail struct {
	PromotedAt time.Time
	PromotedBy string
	Reason     string
}

// currentEpochDetail 读取当前代次的晋升时间/执行人/原因（无记录返回 nil）。
func (s *Store) currentEpochDetail(ctx context.Context, siteID string) (*epochDetail, error) {
	var out epochDetail
	err := s.db.QueryRow(ctx,
		`SELECT promoted_at, COALESCE(promoted_by,''), COALESCE(reason,'')
		 FROM rcs_core.current_site_epoch WHERE site_id=$1`, siteID).
		Scan(&out.PromotedAt, &out.PromotedBy, &out.Reason)
	if err == store.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// tsOrNilPtr 把可空时间转为 protobuf 时间戳。
func tsOrNilPtr(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return tsOrNil(*t)
}
