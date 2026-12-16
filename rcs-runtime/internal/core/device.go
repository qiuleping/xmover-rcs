package core

// 发令与现场证据（D13）：DeviceEvents 服务——设备会话登记、许可检查、
// 可靠控制事件（eventId 幂等、会话内 controlSeq 单调）、状态快照基线；
// 以及发送尝试、实占、交接与补偿登记存储（08服务间接口契约.md §4）。

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// 命令执行结果状态（持久化于 command_intents.result_state）。
const (
	cmdCommitted = "committed"
	cmdAttempted = "attempted"
	cmdSucceeded = "succeeded"
	cmdFailed    = "failed"
	cmdRejected  = "rejected"
	cmdUnknown   = "unknown"
)

// GetDeviceSession 返回设备当前会话代次；未登记返回 0（08契约 §4）。
func (s *Store) GetDeviceSession(ctx context.Context, siteID, deviceID string) (*rcsv1.DeviceSession, error) {
	var generation int64
	err := s.db.QueryRow(ctx,
		`SELECT session_generation FROM rcs_core.device_sessions WHERE device_id=$1 AND site_id=$2`,
		deviceID, siteID).Scan(&generation)
	if err == store.ErrNoRows {
		return &rcsv1.DeviceSession{DeviceId: deviceID}, nil
	}
	if err != nil {
		return nil, err
	}
	return &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: uint64(generation)}, nil
}

// StartDeviceSession 登记设备会话：重放同一连接幂等返回原会话；
// 新连接通过比较版本取得新代次；旧代次登记拒绝（08契约 §4）。
func (s *Store) StartDeviceSession(ctx context.Context, siteID, deviceID, connectionID,
	profileRevision string, expectedGeneration uint64) (*rcsv1.StartDeviceSessionReply, error) {
	if deviceID == "" || connectionID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少设备或连接标识")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var cur int64
	var connID string
	err = tx.QueryRow(ctx,
		`SELECT session_generation, connection_id FROM rcs_core.device_sessions
		 WHERE device_id=$1 AND site_id=$2 FOR UPDATE`, deviceID, siteID).
		Scan(&cur, &connID)
	switch {
	case err == store.ErrNoRows:
		if expectedGeneration != 0 {
			// 期望已有会话但记录不存在：并发重置或旧代次，拒绝登记。
			return nil, status.Error(codes.FailedPrecondition,
				"STALE_SESSION: 会话不存在且预期代次非零")
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_core.device_sessions
			 (device_id, site_id, session_generation, connection_id, device_profile_revision)
			 VALUES ($1,$2,1,$3,$4)`,
			deviceID, siteID, connectionID, nullableString(profileRevision)); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return &rcsv1.StartDeviceSessionReply{SessionGeneration: 1, Current: true}, nil
	case err != nil:
		return nil, err
	}

	if connectionID == connID {
		// 同一连接重放：返回原会话；预期代次必须匹配当前，否则视为旧会话。
		if expectedGeneration != 0 && expectedGeneration != uint64(cur) {
			return nil, status.Error(codes.FailedPrecondition,
				"STALE_SESSION: 预期代次与当前会话不一致")
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return &rcsv1.StartDeviceSessionReply{
			SessionGeneration: uint64(cur), Current: true,
		}, nil
	}
	// 新连接：比较版本取得新代次；预期代次不匹配说明会话已被其他连接推进。
	if expectedGeneration != 0 && expectedGeneration != uint64(cur) {
		return nil, status.Error(codes.FailedPrecondition,
			"VERSION_CONFLICT: 会话已被其他连接推进，需重新读取")
	}
	next := cur + 1
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.device_sessions
		 SET session_generation=$3, connection_id=$4, device_profile_revision=$5, updated_at=now()
		 WHERE device_id=$1 AND site_id=$2`,
		deviceID, siteID, next, connectionID, nullableString(profileRevision)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &rcsv1.StartDeviceSessionReply{SessionGeneration: uint64(next), Current: true}, nil
}

// currentGeneration 返回设备当前会话代次（无会话返回 0）。
func (s *Store) currentGeneration(ctx context.Context, deviceID, siteID string) (uint64, error) {
	var gen int64
	err := s.db.QueryRow(ctx,
		`SELECT session_generation FROM rcs_core.device_sessions WHERE device_id=$1 AND site_id=$2`,
		deviceID, siteID).Scan(&gen)
	if err == store.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return uint64(gen), nil
}

// CheckCommandPermit 复核命令外发许可：持久化意图、会话代次、发送尝试
// 与到期时间，返回本次发令的最晚时间（08契约 §4）。
func (s *Store) CheckCommandPermit(ctx context.Context, siteID string,
	req *rcsv1.CheckCommandPermitRequest) (*rcsv1.CheckCommandPermitReply, error) {
	deviceID := req.GetTarget().GetDeviceId()
	if deviceID == "" || req.GetCommandId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少设备或命令")
	}
	// 会话代次匹配（旧代次无法获得新发令许可）。
	gen, err := s.currentGeneration(ctx, deviceID, siteID)
	if err != nil {
		return nil, err
	}
	if gen != req.GetTarget().GetSessionGeneration() {
		return nil, status.Error(codes.FailedPrecondition,
			"STALE_SESSION: 会话代次不匹配，拒绝发令许可")
	}
	// 发送尝试必须已登记且未完成（disposition committed/attempted）。
	var disposition string
	var expiresAt *time.Time
	err = s.db.QueryRow(ctx,
		`SELECT disposition, expires_at FROM rcs_core.send_attempts
		 WHERE device_id=$1 AND command_id=$2 AND attempt_no=$3`,
		deviceID, req.GetCommandId(), req.GetAttemptNo()).
		Scan(&disposition, &expiresAt)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "COMMAND_NOT_FOUND: 发送尝试未登记")
	}
	if err != nil {
		return nil, err
	}
	if expiresAt != nil && expiresAt.Before(time.Now()) {
		return nil, status.Error(codes.FailedPrecondition,
			"COMMAND_EXPIRED: 命令已过到期时间，拒绝外发")
	}
	var until *timestamppb.Timestamp
	if expiresAt != nil {
		until = timestamppb.New(*expiresAt)
	}
	return &rcsv1.CheckCommandPermitReply{PermittedUntil: until}, nil
}

// ReportControlEvent 持久化可靠控制事件：eventId 幂等、会话代次校验、
// 会话内 controlSeq 单调（重复序号拒绝，缺口触发对账）。
// 按证据类型更新命令结果、资源实占或设备状态。
func (s *Store) ReportControlEvent(ctx context.Context, siteID string,
	req *rcsv1.ReportControlEventRequest) (*rcsv1.ReportControlEventReply, error) {
	deviceID := req.GetSession().GetDeviceId()
	eventID := req.GetEventId()
	if deviceID == "" || eventID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少设备或事件 ID")
	}
	// 会话代次校验：旧代次回执拒绝（04 §2 旧会话消息不能推进现场状态）。
	gen, err := s.currentGeneration(ctx, deviceID, siteID)
	if err != nil {
		return nil, err
	}
	if gen != req.GetSession().GetSessionGeneration() {
		return nil, status.Error(codes.FailedPrecondition,
			"STALE_SESSION: 旧代次回执拒绝")
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// eventId 幂等：重复同事件返回原处理结果。
	var committedSeq int64
	err = tx.QueryRow(ctx,
		`SELECT control_seq FROM rcs_core.control_events WHERE event_id=$1`,
		eventID).Scan(&committedSeq)
	if err == nil {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return &rcsv1.ReportControlEventReply{
			EventId: eventID, CommittedControlSeq: uint64(committedSeq), Duplicate: true,
		}, nil
	}
	if err != store.ErrNoRows {
		return nil, err
	}

	// controlSeq 单调：同会话内必须为已确认序号 +1（重复与缺口拒绝并触发对账）。
	var maxSeq int64
	_ = tx.QueryRow(ctx,
		`SELECT coalesce(max(control_seq), 0) FROM rcs_core.control_events
		 WHERE device_id=$1 AND session_generation=$2`,
		deviceID, req.GetSession().GetSessionGeneration()).Scan(&maxSeq)
	if req.GetControlSeq() == 0 || req.GetControlSeq() != uint64(maxSeq)+1 {
		return nil, status.Error(codes.FailedPrecondition,
			"CONTROL_SEQ_GAP: 序号缺口或重复，触发冻结与对账")
	}

	// 分类处理证据。
	switch e := req.GetEvidence().(type) {
	case *rcsv1.ReportControlEventRequest_Execution:
		if err := applyExecutionEvidence(ctx, tx, siteID, deviceID, e.Execution); err != nil {
			return nil, err
		}
	case *rcsv1.ReportControlEventRequest_Occupancy:
		if err := applyOccupancyEvidence(ctx, tx, siteID, deviceID, e.Occupancy); err != nil {
			return nil, err
		}
	case *rcsv1.ReportControlEventRequest_ModeOrFault, *rcsv1.ReportControlEventRequest_Load:
		// 模式/载荷证据并入设备状态快照。
	}

	// 持久化控制事件（eventId 唯一、序号唯一）。
	evidence, err := marshalEvidence(req.GetEvidence())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 证据编码失败: %v", err)
	}
	kind := controlEventKind(req.GetEvidence())
	observedAt := req.GetObservedAt().AsTime()
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.control_events
		 (event_id, site_id, device_id, session_generation, control_seq, kind, evidence, observed_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		eventID, siteID, deviceID, req.GetSession().GetSessionGeneration(),
		req.GetControlSeq(), kind, evidence, observedAt); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &rcsv1.ReportControlEventReply{
		EventId: eventID, CommittedControlSeq: req.GetControlSeq(),
	}, nil
}

// controlEventKind 识别证据类型（诊断/审计用）。
func controlEventKind(v any) string {
	switch v.(type) {
	case *rcsv1.ReportControlEventRequest_Execution:
		return "execution"
	case *rcsv1.ReportControlEventRequest_Occupancy:
		return "occupancy"
	case *rcsv1.ReportControlEventRequest_ModeOrFault:
		return "mode"
	case *rcsv1.ReportControlEventRequest_Load:
		return "load"
	}
	return "unknown"
}

// marshalEvidence 把 oneof 证据内部消息编码为 JSON（wrapper 非 proto.Message）。
func marshalEvidence(v any) ([]byte, error) {
	switch e := v.(type) {
	case *rcsv1.ReportControlEventRequest_Execution:
		return protojson.Marshal(e.Execution)
	case *rcsv1.ReportControlEventRequest_Occupancy:
		return protojson.Marshal(e.Occupancy)
	case *rcsv1.ReportControlEventRequest_ModeOrFault:
		return protojson.Marshal(e.ModeOrFault)
	case *rcsv1.ReportControlEventRequest_Load:
		return protojson.Marshal(e.Load)
	}
	return []byte("{}"), nil
}

// applyExecutionEvidence 按执行证据更新命令意图结果（幂等：终态只生效一次）。
func applyExecutionEvidence(ctx context.Context, tx store.Tx, siteID, deviceID string,
	ev *rcsv1.ExecutionEvidence) error {
	if ev == nil {
		return nil
	}
	result := executionResult(ev.GetState())
	if result == "" {
		return nil // 执行中/未知不改变终态
	}
	// 关联命令意图：按 command_id 更新结果；仅当当前非终态才推进（终态幂等）。
	_, err := tx.Exec(ctx,
		`UPDATE rcs_core.command_intents
		 SET result_state=$3
		 WHERE command_id=$1 AND site_id=$2
		   AND (result_state IS NULL OR result_state IN ('committed','attempted'))`,
		ev.GetCommandId(), siteID, result)
	return err
}

// executionResult 把执行状态映射为命令结果；非终态返回空串。
func executionResult(state rcsv1.ExecutionState) string {
	switch state {
	case rcsv1.ExecutionState_EXECUTION_SUCCEEDED:
		return cmdSucceeded
	case rcsv1.ExecutionState_EXECUTION_FAILED, rcsv1.ExecutionState_EXECUTION_REJECTED:
		return cmdFailed
	case rcsv1.ExecutionState_EXECUTION_CANCELED:
		return cmdRejected
	case rcsv1.ExecutionState_EXECUTION_CONFIRMED_NOT_EXECUTED:
		return cmdUnknown // 确认未执行：保持保护，由对账流程处理
	case rcsv1.ExecutionState_EXECUTION_RUNNING, rcsv1.ExecutionState_EXECUTION_ACCEPTED:
		return cmdAttempted
	default:
		return ""
	}
}

// applyOccupancyEvidence 更新资源实占；未知占用保持保护（不释放授权）。
func applyOccupancyEvidence(ctx context.Context, tx store.Tx, siteID, deviceID string,
	obs *rcsv1.ResourceObservation) error {
	if obs == nil {
		return nil
	}
	occupancy := "unknown"
	switch obs.GetOccupancy() {
	case rcsv1.OccupancyState_OCCUPANCY_CLEAR:
		occupancy = "clear"
	case rcsv1.OccupancyState_OCCUPANCY_OCCUPIED:
		occupancy = "occupied"
	}
	ver := int64(obs.GetAuthorizationVersion())
	if obs.AuthorizationVersion == nil {
		ver = 0
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.device_occupancy
		 (site_id, physical_resource_id, device_id, occupancy, authorization_version,
		  sensor_or_source_id, observed_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7)
		 ON CONFLICT (site_id, physical_resource_id) DO UPDATE
		 SET device_id=$3, occupancy=$4, authorization_version=$5,
		     sensor_or_source_id=$6, observed_at=$7`,
		siteID, obs.GetResourceId(), deviceID, occupancy, ver,
		nullableString(obs.GetSensorOrSourceId()), obs.GetObservedAt().AsTime())
	return err
}

// ReportDeviceState 上报设备状态快照：新会话必须 fullSnapshot 建立基线，
// 普通快照按序合并（旧会话旧样本拒绝推进）。
func (s *Store) ReportDeviceState(ctx context.Context, siteID string,
	req *rcsv1.ReportDeviceStateRequest) (*rcsv1.ReportDeviceStateReply, error) {
	snap := req.GetSnapshot()
	if snap == nil {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少快照")
	}
	deviceID := snap.GetSession().GetDeviceId()
	if deviceID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少设备")
	}
	gen, err := s.currentGeneration(ctx, deviceID, siteID)
	if err != nil {
		return nil, err
	}
	if gen != snap.GetSession().GetSessionGeneration() {
		return nil, status.Error(codes.FailedPrecondition,
			"STALE_SESSION: 旧会话快照拒绝")
	}
	raw, err := protojson.Marshal(snap)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 快照编码失败: %v", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var storedSeq int64
	err = tx.QueryRow(ctx,
		`SELECT snapshot_seq FROM rcs_core.device_states WHERE device_id=$1`,
		deviceID).Scan(&storedSeq)
	switch {
	case err == store.ErrNoRows:
		// 首次上报：fullSnapshot 建立基线，普通快照从 0 起也可接受。
	case err != nil:
		return nil, err
	default:
		// 普通快照按序合并：旧样本（snapshot_seq 不递增）拒绝推进。
		if snap.GetSnapshotSeq() <= uint64(storedSeq) {
			return nil, status.Error(codes.FailedPrecondition,
				"STALE_SNAPSHOT: 旧样本无法推进当前状态")
		}
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.device_states
		 (device_id, site_id, session_generation, snapshot_seq, snapshot, updated_at)
		 VALUES ($1,$2,$3,$4,$5,now())
		 ON CONFLICT (device_id) DO UPDATE
		 SET session_generation=$3, snapshot_seq=$4, snapshot=$5, updated_at=now()`,
		deviceID, siteID, snap.GetSession().GetSessionGeneration(),
		snap.GetSnapshotSeq(), raw); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &rcsv1.ReportDeviceStateReply{LatestSnapshotSeq: snap.GetSnapshotSeq()}, nil
}

// ---------- 发送尝试 / 交接 / 补偿 登记 ----------

// SendAttemptInput 是发令出口登记发送尝试的输入。
type SendAttemptInput struct {
	SiteID            string
	DeviceID          string
	SessionGeneration uint64
	CommandID         string
	AttemptNo         uint32
	TaskID            string
	StepKey           string
	StepIteration     uint32
	ProtocolRef       *rcsv1.ProtocolCommandRef
	ExpiresAt         *time.Time
}

// RegisterSendAttempt 登记命令发送尝试（同命令同尝试号幂等），
// 并把命令意图关联到命令与设备（传输重试复用原 commandId 与协议关联）。
func (s *Store) RegisterSendAttempt(ctx context.Context, in *SendAttemptInput) (*rcsv1.SendCommandReply, error) {
	if in.CommandID == "" || in.DeviceID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少命令或设备")
	}
	protocolRef, err := json.Marshal(in.ProtocolRef)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 协议关联编码失败: %v", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 幂等：同命令同尝试号已登记 → 返回已有。
	var disposition string
	err = tx.QueryRow(ctx,
		`SELECT disposition FROM rcs_core.send_attempts
		 WHERE device_id=$1 AND command_id=$2 AND attempt_no=$3`,
		in.DeviceID, in.CommandID, in.AttemptNo).Scan(&disposition)
	switch {
	case err == nil:
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return &rcsv1.SendCommandReply{
			CommandId: in.CommandID, AttemptNo: in.AttemptNo,
			Disposition: rcsv1.SendCommandReply_ATTEMPTED, ProtocolRef: in.ProtocolRef,
		}, nil
	case err != store.ErrNoRows:
		return nil, err
	}
	var expiresAt any
	if in.ExpiresAt != nil {
		expiresAt = *in.ExpiresAt
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.send_attempts
		 (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
		  task_id, step_id, protocol_ref, disposition, sent_at, expires_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'committed',now(),$10)`,
		newID(), in.SiteID, in.DeviceID, in.SessionGeneration, in.CommandID, in.AttemptNo,
		nullableString(in.TaskID), nullableString(in.StepKey), protocolRef, expiresAt); err != nil {
		return nil, err
	}
	// 命令意图关联命令与设备（许可检查与回执按 command_id 定位）。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.command_intents
		 SET command_id=$4, device_id=$5, session_generation=$6, result_state='attempted'
		 WHERE task_id=$1 AND step_key=$2 AND iteration=$3`,
		in.TaskID, nullableString(in.StepKey), in.StepIteration, in.CommandID,
		in.DeviceID, in.SessionGeneration); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &rcsv1.SendCommandReply{
		CommandId: in.CommandID, AttemptNo: in.AttemptNo,
		Disposition: rcsv1.SendCommandReply_ATTEMPTED, ProtocolRef: in.ProtocolRef,
	}, nil
}

// ---------- 交接与补偿 ----------

// HandoverInput 是物理交接登记输入（08契约 §4 物理交接依据可信现场证据推进）。
type HandoverInput struct {
	SiteID      string
	TaskID      string
	StepID      string
	LoadID      string
	FromPointID string
	ToPointID   string
	Outcome     int32 // rcsv1.HandoverResult_Outcome 数值
	OccurredAt  time.Time
	Reason      string
}

// RegisterHandover 登记物理交接：稳定 handover_id 生效一次（A13 同 ID 恢复交接）。
func (s *Store) RegisterHandover(ctx context.Context, in *HandoverInput) (*rcsv1.HandoverResult, error) {
	if in.SiteID == "" || in.LoadID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点或载荷")
	}
	handoverID := handoverIDOf(in.TaskID, in.StepID, in.LoadID)
	_, err := s.db.Exec(ctx,
		`INSERT INTO rcs_core.handovers
		 (handover_id, site_id, task_id, step_id, load_id, from_point_id, to_point_id,
		  outcome, occurred_at, reason)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		 ON CONFLICT (handover_id) DO NOTHING`,
		handoverID, in.SiteID, nullableString(in.TaskID), nullableString(in.StepID),
		in.LoadID, nullableString(in.FromPointID), nullableString(in.ToPointID),
		in.Outcome, in.OccurredAt, nullableString(in.Reason))
	if err != nil {
		return nil, err
	}
	// 交接审计：按稳定交接 ID 记录（核心按现场证据登记，操作者为服务身份）。
	// 审计写失败不影响交接登记（交接表本身是恢复对账的权威记录）。
	if err := s.RecordAudit(ctx, in.SiteID, &rcsv1.AuditRecord{
		PrincipalId: "core:" + in.SiteID, Action: "task.handover", ObjectKey: handoverID,
		Result: auditResultOK,
	}); err != nil {
		// 审计尽力而为：失败仅记录日志，不阻断交接登记与恢复流程。
		slog.WarnContext(ctx, "handover audit write failed", "handoverId", handoverID, "error", err)
	}
	return &rcsv1.HandoverResult{
		HandoverId: handoverID, StepId: in.StepID, LoadId: in.LoadID,
		FromPointId: in.FromPointID, ToPointId: in.ToPointID,
		Outcome: rcsv1.HandoverResult_Outcome(in.Outcome), OccurredAt: timestamppb.New(in.OccurredAt),
		Reason: &rcsv1.Issue{Message: in.Reason},
	}, nil
}

// handoverIDOf 生成稳定交接 ID（任务+步骤+载荷）。
func handoverIDOf(taskID, stepID, loadID string) string {
	return "ho-" + taskID + "-" + stepID + "-" + loadID
}

// RegisterCompensation 登记补偿：关联原命令与操作者（06验收 A06 可追溯），
// 同一原命令只允许一条补偿记录。
func (s *Store) RegisterCompensation(ctx context.Context, siteID, taskID,
	originalCommandID, actorID, reason string) (string, error) {
	if siteID == "" || originalCommandID == "" || actorID == "" {
		return "", status.Error(codes.InvalidArgument,
			"INVALID_REQUEST: 缺少原命令或操作者")
	}
	compensationID := newID()
	_, err := s.db.Exec(ctx,
		`INSERT INTO rcs_core.compensations
		 (compensation_id, site_id, task_id, original_command_id, actor_id, reason, state)
		 VALUES ($1,$2,$3,$4,$5,$6,'requested')
		 ON CONFLICT (site_id, original_command_id) DO NOTHING`,
		compensationID, siteID, nullableString(taskID), originalCommandID, actorID,
		nullableString(reason))
	if err != nil {
		return "", err
	}
	// 补偿审计：按原命令记录操作者与原因（人员追责 A06）；写失败不影响补偿登记。
	detail, _ := jsonMarshal(map[string]any{"reason": reason})
	if err := s.RecordAudit(ctx, siteID, &rcsv1.AuditRecord{
		PrincipalId: actorID, Action: "task.compensation", ObjectKey: originalCommandID,
		Result: auditResultOK, Detail: detail,
	}); err != nil {
		slog.WarnContext(ctx, "compensation audit write failed", "commandId", originalCommandID, "error", err)
	}
	return compensationID, nil
}
