package core

// 运营态势只读查询（D22，V1.1「运营只读版」）：任务列表/详情、车辆、设施、
// 资源账本、等待图、告警与生产控制面的 SQL 访问。
//
// 索引依据：任务列表按 (site_id, created_at DESC, task_id DESC) 与
// (site_id, state, created_at DESC, task_id DESC) 走键集分页；车辆筛选使用
// tasks.program->>'requestedVehicleId' 表达式索引与 vehicles(assigned_task_id)
// 部分索引。迁移见 0030_console_read_indexes.sql。
//
// 只读约束：本文件只有 SELECT，不含 INSERT/UPDATE/DELETE。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph"
	"rcs.local/runtime/internal/store"
)

// ---------- 键集游标（按对象 ID 升序的列表） ----------

// encodeKeyToken 编码以对象 ID 为键的游标（设备、资源、设施）。
func encodeKeyToken(id string) string {
	return hex.EncodeToString([]byte("k:" + id))
}

// decodeKeyToken 解码对象 ID 游标；空串表示首页。
func decodeKeyToken(token string) (string, error) {
	raw := strings.TrimSpace(token)
	if raw == "" {
		return "", nil
	}
	buf, err := hex.DecodeString(raw)
	if err != nil || !strings.HasPrefix(string(buf), "k:") {
		return "", status.Error(codes.InvalidArgument, "INVALID_REQUEST: pageToken 非法")
	}
	return strings.TrimPrefix(string(buf), "k:"), nil
}

// ---------- 任务列表 ----------

// consoleTaskJoins 是任务列表页的展示补齐（当前分配车辆/批次/最近步骤）。
// 只对"已分页的 ≤ pageSize+1 行"执行 LATERAL，避免对筛选全集逐行子查询。
const consoleTaskJoins = `
 LEFT JOIN LATERAL (
   SELECT v.vehicle_id, COALESCE(v.machine_type,'') AS machine_type
   FROM rcs_core.vehicles v
   WHERE v.site_id=t.site_id AND v.assigned_task_id=t.task_id
   ORDER BY v.vehicle_id LIMIT 1
 ) veh ON true
 LEFT JOIN LATERAL (
   SELECT bt.batch_id FROM rcs_core.batch_tasks bt WHERE bt.task_id=t.task_id LIMIT 1
 ) b ON true
 LEFT JOIN LATERAL (
   SELECT ci.step_key FROM rcs_core.command_intents ci
   WHERE ci.site_id=t.site_id AND ci.task_id=t.task_id
   ORDER BY ci.committed_at DESC, ci.intent_id DESC LIMIT 1
 ) st ON true`

// listConsoleTasks 分页查询任务：服务端筛选、总数与下一页游标。
func (s *Store) listConsoleTasks(ctx context.Context, siteID string,
	req *rcsv1.ListTasksRequest, query string, state int32, hasState bool) (*rcsv1.ListTasksReply, error) {
	pageSize := normalizePageSize(req.GetPageSize())
	page, err := decodePageToken(req.GetPageToken())
	if err != nil {
		return nil, err
	}
	args := []any{siteID}
	where := "t.site_id=$1"
	if hasState {
		args = append(args, state)
		where += " AND t.state=$" + itoa(len(args))
	}
	vehicleID := strings.TrimSpace(req.GetVehicleId())
	if vehicleID != "" {
		args = append(args, vehicleID)
		n := "$" + itoa(len(args))
		// 三个来源各自走独立索引后再 UNION 半连接，避免 OR + COALESCE + 逐行
		// LATERAL 让优化器退化成整表扫描：
		//   * 受理固化的请求车辆 → tasks(site_id, (program->>'requestedVehicleId'))
		//   * WMS 投影车辆     → tasks(site_id, wms_vehicle_id)
		//   * 当前分配车辆     → vehicles 按 vehicle_id 取 assigned_task_id
		where += " AND t.task_id IN (" +
			"SELECT t2.task_id FROM rcs_core.tasks t2 WHERE t2.site_id=$1" +
			" AND t2.program->>'requestedVehicleId'=" + n +
			" UNION SELECT t3.task_id FROM rcs_core.tasks t3 WHERE t3.site_id=$1" +
			" AND t3.wms_vehicle_id=" + n +
			" UNION SELECT v.assigned_task_id FROM rcs_core.vehicles v" +
			" WHERE v.site_id=$1 AND v.vehicle_id=" + n +
			" AND v.assigned_task_id IS NOT NULL)"
	}
	if sourceID := strings.TrimSpace(req.GetSourceId()); sourceID != "" {
		args = append(args, sourceID)
		where += " AND t.source_id=$" + itoa(len(args))
	}
	if query != "" {
		args = append(args, query)
		n := "$" + itoa(len(args))
		// 前缀约束（不再做任意位置包含）：任务号走主键范围扫描，外部任务号
		// 由站点+时间等前置条件下推后过滤，避免无界 strpos 全表扫描。
		where += " AND (starts_with(t.task_id, " + n + ") OR starts_with(t.external_task_id, " + n + "))"
	}
	if req.GetFrom() != nil {
		args = append(args, req.GetFrom().AsTime())
		where += " AND t.created_at >= $" + itoa(len(args))
	}
	if req.GetTo() != nil {
		args = append(args, req.GetTo().AsTime())
		where += " AND t.created_at <= $" + itoa(len(args))
	}
	// 总数：不再为车辆筛选补相关 LATERAL；车辆分支已改成表达式/半连接谓词，
	// 计数与分页共用同一 WHERE，避免每行一次子查询（Seq Scan 放大）。
	var total int64
	if err := s.db.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.tasks t WHERE `+where, args...).Scan(&total); err != nil {
		return nil, err
	}

	pageArgs := append([]any{}, args...)
	pageWhere := where
	if page != nil {
		pageArgs = append(pageArgs, page.At, page.ID)
		pageWhere += " AND (t.created_at, t.task_id) < ($" + itoa(len(pageArgs)-1) +
			", $" + itoa(len(pageArgs)) + ")"
	}
	pageArgs = append(pageArgs, pageSize+1)
	rows, err := s.db.Query(ctx,
		`SELECT t.task_id, t.external_task_id, t.source_id, COALESCE(b.batch_id,''),
		        t.state, t.task_version, t.priority_class,
		        COALESCE(veh.vehicle_id,''), COALESCE(veh.machine_type,''),
		        COALESCE(st.step_key,''), COALESCE(t.wms_state,''),
		        t.wms_station, t.wms_layer, t.wms_vehicle_id, t.wms_op_time,
		        t.created_at, t.updated_at, (t.archived_at IS NOT NULL)
		 FROM (
		   SELECT * FROM rcs_core.tasks t WHERE `+pageWhere+
			` ORDER BY t.created_at DESC, t.task_id DESC LIMIT $`+itoa(len(pageArgs))+`
		 ) t`+consoleTaskJoins+`
		 ORDER BY t.created_at DESC, t.task_id DESC`,
		pageArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reply := &rcsv1.ListTasksReply{Page: &rcsv1.ConsolePage{
		PageSize: uint32(pageSize), TotalCount: uint64(total)}}
	var lastAt time.Time
	var lastID string
	for rows.Next() {
		var item rcsv1.TaskListItem
		var state, priority int32
		var wmsState, externalID, sourceID, batchID, vehicleID, machineType, stepKey string
		var wmsStation, wmsVehicle *string
		var wmsLayer *int32
		var wmsOpTime *time.Time
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&item.TaskId, &externalID, &sourceID, &batchID,
			&state, &item.TaskVersion, &priority,
			&vehicleID, &machineType, &stepKey, &wmsState,
			&wmsStation, &wmsLayer, &wmsVehicle, &wmsOpTime,
			&createdAt, &updatedAt, &item.Archived); err != nil {
			return nil, err
		}
		if len(reply.Items) >= pageSize {
			reply.Page.NextPageToken = encodePageToken(lastAt, lastID)
			reply.Page.HasMore = true
			break
		}
		item.ExternalTaskId = externalID
		item.SourceId = sourceID
		item.BatchId = batchID
		item.State = taskStateName(state)
		item.PriorityClass = taskPriorityName(priority)
		item.VehicleId = vehicleID
		item.MachineType = machineType
		item.CurrentStepId = stepKey
		item.CreatedAt = timestamppb.New(createdAt)
		item.UpdatedAt = timestamppb.New(updatedAt)
		item.WmsStatus = wmsStatusView(wmsState, wmsStation, wmsLayer, wmsVehicle, wmsOpTime)
		reply.Items = append(reply.Items, &item)
		lastAt, lastID = createdAt, item.TaskId
	}
	return reply, rows.Err()
}

// wmsStatusView 由任务投影列组装 WMS 状态视图。
// rawState 保留数据库原串（不做大小写归一），state 无法识别时前端以 rawState 为准；
// 库中为空时不设置 rawState（JSON 中省略）。
func wmsStatusView(state string, station *string, layer *int32, vehicle *string,
	opTime *time.Time) *rcsv1.WmsTaskStatus {
	out := &rcsv1.WmsTaskStatus{State: rcsv1.WmsTaskStatus_State(wmsStateEnum(state))}
	if state != "" {
		raw := state
		out.RawState = &raw
	}
	if station != nil {
		out.ExternalStationCode = station
	}
	if layer != nil {
		v := uint32(*layer)
		out.Layer = &v
	}
	if vehicle != nil {
		out.VehicleId = vehicle
	}
	if opTime != nil {
		out.OperationAt = timestamppb.New(*opTime)
	}
	return out
}

// ---------- 任务详情 ----------

// consoleTaskSummary 读取任务概要行（含批次、车辆、最近步骤与未终态前驱）。
func (s *Store) consoleTaskSummary(ctx context.Context, siteID, taskID string) (*rcsv1.TaskDetailSummary, error) {
	var out rcsv1.TaskDetailSummary
	var state, priority int32
	var wmsStateText, externalID, sourceID, activationID, batchID, vehicleID, machineType, stepKey string
	var pendingControl, cancelScope, cancelEvidence, resumeDisp, lastIntentResult string
	var wmsStation, wmsVehicle *string
	var wmsLayer *int32
	var wmsOpTime *time.Time
	var createdAt, updatedAt time.Time
	var blocked []string
	err := s.db.QueryRow(ctx,
		`SELECT t.task_id, t.external_task_id, t.source_id, t.state, t.task_version, t.priority_class,
		        COALESCE(t.wms_state,''), t.wms_station, t.wms_layer, t.wms_vehicle_id, t.wms_op_time,
		        t.created_at, t.updated_at, COALESCE(t.activation_id,''), (t.archived_at IS NOT NULL),
		        COALESCE(b.batch_id,''), COALESCE(veh.vehicle_id,''), COALESCE(veh.machine_type,''),
		        COALESCE(st.step_key,''),
		        COALESCE(t.pending_control,''), COALESCE(t.cancel_scope,''),
		        COALESCE(t.cancel_stop_evidence,''), COALESCE(t.resume_disposition,''),
		        COALESCE(st.result_state,''),
		        ARRAY(SELECT d.predecessor_task_id FROM rcs_core.task_dependencies d
		              JOIN rcs_core.tasks p ON p.task_id=d.predecessor_task_id
		              WHERE d.task_id=t.task_id AND d.predecessor_type='task'
		                AND d.predecessor_task_id IS NOT NULL
		                AND p.state NOT IN `+consoleTerminalStatesSQL+`) AS blocked
		 FROM rcs_core.tasks t
		 LEFT JOIN LATERAL (
		   SELECT v.vehicle_id, COALESCE(v.machine_type,'') AS machine_type
		   FROM rcs_core.vehicles v
		   WHERE v.site_id=t.site_id AND v.assigned_task_id=t.task_id
		   ORDER BY v.vehicle_id LIMIT 1
		 ) veh ON true
		 LEFT JOIN LATERAL (
		   SELECT bt.batch_id FROM rcs_core.batch_tasks bt WHERE bt.task_id=t.task_id LIMIT 1
		 ) b ON true
		 LEFT JOIN LATERAL (
		   SELECT ci.step_key, ci.result_state FROM rcs_core.command_intents ci
		   WHERE ci.site_id=t.site_id AND ci.task_id=t.task_id
		   ORDER BY ci.committed_at DESC, ci.intent_id DESC LIMIT 1
		 ) st ON true
		 WHERE t.site_id=$1 AND t.task_id=$2`, siteID, taskID).
		Scan(&out.TaskId, &externalID, &sourceID, &state, &out.TaskVersion, &priority,
			&wmsStateText, &wmsStation, &wmsLayer, &wmsVehicle, &wmsOpTime,
			&createdAt, &updatedAt, &activationID, &out.Archived,
			&batchID, &vehicleID, &machineType, &stepKey,
			&pendingControl, &cancelScope, &cancelEvidence, &resumeDisp, &lastIntentResult,
			&blocked)
	if err != nil {
		return nil, err
	}
	out.ExternalTaskId = externalID
	out.SourceId = sourceID
	out.State = taskStateName(state)
	out.PriorityClass = taskPriorityName(priority)
	out.CreatedAt = timestamppb.New(createdAt)
	out.UpdatedAt = timestamppb.New(updatedAt)
	out.ActivationId = activationID
	out.BatchId = batchID
	out.VehicleId = vehicleID
	out.MachineType = machineType
	out.CurrentStepId = stepKey
	out.BlockedByTaskIds = blocked
	out.WmsStatus = wmsStatusView(wmsStateText, wmsStation, wmsLayer, wmsVehicle, wmsOpTime)
	// D23：说明“为什么停在这里”与建议下一步（CANCELING/PAUSED/UNKNOWN 必须可解释）。
	out.PendingControl = pendingControl
	out.ReasonCode, out.NextAction = controlReasonHints(taskStateName(state), pendingControl,
		cancelScope, cancelEvidence, resumeDisp, lastIntentResult)
	return &out, nil
}

// controlReasonHints 由任务状态与在途控制字段派生原因码与下一步动作说明。
//
// 只做解释，不改变任何判定：原因码是稳定字符串（前端灰字与验收断言共用），
// 下一步动作是可读建议（不构成指令，不允许据此绕过状态机）。
func controlReasonHints(state, pendingControl, cancelScope, cancelEvidence,
	resumeDisposition, lastIntentResult string) (string, string) {
	switch state {
	case "TASK_CANCELING":
		if cancelScope == "" {
			return "CANCEL_SCOPE_MISSING", "补齐取消范围后等待停稳证据"
		}
		if cancelEvidence == "" {
			return "CANCEL_AWAITING_STOP_EVIDENCE", "等待车辆停稳证据（合法停靠点）后自动收尾"
		}
		return "CANCEL_CARGO_PENDING_DROP", "载货取消待落货：处理待落货接管工单后收尾"
	case "TASK_PAUSED":
		if resumeDisposition == "REDISPATCH" {
			return "PAUSED_REDISPATCHED", "原段失效已回待调度，等待重新派车"
		}
		return "PAUSED", "恢复需通过六项校验；车辆绑定变化时走改派"
	case "TASK_RECONCILING":
		return "RESULT_UNKNOWN", "先对账确认现场结果，再决定取消/恢复/改派"
	}
	if pendingControl == "PAUSE_REQUESTED" {
		return "PAUSE_PENDING_BOUNDARY", "到段边界自动暂停；在途动作不中断"
	}
	if lastIntentResult == cmdUnknown {
		return "RESULT_UNKNOWN", "命令结果未知：等待对账，不做二次物理动作"
	}
	return "", ""
}

// consoleTaskVersions 由激活清单还原任务受理时的版本组合（清单损坏时部分返回）。
func (s *Store) consoleTaskVersions(ctx context.Context, siteID, taskID string) (*rcsv1.VersionSet, error) {
	var releaseID string
	var manifest []byte
	var policyRevision int64
	err := s.db.QueryRow(ctx,
		`SELECT COALESCE(a.release_id,''), a.manifest, t.policy_revision
		 FROM rcs_core.tasks t
		 LEFT JOIN rcs_core.activations a
		   ON a.site_id=t.site_id AND a.activation_id=t.activation_id
		 WHERE t.site_id=$1 AND t.task_id=$2`, siteID, taskID).
		Scan(&releaseID, &manifest, &policyRevision)
	if err != nil {
		return nil, err
	}
	out := &rcsv1.VersionSet{
		ReleaseId: releaseID, PolicyRevision: strconv.FormatInt(policyRevision, 10),
	}
	if len(manifest) == 0 {
		return out, nil
	}
	var release rcsv1.ReleaseManifest
	if err := protoUnmarshalJSON(manifest, &release); err != nil || release.GetVersions() == nil {
		return out, status.Error(codes.DataLoss, "激活清单不可解析，版本组合不完整")
	}
	out = release.GetVersions()
	if out.ReleaseId == "" {
		out.ReleaseId = releaseID
	}
	return out, nil
}

// consoleTaskSteps 读取命令意图步骤并按 step_key 关联交接。
func (s *Store) consoleTaskSteps(ctx context.Context, siteID, taskID string,
	handovers map[string]string) ([]*rcsv1.TaskStep, error) {
	rows, err := s.db.Query(ctx,
		`SELECT ci.step_key, ci.iteration, ci.action_type, ci.target_resource_id,
		        COALESCE(ci.state,''), COALESCE(ci.result_state,''), COALESCE(ci.command_id,''),
		        COALESCE(ci.device_id,''), COALESCE(ci.session_generation,0), ci.committed_at
		 FROM rcs_core.command_intents ci
		 WHERE ci.site_id=$1 AND ci.task_id=$2
		 ORDER BY ci.committed_at, ci.intent_id
		 LIMIT $3`, siteID, taskID, consoleDetailStepLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*rcsv1.TaskStep
	for rows.Next() {
		var step rcsv1.TaskStep
		var iteration int32
		var sessionGen int64
		var state, resultState string
		var committedAt time.Time
		if err := rows.Scan(&step.StepId, &iteration, &step.ActionType, &step.TargetResourceId,
			&state, &resultState, &step.CommandId, &step.DeviceId, &sessionGen, &committedAt); err != nil {
			return nil, err
		}
		step.Iteration = uint32(iteration)
		step.SessionGeneration = uint64(sessionGen)
		step.CommittedAt = timestamppb.New(committedAt)
		if resultState != "" {
			step.State = strings.ToUpper(resultState)
		} else {
			step.State = strings.ToUpper(state)
		}
		if handovers != nil {
			step.HandoverId = handovers[step.StepId]
		}
		out = append(out, &step)
	}
	return out, rows.Err()
}

// consoleTaskPayload 读取受理固化的任务程序并脱敏载具号与令牌引用。
func (s *Store) consoleTaskPayload(ctx context.Context, siteID, taskID string) (*rcsv1.TaskPayloadView, error) {
	var raw []byte
	var digest string
	if err := s.db.QueryRow(ctx,
		`SELECT program, request_digest FROM rcs_core.tasks
		 WHERE site_id=$1 AND task_id=$2`, siteID, taskID).Scan(&raw, &digest); err != nil {
		return nil, err
	}
	var program rcsv1.TaskProgram
	if err := protoUnmarshalJSON(raw, &program); err != nil {
		return nil, status.Error(codes.DataLoss, "任务程序不可解析")
	}
	out := &rcsv1.TaskPayloadView{
		RequestedVehicleId:  program.GetRequestedVehicleId(),
		RequiredMachineType: program.GetRequiredMachineType(),
		VehicleSelectorRef:  program.GetVehicleSelectorRef(),
		RequestDigest:       digest,
	}
	masked := map[string]bool{}
	for _, action := range program.GetActions() {
		item := &rcsv1.PlannedAction{
			Seq:                 uint32(len(out.PlannedActions) + 1),
			ActionType:          taskActionTypeName(int32(action.GetType())),
			ExternalStationCode: action.GetExternalStationCode(),
			Layer:               action.GetLayer(),
		}
		out.PlannedActions = append(out.PlannedActions, item)
	}
	for _, carrier := range program.GetCarrierNos() {
		out.CarrierNosMasked = append(out.CarrierNosMasked, maskCarrierNo(carrier))
		masked["carrierNos"] = true
	}
	for _, action := range program.GetActions() {
		if action.GetVehicleTokenRef() != "" {
			masked["vehicleTokenRef"] = true
		}
	}
	out.MaskedFields = sortedMaskedKeys(masked)
	return out, nil
}

// consoleTaskHandovers 读取任务交接明细（载具号按 Q11 脱敏）。
func (s *Store) consoleTaskHandovers(ctx context.Context, siteID, taskID string) (
	[]*rcsv1.HandoverEvidence, map[string]string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT h.handover_id, COALESCE(h.task_id,''), COALESCE(h.step_id,''), COALESCE(h.load_id,''),
		        COALESCE(h.from_point_id,''), COALESCE(h.to_point_id,''), h.outcome, h.occurred_at,
		        COALESCE(h.reason,''),
		        CASE WHEN h.outcome=1 THEN COALESCE(h.to_point_id,'') ELSE '' END,
		        COALESCE(t.program->'carrierNos','[]'::jsonb)
		 FROM rcs_core.handovers h
		 LEFT JOIN rcs_core.tasks t ON t.task_id=h.task_id
		 WHERE h.site_id=$1 AND h.task_id=$2
		 ORDER BY h.occurred_at DESC, h.handover_id DESC
		 LIMIT $3`, siteID, taskID, consoleDetailHandoverLimit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []*rcsv1.HandoverEvidence
	byStep := map[string]string{}
	for rows.Next() {
		var row handoverRow
		var carrierJSON []byte
		if err := rows.Scan(&row.HandoverID, &row.TaskID, &row.StepID, &row.LoadID,
			&row.FromPointID, &row.ToPointID, &row.Outcome, &row.OccurredAt, &row.Reason,
			&row.ConfirmedPoint, &carrierJSON); err != nil {
			return nil, nil, err
		}
		row.CarrierNos = decodeCarrierNos(carrierJSON)
		out = append(out, handoverEvidence(&row))
		if row.StepID != "" {
			if _, exists := byStep[row.StepID]; !exists {
				byStep[row.StepID] = row.HandoverID
			}
		}
	}
	return out, byStep, rows.Err()
}

// consoleTaskDetail 聚合任务详情：子块独立查询，单块失败只标注错误。
func (s *Store) consoleTaskDetail(ctx context.Context, siteID, taskID string,
	includePayload bool) (*rcsv1.TaskDetailView, error) {
	summary, err := s.consoleTaskSummary(ctx, siteID, taskID)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "TASK_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	view := &rcsv1.TaskDetailView{Summary: summary}

	if versions, err := s.consoleTaskVersions(ctx, siteID, taskID); err != nil {
		view.BlockErrors = append(view.BlockErrors, mapBlockError("versions", err))
		view.UnavailableBlocks = append(view.UnavailableBlocks, "versions")
	} else {
		view.Versions = versions
	}

	handovers, byStep, err := s.consoleTaskHandovers(ctx, siteID, taskID)
	if err != nil {
		view.BlockErrors = append(view.BlockErrors, mapBlockError("handovers", err))
		view.UnavailableBlocks = append(view.UnavailableBlocks, "handovers")
	} else {
		view.Handovers = handovers
	}

	if steps, err := s.consoleTaskSteps(ctx, siteID, taskID, byStep); err != nil {
		view.BlockErrors = append(view.BlockErrors, mapBlockError("steps", err))
		view.UnavailableBlocks = append(view.UnavailableBlocks, "steps")
	} else {
		view.Steps = steps
	}

	if !includePayload {
		// 调用方显式省略载荷：不记入 unavailableBlocks，避免与"读取失败"混淆。
		return view, nil
	}
	if payload, err := s.consoleTaskPayload(ctx, siteID, taskID); err != nil {
		view.BlockErrors = append(view.BlockErrors, mapBlockError("payload", err))
		view.UnavailableBlocks = append(view.UnavailableBlocks, "payload")
	} else {
		view.Payload = payload
	}
	return view, nil
}

// ---------- 车辆清单 ----------

// consoleDeviceFrom 是车辆清单的 FROM 片段（域/会话/快照左连接，缺行按未知处理）。
const consoleDeviceFrom = ` FROM rcs_core.vehicles v
 LEFT JOIN rcs_core.scheduling_domains d
   ON d.domain_id=v.current_domain_id AND d.site_id=v.site_id
 LEFT JOIN rcs_core.device_sessions s
   ON s.device_id=v.vehicle_id AND s.site_id=v.site_id
 LEFT JOIN rcs_core.device_states st
   ON st.device_id=v.vehicle_id AND st.site_id=v.site_id`

// listConsoleDevices 返回车辆清单与派发门禁只读投影。
func (s *Store) listConsoleDevices(ctx context.Context, siteID string,
	req *rcsv1.ListDevicesRequest, query string, dispatchable *bool) (*rcsv1.ListDevicesReply, error) {
	pageSize := normalizePageSize(req.GetPageSize())
	cursor, err := decodeKeyToken(req.GetPageToken())
	if err != nil {
		return nil, err
	}
	siteMode := ""
	modeOK := true
	var modeErr error
	if state, err := s.GetProductionState(ctx, siteID); err != nil {
		// 生产模式读失败不能当作"无限制"：按不可用处理，防止前端看到
		// dispatchable=true 的假正常态（进 blockErrors，由调用方渲染）。
		modeOK = false
		modeErr = err
	} else if state.Exists {
		siteMode = state.Mode
		modeOK = siteMode == "" || siteMode == "ACTIVE_SYNC" || siteMode == "ACTIVE_DEGRADED"
	}
	staleAfter := consoleDeviceStaleAfter
	args := []any{siteID}
	where := "v.site_id=$1"
	if domainID := strings.TrimSpace(req.GetDomainId()); domainID != "" {
		args = append(args, domainID)
		where += " AND v.current_domain_id=$" + itoa(len(args))
	}
	if query != "" {
		args = append(args, query)
		where += " AND starts_with(v.vehicle_id, $" + itoa(len(args)) + ")"
	}
	// 派发门禁投影与 CheckCommandPermit 的只读前置条件保持一致（不构成发令授权）。
	args = append(args, dispatchable, int64(staleAfter/time.Second), modeOK)
	gateArg := itoa(len(args) - 2)
	staleArg := itoa(len(args) - 1)
	modeArg := itoa(len(args))
	where += " AND ($" + gateArg + "::bool IS NULL OR ($" + gateArg + "::bool) = (" +
		"$" + modeArg + "::bool" +
		" AND s.device_id IS NOT NULL AND COALESCE(s.frozen,false)=false" +
		" AND st.snapshot IS NOT NULL" +
		" AND COALESCE(st.snapshot->>'mode','') NOT IN ('MANUAL','FAULTED','OFFLINE')" +
		" AND st.updated_at > now() - make_interval(secs => $" + staleArg + "::double precision)" +
		" AND COALESCE(d.state,'') <> 'frozen'))"

	var total int64
	if err := s.db.QueryRow(ctx, `SELECT count(*)`+consoleDeviceFrom+` WHERE `+where, args...).
		Scan(&total); err != nil {
		return nil, err
	}

	pageArgs := append([]any{}, args...)
	pageWhere := where
	if cursor != "" {
		pageArgs = append(pageArgs, cursor)
		pageWhere += " AND v.vehicle_id > $" + itoa(len(pageArgs))
	}
	pageArgs = append(pageArgs, pageSize+1)
	rows, err := s.db.Query(ctx,
		`SELECT v.vehicle_id, COALESCE(v.machine_type,''), v.current_domain_id,
		        COALESCE(d.state,''), v.ownership_version, v.device_control_version,
		        COALESCE(v.assigned_task_id,''), v.updated_at,
		        s.session_generation, s.frozen, COALESCE(s.frozen_reason,''), s.frozen_at,
		        st.snapshot, st.updated_at`+consoleDeviceFrom+` WHERE `+pageWhere+
			` ORDER BY v.vehicle_id LIMIT $`+itoa(len(pageArgs)), pageArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reply := &rcsv1.ListDevicesReply{
		Page:     &rcsv1.ConsolePage{PageSize: uint32(pageSize), TotalCount: uint64(total)},
		SiteMode: siteMode, StaleAfterMs: staleAfter.Milliseconds(),
	}
	now := time.Now().UTC()
	var lastID string
	for rows.Next() {
		if len(reply.Items) >= pageSize {
			reply.Page.NextPageToken = encodeKeyToken(lastID)
			reply.Page.HasMore = true
			break
		}
		var item rcsv1.DeviceView
		var domainState, frozenReason, assignedTask string
		var sessionGen *int64
		var frozen *bool
		var frozenAt *time.Time
		var snapshot []byte
		var snapshotAt *time.Time
		var updatedAt time.Time
		if err := rows.Scan(&item.DeviceId, &item.MachineType, &item.DomainId, &domainState,
			&item.OwnershipVersion, &item.DeviceControlVersion, &assignedTask, &updatedAt,
			&sessionGen, &frozen, &frozenReason, &frozenAt, &snapshot, &snapshotAt); err != nil {
			return nil, err
		}
		item.DomainState = domainState
		item.AssignedTaskId = assignedTask
		item.UpdatedAt = timestamppb.New(updatedAt)
		if sessionGen != nil {
			item.SessionGeneration = uint64(*sessionGen)
		}
		if frozen != nil {
			item.SessionFrozen = *frozen
		}
		item.SessionFrozenReason = frozenReason
		item.SessionFrozenAt = tsOrNilPtr(frozenAt)
		item.SnapshotAgeMs = -1
		stale := false
		if snapshotAt != nil {
			age := now.Sub(snapshotAt.UTC())
			item.SnapshotAgeMs = age.Milliseconds()
			stale = age > staleAfter
		}
		item.Stale = stale
		item.Online = sessionGen != nil && snapshotAt != nil && !stale
		if len(snapshot) > 0 {
			var snap rcsv1.DeviceSnapshot
			if err := protoUnmarshalJSON(snapshot, &snap); err != nil {
				item.SnapshotError = "设备快照不可解析"
			} else {
				item.Mode = snap.GetMode().String()
				item.Pose = snap.GetPose()
				item.SocPercent = snap.SocPercent
				item.Load = snap.GetLoad()
				item.Faults = snap.GetFaults()
				item.SnapshotSeq = snap.GetSnapshotSeq()
				if snap.GetObservedAt() != nil {
					item.ObservedAt = snap.GetObservedAt()
				}
			}
		}
		item.Gate = deviceGate(&item, sessionGen != nil, domainState, siteMode, modeOK,
			snapshotAt != nil, stale)
		reply.Items = append(reply.Items, &item)
		lastID = item.DeviceId
	}
	if modeErr != nil {
		reply.BlockErrors = append(reply.BlockErrors,
			mapBlockError("siteMode", status.Error(codes.Unavailable,
				"SITE_MODE_UNAVAILABLE: 生产模式不可读，派发门禁按不可用处理")))
	}
	return reply, rows.Err()
}

// deviceGate 组装派发门禁只读投影（与发令许可的前置条件同源，不构成授权）。
// modeOK=false 表示生产模式读取失败或站点不处于可派发模式。
func deviceGate(item *rcsv1.DeviceView, hasSession bool, domainState, siteMode string,
	modeOK, hasSnapshot, stale bool) *rcsv1.DispatchGate {
	gate := &rcsv1.DispatchGate{CheckedAt: timestamppb.New(time.Now().UTC()), SiteMode: siteMode}
	reasons := map[string]bool{}
	if siteMode != "" && siteMode != "ACTIVE_SYNC" && siteMode != "ACTIVE_DEGRADED" {
		reasons["SITE_NOT_ACTIVE"] = true
	} else if !modeOK {
		// 生产模式读取失败：不当作"无限制"，按不可用阻断并进 blockErrors。
		reasons["SITE_MODE_UNAVAILABLE"] = true
	}
	if domainState == "frozen" {
		reasons["DOMAIN_FROZEN"] = true
	}
	if !hasSession {
		reasons["NO_SESSION"] = true
	}
	if item.SessionFrozen {
		reasons["DEVICE_FROZEN"] = true
	}
	if !hasSnapshot {
		reasons["NO_SNAPSHOT"] = true
	} else if item.SnapshotError != "" {
		// 快照存在但不可解析：按无可用状态处理，避免误判可派发。
		reasons["SNAPSHOT_INVALID"] = true
	} else {
		switch item.Mode {
		case "MANUAL":
			reasons["MANUAL_TAKEOVER"] = true
		case "FAULTED":
			reasons["DEVICE_FAULTED"] = true
		case "OFFLINE":
			reasons["DEVICE_OFFLINE"] = true
		}
		if stale {
			reasons["SNAPSHOT_STALE"] = true
		}
	}
	for reason := range reasons {
		gate.BlockReasons = append(gate.BlockReasons, reason)
	}
	sortStrings(gate.BlockReasons)
	gate.Dispatchable = len(gate.BlockReasons) == 0
	return gate
}

// sortStrings 对字符串切片原地排序（响应稳定）。
func sortStrings(list []string) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j] < list[j-1]; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}

// ---------- 设施清单 ----------

// consoleFacilityCTE 是设施清单的推导范围：充电桩资源、有实际占用的资源、
// 近 24h 有设施动作意图的资源。现有模型没有设施主数据表（D-04 未决），
// 因此清单是"可观测设施"而非权威主数据。
const consoleFacilityCTE = ` WITH facility_resources AS (
   SELECT resource_id AS rid FROM rcs_core.chargers WHERE site_id=$1
   UNION
   SELECT physical_resource_id FROM rcs_core.device_occupancy WHERE site_id=$1
   UNION
   SELECT target_resource_id FROM rcs_core.command_intents
    WHERE site_id=$1 AND committed_at > now() - interval '24 hours'
      AND (action_type LIKE 'gate.%' OR action_type LIKE 'lift.%'
           OR action_type LIKE 'elevator.%' OR action_type LIKE 'cargoLift.%'
           OR action_type LIKE 'conveyor.%' OR action_type LIKE 'charger.%')
 )
 SELECT q.* FROM (
   SELECT ra.physical_resource_id, ra.state, ra.authorization_version, ra.capacity_unit,
          COALESCE(ra.owner_domain_id,'') AS owner_domain_id,
          COALESCE(ra.conflict_group_id,'') AS conflict_group_id,
          COALESCE(o.occupancy,'') AS occupancy,
          COALESCE(o.device_id,'') AS occupancy_device_id,
          COALESCE(o.sensor_or_source_id,'') AS occupancy_sensor_id,
          o.observed_at,
          COALESCE(ch.charger_id,'') AS charger_id,
          COALESCE(ch.machine_types,'{}'::text[]) AS machine_types,
          COALESCE(ch.power_quota_id,'') AS power_quota_id,
          COALESCE(la.action_type,'') AS last_action_type,
          COALESCE(h.hold_state,'') AS hold_state,
          COALESCE(h.vehicle_id,'') AS hold_vehicle_id,
          COALESCE(h.cargo_transfer_id,'') AS hold_cargo_transfer_id
   FROM facility_resources f
   JOIN rcs_core.resource_authorizations ra
     ON ra.site_id=$1 AND ra.physical_resource_id=f.rid
   LEFT JOIN rcs_core.device_occupancy o
     ON o.site_id=ra.site_id AND o.physical_resource_id=ra.physical_resource_id
   LEFT JOIN rcs_core.chargers ch
     ON ch.site_id=ra.site_id AND ch.resource_id=ra.physical_resource_id
   LEFT JOIN LATERAL (
     SELECT ci.action_type FROM rcs_core.command_intents ci
     WHERE ci.site_id=ra.site_id AND ci.target_resource_id=ra.physical_resource_id
       AND (ci.action_type LIKE 'gate.%' OR ci.action_type LIKE 'lift.%'
            OR ci.action_type LIKE 'elevator.%' OR ci.action_type LIKE 'cargoLift.%'
            OR ci.action_type LIKE 'conveyor.%' OR ci.action_type LIKE 'charger.%')
     ORDER BY ci.committed_at DESC LIMIT 1
   ) la ON true
   LEFT JOIN LATERAL (
     SELECT rr.hold_state, COALESCE(rr.vehicle_id,'') AS vehicle_id,
            COALESCE(rr.cargo_transfer_id,'') AS cargo_transfer_id
     FROM rcs_core.resource_reservations rr
     WHERE rr.site_id=ra.site_id AND rr.physical_resource_id=ra.physical_resource_id
       AND rr.released_at IS NULL
       AND (rr.state IN ('ENTER_GRANTED','OCCUPIED','UNKNOWN')
            OR (rr.state='RESERVED' AND rr.window_end > now()))
     ORDER BY (rr.hold_state='CARGO_HELD') DESC,
              (COALESCE(rr.vehicle_id,'')='') DESC, rr.window_start DESC
     LIMIT 1
   ) h ON true
 ) q`

// facilityKindOf 按 periph canonicalKind 口径把设施动作前缀映射为运营台 kind：
// 充电桩主数据优先；未知前缀一律回落 RESOURCE，不猜测类别。只读推导，无写路径。
func facilityKindOf(chargerID, actionType string) string {
	if chargerID != "" {
		return "CHARGER"
	}
	if kind, ok := periph.FacilityKindFromAction(actionType); ok {
		return kind
	}
	return "RESOURCE"
}

// facilityActionPrefixPredicate 按 periph 的设施动作前缀口径生成只读筛选谓词；
// 前缀全部来自代码常量，不含用户输入，可直接拼接进 SQL。
func facilityActionPrefixPredicate(kind string) string {
	prefixes, ok := periph.FacilityKindPrefixes(kind)
	if !ok {
		return "false"
	}
	parts := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		parts = append(parts, "q.last_action_type LIKE '"+prefix+".%'")
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

// facilityClassifiedKinds 是可归类的设施 kind 全集（与 facilityKindOf 的输出一致，
// 不含 RESOURCE/UNKNOWN 这两个非类别取值）。
var facilityClassifiedKinds = []string{"GATE", "ELEVATOR", "CARGO_LIFT", "CONVEYOR", "CHARGER"}

// facilityUnclassifiedPredicate 生成「未归类资源」的只读谓词：不属于任何已知设施
// 动作前缀（门/电梯/提升机/输送线/充电桩）。前缀仍取自 periph.FacilityKindPrefixes，
// 与 facilityKindOf 的 RESOURCE 回落口径同源，避免筛选与展示不一致。
func facilityUnclassifiedPredicate() string {
	parts := make([]string, 0, len(facilityClassifiedKinds))
	for _, kind := range facilityClassifiedKinds {
		predicate := facilityActionPrefixPredicate(kind)
		if predicate == "false" {
			continue
		}
		parts = append(parts, predicate)
	}
	if len(parts) == 0 {
		return "true"
	}
	return "NOT (" + strings.Join(parts, " OR ") + ")"
}

// listConsoleFacilities 返回设施清单与未决动作。
func (s *Store) listConsoleFacilities(ctx context.Context, siteID string,
	req *rcsv1.ListFacilitiesRequest, query, kind string) (*rcsv1.ListFacilitiesReply, error) {
	pageSize := normalizePageSize(req.GetPageSize())
	cursor, err := decodeKeyToken(req.GetPageToken())
	if err != nil {
		return nil, err
	}
	args := []any{siteID}
	where := " WHERE 1=1"
	if v := strings.ToUpper(strings.TrimSpace(req.GetState())); v != "" {
		args = append(args, v)
		where += " AND upper(q.state)=$" + itoa(len(args))
	}
	if v := strings.TrimSpace(req.GetDomainId()); v != "" {
		args = append(args, v)
		where += " AND q.owner_domain_id=$" + itoa(len(args))
	}
	if query != "" {
		args = append(args, query)
		where += " AND starts_with(q.physical_resource_id, $" + itoa(len(args)) + ")"
	}
	if kind != "" {
		// kind 输出由 facilityKindOf 按 periph canonicalKind 口径推导；筛选下推到
		// 动作前缀（同一口径），避免 SQL 与 Go 各写一份类别映射。
		switch kind {
		case "UNKNOWN":
			// 推导结果不会出现 UNKNOWN（未知前缀一律回落 RESOURCE）。
			where += " AND false"
		case "RESOURCE":
			// 未归类资源：无充电桩主数据，且动作前缀不属于任何已知设施类别
			// （门/电梯/提升机/输送线/充电桩），与 facilityKindOf 回落 RESOURCE 同口径。
			where += " AND q.charger_id='' AND " + facilityUnclassifiedPredicate()
		case "CHARGER":
			// 充电桩主数据优先；无主数据但动作前缀为 charger. 也归充电桩。
			where += " AND (q.charger_id <> '' OR q.last_action_type LIKE 'charger.%')"
		default:
			where += " AND q.charger_id='' AND " + facilityActionPrefixPredicate(kind)
		}
	}

	var total int64
	countSQL := strings.Replace(consoleFacilityCTE, " SELECT q.* FROM (", " SELECT count(*) FROM (", 1)
	if err := s.db.QueryRow(ctx, countSQL+where, args...).Scan(&total); err != nil {
		return nil, err
	}

	pageArgs := append([]any{}, args...)
	pageWhere := where
	if cursor != "" {
		pageArgs = append(pageArgs, cursor)
		pageWhere += " AND q.physical_resource_id > $" + itoa(len(pageArgs))
	}
	pageArgs = append(pageArgs, pageSize+1)
	rows, err := s.db.Query(ctx, consoleFacilityCTE+pageWhere+
		` ORDER BY q.physical_resource_id LIMIT $`+itoa(len(pageArgs)), pageArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reply := &rcsv1.ListFacilitiesReply{
		Page:           &rcsv1.ConsolePage{PageSize: uint32(pageSize), TotalCount: uint64(total)},
		InventoryBasis: "resource_authorizations ∩ (chargers ∪ device_occupancy ∪ 近24h设施命令)",
		Gaps:           []string{"FACILITY_MASTER_MISSING", "FACILITY_KIND_DERIVED"},
	}
	var ids []string
	var lastID string
	for rows.Next() {
		if len(reply.Items) >= pageSize {
			reply.Page.NextPageToken = encodeKeyToken(lastID)
			reply.Page.HasMore = true
			break
		}
		var item rcsv1.FacilityView
		var authState, domainID, conflictGroup, occupancy, occupancyDevice, occupancySensor, chargerID, powerQuota string
		var lastActionType, holdState, holdVehicleID, holdCargoTransferID string
		var capacity int64
		var observedAt *time.Time
		var machineTypes []string
		if err := rows.Scan(&item.FacilityId, &authState, &item.AuthorizationVersion,
			&capacity, &domainID, &conflictGroup, &occupancy, &occupancyDevice,
			&occupancySensor, &observedAt, &chargerID, &machineTypes, &powerQuota,
			&lastActionType, &holdState, &holdVehicleID, &holdCargoTransferID); err != nil {
			return nil, err
		}
		item.ResourceId = item.FacilityId
		item.Kind = facilityKindOf(chargerID, lastActionType)
		item.AuthState = authState
		item.Capacity = uint64(capacity)
		item.DomainId = domainID
		item.Occupancy = occupancy
		item.OccupancyDeviceId = occupancyDevice
		item.OccupancySensorId = occupancySensor
		item.ObservedAt = tsOrNilPtr(observedAt)
		item.MachineTypes = machineTypes
		item.PowerQuotaId = powerQuota
		item.HoldState = holdState
		item.HoldVehicleId = holdVehicleID
		item.HoldCargoTransferId = holdCargoTransferID
		item.Frozen = facilityFrozen(authState, occupancy)
		reply.Items = append(reply.Items, &item)
		ids = append(ids, item.FacilityId)
		lastID = item.FacilityId
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		pending, err := s.consoleFacilityPending(ctx, siteID, ids)
		if err != nil {
			return nil, err
		}
		for _, item := range reply.Items {
			item.PendingActions = pending[item.FacilityId]
		}
	}
	return reply, nil
}

// facilityFrozen 判断设施是否处于冻结/保护/未知状态。
func facilityFrozen(state, occupancy string) bool {
	switch strings.ToLower(state) {
	case "frozen", "protected", "unknown":
		return true
	}
	return occupancy == "unknown"
}

// consoleFacilityPending 按资源批量读取未决设施动作（结果未知或未终态）。
func (s *Store) consoleFacilityPending(ctx context.Context, siteID string,
	ids []string) (map[string][]*rcsv1.FacilityPendingAction, error) {
	rows, err := s.db.Query(ctx,
		`SELECT target_resource_id, COALESCE(command_id,''), task_id, action_type,
		        COALESCE(state,''), COALESCE(result_state,''), committed_at,
		        COALESCE(device_id,''), COALESCE(session_generation,0)
		 FROM rcs_core.command_intents
		 WHERE site_id=$1 AND target_resource_id = ANY($2)
		   AND committed_at > now() - interval '24 hours'
		   AND (action_type LIKE 'gate.%' OR action_type LIKE 'lift.%'
		        OR action_type LIKE 'elevator.%' OR action_type LIKE 'cargoLift.%'
		        OR action_type LIKE 'conveyor.%' OR action_type LIKE 'charger.%')
		   AND (result_state IS NULL OR result_state IN ('committed','attempted','unknown'))
		 ORDER BY committed_at LIMIT 500`, siteID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]*rcsv1.FacilityPendingAction{}
	for rows.Next() {
		var resourceID string
		var action rcsv1.FacilityPendingAction
		var sessionGen int64
		var committedAt time.Time
		if err := rows.Scan(&resourceID, &action.CommandId, &action.TaskId, &action.ActionType,
			&action.State, &action.ResultState, &committedAt, &action.DeviceId, &sessionGen); err != nil {
			return nil, err
		}
		action.SessionGeneration = uint64(sessionGen)
		action.CommittedAt = timestamppb.New(committedAt)
		out[resourceID] = append(out[resourceID], &action)
	}
	return out, rows.Err()
}

// ---------- 资源账本 ----------

// consoleResourceLedger 返回资源授权账本：授权五态、占用、有效预约与冻结标记。
func (s *Store) consoleResourceLedger(ctx context.Context, siteID string,
	req *rcsv1.GetResourceLedgerRequest, query string) (*rcsv1.ResourceLedgerView, error) {
	pageSize := normalizePageSize(req.GetPageSize())
	cursor, err := decodeKeyToken(req.GetPageToken())
	if err != nil {
		return nil, err
	}
	args := []any{siteID}
	where := "ra.site_id=$1"
	if v := strings.ToUpper(strings.TrimSpace(req.GetState())); v != "" {
		args = append(args, v)
		where += " AND ra.state=$" + itoa(len(args))
	}
	if v := strings.TrimSpace(req.GetDomainId()); v != "" {
		args = append(args, v)
		where += " AND ra.owner_domain_id=$" + itoa(len(args))
	}
	if query != "" {
		args = append(args, query)
		where += " AND starts_with(ra.physical_resource_id, $" + itoa(len(args)) + ")"
	}
	if req.GetOnlyFrozen() {
		where += " AND (ra.state IN ('frozen','protected','unknown') OR o.occupancy='unknown')"
	}
	from := ` FROM rcs_core.resource_authorizations ra
	 LEFT JOIN rcs_core.device_occupancy o
	   ON o.site_id=ra.site_id AND o.physical_resource_id=ra.physical_resource_id`
	var total int64
	if err := s.db.QueryRow(ctx, `SELECT count(*)`+from+` WHERE `+where, args...).Scan(&total); err != nil {
		return nil, err
	}
	pageArgs := append([]any{}, args...)
	pageWhere := where
	if cursor != "" {
		pageArgs = append(pageArgs, cursor)
		pageWhere += " AND ra.physical_resource_id > $" + itoa(len(pageArgs))
	}
	pageArgs = append(pageArgs, pageSize+1)
	rows, err := s.db.Query(ctx,
		`SELECT ra.physical_resource_id, ra.state, ra.authorization_version, ra.capacity_unit,
		        COALESCE(ra.owner_domain_id,''), COALESCE(ra.conflict_group_id,''),
		        COALESCE(ra.reserved_by,''), ra.updated_at,
		        COALESCE(o.occupancy,''), COALESCE(o.device_id,''),
		        COALESCE(o.sensor_or_source_id,''), o.observed_at`+from+` WHERE `+pageWhere+
			` ORDER BY ra.physical_resource_id LIMIT $`+itoa(len(pageArgs)), pageArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reply := &rcsv1.ResourceLedgerView{Page: &rcsv1.ConsolePage{
		PageSize: uint32(pageSize), TotalCount: uint64(total)}}
	var ids []string
	var lastID string
	for rows.Next() {
		if len(reply.Items) >= pageSize {
			reply.Page.NextPageToken = encodeKeyToken(lastID)
			reply.Page.HasMore = true
			break
		}
		var item rcsv1.ResourceLedgerItem
		var capacity int64
		var updatedAt time.Time
		var observedAt *time.Time
		var occupancy string
		if err := rows.Scan(&item.ResourceId, &item.State, &item.AuthorizationVersion,
			&capacity, &item.DomainId, &item.ConflictGroupId, &item.ReservedBy, &updatedAt,
			&occupancy, &item.OccupancyDeviceId, &item.OccupancySensorId, &observedAt); err != nil {
			return nil, err
		}
		item.Capacity = uint64(capacity)
		item.Occupancy = occupancy
		item.OccupancyObservedAt = tsOrNilPtr(observedAt)
		item.UpdatedAt = timestamppb.New(updatedAt)
		item.Frozen = facilityFrozen(item.State, occupancy)
		if item.Frozen {
			reply.FrozenCount++
		}
		if occupancy == "unknown" || item.State == "unknown" {
			reply.UnknownCount++
		}
		reply.Items = append(reply.Items, &item)
		ids = append(ids, item.ResourceId)
		lastID = item.ResourceId
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		reservations, err := s.consoleActiveReservations(ctx, siteID, ids)
		if err != nil {
			return nil, err
		}
		waiting, err := s.consoleWaitingCounts(ctx, siteID, ids)
		if err != nil {
			return nil, err
		}
		for _, item := range reply.Items {
			item.Reservations = reservations[item.ResourceId]
			item.WaitingTaskCount = waiting[item.ResourceId]
		}
	}
	return reply, nil
}

// consoleActiveReservations 批量读取未释放且未过期的资源预约。
func (s *Store) consoleActiveReservations(ctx context.Context, siteID string,
	ids []string) (map[string][]*rcsv1.ResourceReservationView, error) {
	rows, err := s.db.Query(ctx,
		`SELECT physical_resource_id, reservation_id, state, COALESCE(task_id,''),
		        COALESCE(vehicle_id,''), COALESCE(handoff_id,''), capacity_unit,
		        window_start, window_end, released_at, COALESCE(wait_point_id,''),
		        authorization_version
		 FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND physical_resource_id = ANY($2)
		   AND released_at IS NULL AND window_end >= now() - interval '5 minutes'
		 ORDER BY physical_resource_id, window_start`, siteID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]*rcsv1.ResourceReservationView{}
	for rows.Next() {
		var resourceID string
		var item rcsv1.ResourceReservationView
		var capacity int32
		var start, end time.Time
		var releasedAt *time.Time
		if err := rows.Scan(&resourceID, &item.ReservationId, &item.State, &item.TaskId,
			&item.VehicleId, &item.HandoffId, &capacity, &start, &end, &releasedAt,
			&item.WaitPointId, &item.AuthorizationVersion); err != nil {
			return nil, err
		}
		item.CapacityUnit = uint32(capacity)
		item.WindowStart = timestamppb.New(start)
		item.WindowEnd = timestamppb.New(end)
		item.ReleasedAt = tsOrNilPtr(releasedAt)
		out[resourceID] = append(out[resourceID], &item)
	}
	return out, rows.Err()
}

// consoleWaitingCounts 批量统计资源上的等待者数量。
func (s *Store) consoleWaitingCounts(ctx context.Context, siteID string,
	ids []string) (map[string]uint32, error) {
	rows, err := s.db.Query(ctx,
		`SELECT resource_id, count(DISTINCT COALESCE(waiter_task_id, waiter_vehicle_id))
		 FROM rcs_core.wait_edges WHERE site_id=$1 AND resource_id = ANY($2)
		 GROUP BY resource_id`, siteID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]uint32{}
	for rows.Next() {
		var resourceID string
		var count int64
		if err := rows.Scan(&resourceID, &count); err != nil {
			return nil, err
		}
		out[resourceID] = uint32(count)
	}
	return out, rows.Err()
}

// ---------- 等待图 ----------

// consoleWaitingGraph 返回等待图只读快照与 2 环风险边。
func (s *Store) consoleWaitingGraph(ctx context.Context, siteID string,
	req *rcsv1.GetWaitingGraphRequest) (*rcsv1.WaitingGraphView, error) {
	pageSize := normalizePageSize(req.GetPageSize())
	page, err := decodePageToken(req.GetPageToken())
	if err != nil {
		return nil, err
	}
	args := []any{siteID}
	where := "e.site_id=$1"
	if v := strings.TrimSpace(req.GetDomainId()); v != "" {
		args = append(args, v)
		where += " AND e.domain_id=$" + itoa(len(args))
	}
	if v := strings.TrimSpace(req.GetResourceId()); v != "" {
		args = append(args, v)
		where += " AND e.resource_id=$" + itoa(len(args))
	}
	reply := &rcsv1.WaitingGraphView{Page: &rcsv1.ConsolePage{PageSize: uint32(pageSize)}}
	if err := s.db.QueryRow(ctx,
		`SELECT count(*),
		        count(DISTINCT COALESCE(e.waiter_task_id, e.waiter_vehicle_id)),
		        count(DISTINCT COALESCE(e.blocker_task_id, e.blocker_vehicle_id))
		 FROM rcs_core.wait_edges e WHERE `+where, args...).
		Scan(&reply.Page.TotalCount, &reply.DistinctWaiters, &reply.DistinctBlockers); err != nil {
		return nil, err
	}
	pageArgs := append([]any{}, args...)
	pageWhere := where
	if page != nil {
		pageArgs = append(pageArgs, page.At, page.ID)
		pageWhere += " AND (e.created_at, e.edge_id) < ($" + itoa(len(pageArgs)-1) +
			", $" + itoa(len(pageArgs)) + ")"
	}
	pageArgs = append(pageArgs, pageSize+1)
	rows, err := s.db.Query(ctx,
		`SELECT e.edge_id, e.domain_id, COALESCE(e.waiter_task_id,''),
		        COALESCE(e.waiter_vehicle_id,''), e.resource_id,
		        COALESCE(e.blocker_task_id,''), COALESCE(e.blocker_vehicle_id,''),
		        COALESCE(e.reason,''), e.created_at,
		        COALESCE(e.waiter_kind,'TASK'), COALESCE(e.blocker_kind,'TASK'),
		        COALESCE(e.blocker_ref_id,''),
		        EXISTS (SELECT 1 FROM rcs_core.wait_edges r
		                WHERE r.site_id=e.site_id AND r.waiter_task_id=e.blocker_task_id
		                  AND r.blocker_task_id=e.waiter_task_id
		                  AND e.blocker_task_id IS NOT NULL) AS cycle_risk
		 FROM rcs_core.wait_edges e WHERE `+pageWhere+
			` ORDER BY e.created_at DESC, e.edge_id DESC LIMIT $`+itoa(len(pageArgs)), pageArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var lastAt time.Time
	var lastID string
	for rows.Next() {
		if len(reply.Edges) >= pageSize {
			reply.Page.NextPageToken = encodePageToken(lastAt, lastID)
			reply.Page.HasMore = true
			break
		}
		var edge rcsv1.WaitEdgeView
		var cycleRisk bool
		var createdAt time.Time
		if err := rows.Scan(&edge.EdgeId, &edge.DomainId, &edge.WaiterTaskId,
			&edge.WaiterVehicleId, &edge.ResourceId, &edge.BlockerTaskId,
			&edge.BlockerVehicleId, &edge.Reason, &createdAt,
			&edge.WaiterKind, &edge.BlockerKind, &edge.BlockerRefId, &cycleRisk); err != nil {
			return nil, err
		}
		edge.CreatedAt = timestamppb.New(createdAt)
		reply.Edges = append(reply.Edges, &edge)
		if cycleRisk {
			reply.CycleRiskEdgeIds = append(reply.CycleRiskEdgeIds, edge.EdgeId)
		}
		lastAt, lastID = createdAt, edge.EdgeId
	}
	reply.Note = "仅标记双向等待（2 环）；更长环由调度器闭环检测处理，不由本接口推断"
	return reply, rows.Err()
}

// ---------- 告警（只读派生） ----------

// consoleAlarmGaps 是告警只读视图的数据缺口（不编造责任人/确认人）。
var consoleAlarmGaps = []string{
	"ALARM_ENTITY_MISSING",         // 无告警实体表：无历史、无确认、无恢复时间
	"ALARM_ACK_MISSING",            // 无确认动作：ACKNOWLEDGED 恒为空
	"CHARGER_FAULT_SOURCE_MISSING", // 桩故障无落库信号，四类中的桩故障不可派生
}

// consoleAlarm 是派生告警的中间结构。
type consoleAlarm struct {
	ID        string
	Category  string
	Severity  string
	Entity    string
	Title     string
	Detail    string
	StartedAt time.Time
	LastSeen  time.Time
	Source    string
}

// alarmID 生成稳定告警 ID：同类别同实体不变，供前端去重与跳转。
func alarmID(category, entity string) string {
	sum := sha256.Sum256([]byte(category + "|" + entity))
	return "alm-" + hex.EncodeToString(sum[:8])
}

// listConsoleAlarms 派生四类告警：设备离线、任务等待超时、回传积压、低电量。
// 状态只有 PRODUCED 可派生；ACKNOWLEDGED/RECOVERED 依赖 V1.2 告警实体，见 gaps。
func (s *Store) listConsoleAlarms(ctx context.Context, siteID string,
	req *rcsv1.ListAlarmsRequest, category, stateFilter string,
	thresholds *rcsv1.AlarmThresholds) (*rcsv1.ListAlarmsReply, error) {
	pageSize := normalizePageSize(req.GetPageSize())
	page, err := decodePageToken(req.GetPageToken())
	if err != nil {
		return nil, err
	}
	reply := &rcsv1.ListAlarmsReply{
		Page: &rcsv1.ConsolePage{PageSize: uint32(pageSize)},
		Gaps: consoleAlarmGaps, Thresholds: thresholds,
	}
	// 确认/恢复态没有持久化来源：按空结果返回，避免用"当前条件为假"伪造恢复时间。
	if stateFilter == "ACKNOWLEDGED" || stateFilter == "RECOVERED" {
		return reply, nil
	}
	var alarms []consoleAlarm
	if category == "" || category == "DEVICE_OFFLINE" {
		items, err := s.deriveOfflineAlarms(ctx, siteID, thresholds.GetOfflineAfterSeconds())
		if err != nil {
			return nil, err
		}
		alarms = append(alarms, items...)
	}
	if category == "" || category == "TASK_WAIT_TIMEOUT" {
		items, err := s.deriveWaitTimeoutAlarms(ctx, siteID, thresholds.GetWaitTimeoutSeconds())
		if err != nil {
			return nil, err
		}
		alarms = append(alarms, items...)
	}
	if category == "" || category == "OUTBOX_BACKLOG" {
		items, err := s.deriveBacklogAlarms(ctx, siteID, thresholds.GetBacklogThreshold())
		if err != nil {
			return nil, err
		}
		alarms = append(alarms, items...)
	}
	if category == "" || category == "BATTERY_CHARGER" {
		items, err := s.deriveBatteryAlarms(ctx, siteID, thresholds.GetBatteryThreshold())
		if err != nil {
			return nil, err
		}
		alarms = append(alarms, items...)
	}
	sortAlarms(alarms)
	reply.Page.TotalCount = uint64(len(alarms))
	cursorRank := -1
	cursorID := ""
	if page != nil {
		if parts := strings.SplitN(page.ID, "|", 2); len(parts) == 2 {
			cursorRank, _ = strconv.Atoi(parts[0])
			cursorID = parts[1]
		}
	}
	for _, alarm := range alarms {
		rank := alarmSeverityRank(alarm.Severity)
		if page != nil {
			// 键集比较与排序一致：更严重（更靠前）的桶已翻过，同桶按时间/ID 倒序翻过。
			if rank < cursorRank {
				continue
			}
			if rank == cursorRank && (alarm.StartedAt.After(page.At) ||
				(alarm.StartedAt.Equal(page.At) && alarm.ID >= cursorID)) {
				continue
			}
		}
		if len(reply.Items) == pageSize {
			// 还有下一条满足条件的告警：当前页满，签发下一页游标。
			last := reply.Items[len(reply.Items)-1]
			lastRank := alarmSeverityRank(last.Severity)
			reply.Page.NextPageToken = encodePageToken(last.StartedAt.AsTime(),
				strconv.Itoa(lastRank)+"|"+last.AlarmId)
			reply.Page.HasMore = true
			break
		}
		reply.Items = append(reply.Items, &rcsv1.AlarmView{
			AlarmId: alarm.ID, Category: alarm.Category, Severity: alarm.Severity,
			State: "PRODUCED", EntityKind: alarm.Entity, EntityId: alarm.Entity,
			Title: alarm.Title, Detail: alarm.Detail,
			StartedAt:  timestamppb.New(alarm.StartedAt),
			LastSeenAt: timestamppb.New(alarm.LastSeen),
			Owner:      "", Source: alarm.Source,
		})
	}
	return reply, nil
}

// deriveOfflineAlarms 派生设备离线：有会话但快照缺失或超过判定窗。
func (s *Store) deriveOfflineAlarms(ctx context.Context, siteID string,
	afterSeconds uint32) ([]consoleAlarm, error) {
	rows, err := s.db.Query(ctx,
		`SELECT v.vehicle_id, COALESCE(st.updated_at, s.updated_at)
		 FROM rcs_core.vehicles v
		 JOIN rcs_core.device_sessions s
		   ON s.device_id=v.vehicle_id AND s.site_id=v.site_id
		 LEFT JOIN rcs_core.device_states st
		   ON st.device_id=v.vehicle_id AND st.site_id=v.site_id
		 WHERE v.site_id=$1
		   AND (st.updated_at IS NULL
		        OR st.updated_at < now() - make_interval(secs => $2::double precision))
		 ORDER BY v.vehicle_id LIMIT $3`, siteID, float64(afterSeconds), consoleAlarmMaxItems)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []consoleAlarm
	for rows.Next() {
		var vehicleID string
		var lastSeen time.Time
		if err := rows.Scan(&vehicleID, &lastSeen); err != nil {
			return nil, err
		}
		out = append(out, consoleAlarm{
			ID: alarmID("DEVICE_OFFLINE", vehicleID), Category: "DEVICE_OFFLINE",
			Severity: "CRITICAL", Entity: vehicleID,
			Title:     "设备离线",
			Detail:    "车辆 " + vehicleID + " 超过 " + itoa(int(afterSeconds)) + " 秒没有可信状态快照",
			StartedAt: lastSeen, LastSeen: lastSeen, Source: "device_states/device_sessions",
		})
	}
	return out, rows.Err()
}

// deriveWaitTimeoutAlarms 派生任务等待超时：非终态且长时间未推进。
func (s *Store) deriveWaitTimeoutAlarms(ctx context.Context, siteID string,
	afterSeconds uint32) ([]consoleAlarm, error) {
	rows, err := s.db.Query(ctx,
		`SELECT task_id, external_task_id, state, updated_at
		 FROM rcs_core.tasks
		 WHERE site_id=$1 AND state IN (2,3,4,8)
		   AND updated_at < now() - make_interval(secs => $2::double precision)
		 ORDER BY updated_at LIMIT $3`, siteID, float64(afterSeconds), consoleAlarmMaxItems)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []consoleAlarm
	for rows.Next() {
		var taskID, externalID string
		var state int32
		var updatedAt time.Time
		if err := rows.Scan(&taskID, &externalID, &state, &updatedAt); err != nil {
			return nil, err
		}
		out = append(out, consoleAlarm{
			ID: alarmID("TASK_WAIT_TIMEOUT", taskID), Category: "TASK_WAIT_TIMEOUT",
			Severity: "MAJOR", Entity: taskID,
			Title: "任务等待超时",
			Detail: "任务 " + taskID + "（外部 " + externalID + "，状态 " + taskStateName(state) +
				"）超过 " + itoa(int(afterSeconds)) + " 秒未推进",
			StartedAt: updatedAt, LastSeen: updatedAt, Source: "tasks.updated_at",
		})
	}
	return out, rows.Err()
}

// deriveBacklogAlarms 派生回传积压：按目的端未确认/待修复数量。
func (s *Store) deriveBacklogAlarms(ctx context.Context, siteID string,
	threshold uint32) ([]consoleAlarm, error) {
	backlogs, err := s.repo.OutboxBacklog(ctx, s.db, siteID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	var out []consoleAlarm
	for _, item := range backlogs {
		if item.Pending < int(threshold) && item.Review == 0 {
			continue
		}
		started := now
		if item.Oldest != nil {
			started = item.Oldest.UTC()
		}
		severity := "MAJOR"
		if item.Review > 0 {
			severity = "CRITICAL"
		}
		out = append(out, consoleAlarm{
			ID: alarmID("OUTBOX_BACKLOG", item.Destination), Category: "OUTBOX_BACKLOG",
			Severity: severity, Entity: item.Destination,
			Title: "回传积压超阈",
			Detail: "目的端 " + item.Destination + " 未确认 " + itoa(item.Pending) +
				" 条、待修复 " + itoa(item.Review) + " 条（阈值 " + itoa(int(threshold)) + "）",
			StartedAt: started, LastSeen: now, Source: "outbox",
		})
	}
	return out, nil
}

// deriveBatteryAlarms 派生低电量：快照 socPercent 低于阈值。
func (s *Store) deriveBatteryAlarms(ctx context.Context, siteID string,
	threshold float64) ([]consoleAlarm, error) {
	rows, err := s.db.Query(ctx,
		`SELECT device_id, (snapshot->>'socPercent')::double precision, updated_at
		 FROM rcs_core.device_states
		 WHERE site_id=$1 AND snapshot ? 'socPercent'
		   AND (snapshot->>'socPercent') ~ '^[0-9]+(\.[0-9]+)?$'
		   AND (snapshot->>'socPercent')::double precision < $2
		 ORDER BY (snapshot->>'socPercent')::double precision LIMIT $3`,
		siteID, threshold, consoleAlarmMaxItems)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []consoleAlarm
	for rows.Next() {
		var deviceID string
		var soc float64
		var updatedAt time.Time
		if err := rows.Scan(&deviceID, &soc, &updatedAt); err != nil {
			return nil, err
		}
		out = append(out, consoleAlarm{
			ID: alarmID("BATTERY_CHARGER", deviceID), Category: "BATTERY_CHARGER",
			Severity: "MAJOR", Entity: deviceID,
			Title: "低电量",
			Detail: "车辆 " + deviceID + " 电量 " + formatFloat(soc) + "% 低于阈值 " +
				formatFloat(threshold) + "%",
			StartedAt: updatedAt, LastSeen: updatedAt, Source: "device_states.snapshot.socPercent",
		})
	}
	return out, rows.Err()
}

// alarmSeverityRank 返回严重度排序桶（越小越严重），同时用于游标比较。
func alarmSeverityRank(severity string) int {
	switch severity {
	case "CRITICAL":
		return 0
	case "MAJOR":
		return 1
	default:
		return 2
	}
}

// sortAlarms 按严重度、开始时间倒序、ID 倒序排序（响应稳定）。
func sortAlarms(alarms []consoleAlarm) {
	sort.SliceStable(alarms, func(i, j int) bool {
		if alarmSeverityRank(alarms[i].Severity) != alarmSeverityRank(alarms[j].Severity) {
			return alarmSeverityRank(alarms[i].Severity) < alarmSeverityRank(alarms[j].Severity)
		}
		if !alarms[i].StartedAt.Equal(alarms[j].StartedAt) {
			return alarms[i].StartedAt.After(alarms[j].StartedAt)
		}
		return alarms[i].ID > alarms[j].ID
	})
}

// formatFloat 以最短十进制输出浮点（告警文案用）。
func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// ---------- 在途对账 ----------

// consoleReconciliation 返回生产控制面的在途对账计数（单条聚合查询）。
// frozenIntents 统计 result_state='frozen' 的命令意图：许可失败预算用尽后的受控对账态，
// 任务仍为 RUNNING，运维据此发现长期冻结（只读投影，不参与解冻判定）。
func (s *Store) consoleReconciliation(ctx context.Context, siteID string) (*rcsv1.ReconciliationView, error) {
	out := &rcsv1.ReconciliationView{CheckedAt: timestamppb.New(time.Now().UTC())}
	var active, unknownCmd, unknownOcc, handoffs, pending, review, frozen, frozenIntents int64
	err := s.db.QueryRow(ctx,
		`SELECT
		   (SELECT count(*) FROM rcs_core.tasks WHERE site_id=$1 AND state NOT IN `+
			consoleTerminalStatesSQL+`),
		   (SELECT count(*) FROM rcs_core.command_intents
		     WHERE site_id=$1 AND (result_state IS NULL
		       OR result_state IN ('committed','attempted','unknown'))),
		   (SELECT count(*) FROM rcs_core.device_occupancy
		     WHERE site_id=$1 AND occupancy='unknown'),
		   (SELECT count(*) FROM rcs_core.cross_domain_handoffs
		     WHERE site_id=$1 AND state IN ('PREPARED','TRANSFERRING','RECONCILING')),
		   (SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1 AND status='pending'),
		   (SELECT count(*) FROM rcs_core.outbox WHERE site_id=$1 AND status='review'),
		   (SELECT count(*) FROM rcs_core.resource_authorizations
		     WHERE site_id=$1 AND state IN ('frozen','protected','occupied','unknown')),
		   (SELECT count(*) FROM rcs_core.command_intents
		     WHERE site_id=$1 AND result_state='frozen')`,
		siteID).Scan(&active, &unknownCmd, &unknownOcc, &handoffs, &pending, &review, &frozen,
		&frozenIntents)
	if err != nil {
		return nil, err
	}
	out.ActiveTasks = uint32(active)
	out.UnknownCommandResults = uint32(unknownCmd)
	out.UnknownOccupancy = uint32(unknownOcc)
	out.InFlightHandoffs = uint32(handoffs)
	out.OutboxPending = uint32(pending)
	out.OutboxReview = uint32(review)
	out.FrozenResources = uint32(frozen)
	out.FrozenIntents = uint32(frozenIntents)
	return out, nil
}
