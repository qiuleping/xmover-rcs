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
	"rcs.local/runtime/internal/ha"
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
	// cmdFrozen 是许可失败预算用尽后的“冻结对账”结果：不是终态，任务保持 RUNNING，
	// 由工作者按退避上限做受控复核（成功即解冻，失败继续冻结）。
	cmdFrozen = "frozen"
	// cmdRecovered 是“位置已到、终态未知”的停摆恢复结果：移动已由可信位置证明，
	// 但不能记成 succeeded，保留可审计的独立终态。
	cmdRecovered = "recovered"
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

// GetDeviceSessionPeer 返回设备会话登记的传输身份（principal/role），供服务层
// 按设备归属核验调用方身份（Q04 设备组授权；无记录返回空）。
func (s *Store) GetDeviceSessionPeer(ctx context.Context, siteID, deviceID string) (string, string, error) {
	var principal, role *string
	err := s.db.QueryRow(ctx,
		`SELECT peer_principal, peer_role FROM rcs_core.device_sessions
		 WHERE device_id=$1 AND site_id=$2`, deviceID, siteID).Scan(&principal, &role)
	if err == store.ErrNoRows {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	outP, outR := "", ""
	if principal != nil {
		outP = *principal
	}
	if role != nil {
		outR = *role
	}
	return outP, outR, nil
}

// StartDeviceSession 登记设备会话：重放同一连接幂等返回原会话；
// 新连接通过比较版本取得新代次；旧代次登记拒绝（08契约 §4）。
// peerPrincipal/peerRole 为调用方传输身份（Q04 设备组绑定，明文调用为空）。
// D18：会话登记校验站点代次（缺失按站点策略 observe/enforce）与 dispatch 门禁。
func (s *Store) StartDeviceSession(ctx context.Context, siteID string, reqEpoch *uint64,
	deviceID, connectionID, profileRevision string, expectedGeneration uint64,
	peerPrincipal, peerRole string) (*rcsv1.StartDeviceSessionReply, error) {
	if deviceID == "" || connectionID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少设备或连接标识")
	}
	var err error
	if ctx, err = s.checkRequest(ctx, siteID, reqEpoch, ha.OpSessionRegister, "device:"+deviceID); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	// D18：写入事务内复核站点代次与生产租约。
	if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	if err := s.requireLeaseTx(ctx, tx, siteID); err != nil {
		_ = tx.Rollback(ctx)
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
			 (device_id, site_id, session_generation, connection_id, device_profile_revision,
			  peer_principal, peer_role, session_epoch)
			 VALUES ($1,$2,1,$3,$4,$5,$6,
			         COALESCE((SELECT epoch FROM rcs_core.current_site_epoch WHERE site_id=$2),1))`,
			deviceID, siteID, connectionID, nullableString(profileRevision),
			nullableString(peerPrincipal), nullableString(peerRole)); err != nil {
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
	// 新连接建立新会话基线：解除上一代次遗留的序号缺口冻结，并绑定调用方身份。
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.device_sessions
		 SET session_generation=$3, connection_id=$4, device_profile_revision=$5,
		     peer_principal=$6, peer_role=$7,
		     frozen=false, frozen_reason=NULL, frozen_at=NULL,
		     session_epoch=COALESCE((SELECT epoch FROM rcs_core.current_site_epoch WHERE site_id=$2),1),
		     updated_at=now()
		 WHERE device_id=$1 AND site_id=$2`,
		deviceID, siteID, next, connectionID, nullableString(profileRevision),
		nullableString(peerPrincipal), nullableString(peerRole)); err != nil {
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

// CheckCommandPermit 复核命令外发许可：在单一权威事务内锁定会话行、发送尝试
// 与命令意图，核对会话代次、设备冻结、处置状态、到期时间、命令终态、设备控制
// 版本、调度域派发权、设备当前快照（人工接管/故障/离线）与资源授权，返回本次
// 发令的最晚时间（08契约 §4、Q02 修复）。
func (s *Store) CheckCommandPermit(ctx context.Context, siteID string,
	req *rcsv1.CheckCommandPermitRequest) (*rcsv1.CheckCommandPermitReply, error) {
	deviceID := req.GetTarget().GetDeviceId()
	commandID := req.GetCommandId()
	if deviceID == "" || commandID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少设备或命令")
	}
	// D18：发令许可校验站点代次与 dispatch 门禁/生产状态（停写期拒绝新许可）。
	var err error
	if ctx, err = s.checkRequest(ctx, siteID, req.GetContext().DispatchEpoch,
		ha.OpDispatch, "device:"+deviceID); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	// D18：写入事务内复核站点代次。
	if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}

	defer func() { _ = tx.Rollback(ctx) }()

	// 1. 锁会话行：换会话与许可判定串行（同一事务内比较当前代次与冻结状态）。
	var gen int64
	var frozen bool
	var frozenReason *string
	err = tx.QueryRow(ctx,
		`SELECT session_generation, frozen, frozen_reason FROM rcs_core.device_sessions
		 WHERE device_id=$1 AND site_id=$2 FOR UPDATE`, deviceID, siteID).
		Scan(&gen, &frozen, &frozenReason)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.FailedPrecondition, "STALE_SESSION: 设备无会话登记，拒绝发令许可")
	}
	if err != nil {
		return nil, err
	}
	if gen != int64(req.GetTarget().GetSessionGeneration()) {
		return nil, status.Error(codes.FailedPrecondition,
			"STALE_SESSION: 会话代次不匹配，拒绝发令许可")
	}
	if frozen {
		reason := ""
		if frozenReason != nil {
			reason = *frozenReason
		}
		return nil, status.Errorf(codes.FailedPrecondition, "DEVICE_FROZEN: 设备已冻结等待对账（%s）", reason)
	}

	// 2. 发送尝试：归属站点与当前会话、处置态仍在可外发范围、未到期。
	var disposition, attemptSite string
	var attemptGen int64
	var expiresAt *time.Time
	var attemptRef []byte
	err = tx.QueryRow(ctx,
		`SELECT disposition, site_id, session_generation, expires_at, protocol_ref
		 FROM rcs_core.send_attempts
		 WHERE device_id=$1 AND command_id=$2 AND attempt_no=$3 FOR UPDATE`,
		deviceID, commandID, req.GetAttemptNo()).
		Scan(&disposition, &attemptSite, &attemptGen, &expiresAt, &attemptRef)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "COMMAND_NOT_FOUND: 发送尝试未登记")
	}
	if err != nil {
		return nil, err
	}
	if attemptSite != siteID {
		return nil, status.Error(codes.NotFound, "COMMAND_NOT_FOUND: 发送尝试不属于本站点")
	}
	if attemptGen != gen {
		return nil, status.Error(codes.FailedPrecondition, "STALE_SESSION: 发送尝试属于旧会话代次")
	}
	// 处置状态必须仍可外发；已拒绝/终态/结果不明不再许可（此前读出字段未使用）。
	// succeeded 表示命令已成功完成，按完成语义拒绝重发；其余关闭态走通用关闭错误。
	if disposition != "committed" && disposition != "attempted" {
		if disposition == cmdSucceeded {
			return nil, status.Error(codes.FailedPrecondition,
				"COMMAND_COMPLETED: 发送尝试处置状态 succeeded 不允许外发")
		}
		return nil, status.Errorf(codes.FailedPrecondition,
			"COMMAND_CLOSED: 发送尝试处置状态 %s 不允许外发", disposition)
	}
	if expiresAt != nil && expiresAt.Before(time.Now()) {
		return nil, status.Error(codes.FailedPrecondition,
			"COMMAND_EXPIRED: 命令已过到期时间，拒绝外发")
	}
	// 协议引用核对（R15/S3）：适配器携带计划 protocolRef 时，核心比对
	// protocolVersion/orderId/orderUpdateId/actionId/peripheralRequestId；
	// lastSequenceId 不参与比对（只用于序号审计与接管）。
	if req.GetProtocolRef() != nil && len(attemptRef) > 0 {
		var stored rcsv1.ProtocolCommandRef
		if uerr := protojson.Unmarshal(attemptRef, &stored); uerr == nil &&
			protocolRefConflict(&stored, req.GetProtocolRef()) {
			return nil, status.Error(codes.FailedPrecondition,
				"PROTOCOL_REF_CONFLICT: 计划外发的协议引用与已登记发送尝试不一致")
		}
	}

	// 3. 命令意图：必须绑定当前设备，且未进入终态（命令已结束时拒绝外发）。
	var intentDevice *string
	var intentState string
	var resultState *string
	var targetResource string
	err = tx.QueryRow(ctx,
		`SELECT device_id, state, result_state, target_resource_id FROM rcs_core.command_intents
		 WHERE command_id=$1 AND site_id=$2 FOR UPDATE`, commandID, siteID).
		Scan(&intentDevice, &intentState, &resultState, &targetResource)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "COMMAND_NOT_FOUND: 命令意图未登记")
	}
	if err != nil {
		return nil, err
	}
	if intentDevice == nil || *intentDevice != deviceID {
		return nil, status.Error(codes.FailedPrecondition, "COMMAND_DEVICE_MISMATCH: 命令意图未绑定当前设备")
	}
	if resultState != nil && commandTerminal(*resultState) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"COMMAND_COMPLETED: 命令已结束（%s），拒绝外发", *resultState)
	}
	if intentState != "committed" && intentState != "attempted" {
		return nil, status.Errorf(codes.FailedPrecondition,
			"COMMAND_COMPLETED: 命令意图状态 %s，拒绝外发", intentState)
	}

	// 4. 车辆归属与站点派发权：设备控制版本一致、所属调度域未冻结（有车辆登记时校验）。
	var storedCtl int64
	var domainState *string
	err = tx.QueryRow(ctx,
		`SELECT v.device_control_version, d.state
		 FROM rcs_core.vehicles v
		 LEFT JOIN rcs_core.scheduling_domains d ON d.domain_id=v.current_domain_id AND d.site_id=v.site_id
		 WHERE v.vehicle_id=$1 AND v.site_id=$2`, deviceID, siteID).
		Scan(&storedCtl, &domainState)
	switch {
	case err == store.ErrNoRows:
		// 未登记车辆的兼容路径：设备级校验仍生效。
	case err != nil:
		return nil, err
	default:
		if req.GetDeviceControlVersion() != uint64(storedCtl) {
			return nil, status.Errorf(codes.FailedPrecondition,
				"VERSION_CONFLICT: 设备控制版本 %d 与当前 %d 不一致",
				req.GetDeviceControlVersion(), storedCtl)
		}
		if domainState != nil && *domainState == "frozen" {
			return nil, status.Error(codes.FailedPrecondition, "DOMAIN_FROZEN: 所属调度域已冻结，拒绝外发")
		}
	}

	// 5. 当前设备快照：人工接管、故障或离线时拒绝外发（无快照的兼容路径跳过）。
	var snapMode *string
	err = tx.QueryRow(ctx,
		`SELECT snapshot->>'mode' FROM rcs_core.device_states WHERE device_id=$1 AND site_id=$2`,
		deviceID, siteID).Scan(&snapMode)
	if err != nil && err != store.ErrNoRows {
		return nil, err
	}
	if snapMode != nil {
		switch *snapMode {
		case "MANUAL":
			return nil, status.Error(codes.FailedPrecondition,
				"DEVICE_MANUAL_TAKEOVER: 车辆已人工接管，拒绝外发")
		case "FAULTED":
			return nil, status.Error(codes.FailedPrecondition, "DEVICE_FAULTED: 车辆故障，拒绝外发")
		case "OFFLINE":
			return nil, status.Error(codes.FailedPrecondition, "DEVICE_OFFLINE: 车辆离线，拒绝外发")
		}
	}

	// 6. 资源授权：命令意图绑定目标物理资源时须持有本设备有效的资源预约授权。
	if targetResource != "" {
		var active int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.resource_reservations
			 WHERE site_id=$1 AND physical_resource_id=$2 AND vehicle_id=$3
			   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED')
			   AND window_end >= now()`, siteID, targetResource, deviceID).Scan(&active); err != nil {
			return nil, err
		}
		if active == 0 {
			return nil, status.Errorf(codes.FailedPrecondition,
				"RESOURCE_AUTH_MISSING: 资源 %s 无本设备有效授权，拒绝外发", targetResource)
		}
	}

	var until *timestamppb.Timestamp
	if expiresAt != nil {
		until = timestamppb.New(*expiresAt)
	}
	// 订单上一单已确认尾序号（R1/M5）：协议引用携带 orderId 且存在序号状态行时
	// 返回 last_confirmed_seq，供适配器重启/换实例后一次性接管（空=无订单语义）。
	var lastConfirmed *uint32
	if orderID := req.GetProtocolRef().GetOrderId(); orderID != "" {
		var seq int64
		err := tx.QueryRow(ctx,
			`SELECT last_confirmed_seq FROM rcs_core.order_sequence_state
			 WHERE site_id=$1 AND device_id=$2 AND robot_order_key=$3`,
			siteID, deviceID, orderID).Scan(&seq)
		switch {
		case err == nil:
			v := uint32(seq)
			lastConfirmed = &v
		case err != store.ErrNoRows:
			return nil, err
		}
	}
	// 只读事务提交释放锁；许可结论与事务内观察到的会话/命令/资源状态一致。
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &rcsv1.CheckCommandPermitReply{
		PermittedUntil:        until,
		LastConfirmedSequence: lastConfirmed,
	}, nil
}

// commandTerminal 判断命令结果状态是否为终态（终态不再允许外发或被新证据覆盖）。
func commandTerminal(state string) bool {
	switch state {
	case cmdSucceeded, cmdFailed, cmdRejected, cmdUnknown, cmdRecovered:
		return true
	}
	return false
}

// ReportControlEvent 持久化可靠控制事件：eventId 幂等、会话代次在校验事务内
// 核对（换会话与回执写入串行）、会话内 controlSeq 单调（重复序号拒绝，缺口
// 持久冻结设备），并绑定设备/协议更新命令结果与资源实占（08契约 §4、Q02）。
func (s *Store) ReportControlEvent(ctx context.Context, siteID string,
	req *rcsv1.ReportControlEventRequest) (*rcsv1.ReportControlEventReply, error) {
	deviceID := req.GetSession().GetDeviceId()
	eventID := req.GetEventId()
	if deviceID == "" || eventID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少设备或事件 ID")
	}
	// D18：可靠控制事件属于现场观测，校验代次后只要求观测门禁（不要求生产租约）。
	var err error
	if ctx, err = s.checkRequest(ctx, siteID, req.GetContext().DispatchEpoch,
		ha.OpObservation, "device:"+deviceID); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	// D18：写入事务内复核站点代次。
	if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}

	defer func() { _ = tx.Rollback(ctx) }()

	// 会话代次校验：锁定会话行后比较；旧代次回执拒绝（旧会话消息不能推进现场状态）。
	var gen int64
	err = tx.QueryRow(ctx,
		`SELECT session_generation FROM rcs_core.device_sessions
		 WHERE device_id=$1 AND site_id=$2 FOR UPDATE`, deviceID, siteID).Scan(&gen)
	if err == store.ErrNoRows {
		gen = 0
	} else if err != nil {
		return nil, err
	}
	if uint64(gen) != req.GetSession().GetSessionGeneration() {
		return nil, status.Error(codes.FailedPrecondition, "STALE_SESSION: 旧代次回执拒绝")
	}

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

	// controlSeq 单调：同会话内必须为已确认序号 +1；缺口持久冻结设备（待对账或新会话恢复）。
	var maxSeq int64
	if err := tx.QueryRow(ctx,
		`SELECT coalesce(max(control_seq), 0) FROM rcs_core.control_events
		 WHERE device_id=$1 AND session_generation=$2`,
		deviceID, req.GetSession().GetSessionGeneration()).Scan(&maxSeq); err != nil {
		return nil, err
	}
	expected := uint64(maxSeq) + 1
	if req.GetControlSeq() == 0 {
		return nil, status.Error(codes.FailedPrecondition, "CONTROL_SEQ_GAP: 序号非法")
	}
	if req.GetControlSeq() > expected {
		// 序号缺口：持久化设备冻结（提交冻结后返回错误，后续发令许可被拒，现场证据仍可补齐）。
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.device_sessions
			 SET frozen=true, frozen_reason='CONTROL_SEQ_GAP', frozen_at=now(), updated_at=now()
			 WHERE device_id=$1 AND site_id=$2`, deviceID, siteID); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return nil, status.Error(codes.FailedPrecondition,
			"CONTROL_SEQ_GAP: 序号缺口，已冻结设备等待对账")
	}
	if req.GetControlSeq() != expected {
		return nil, status.Error(codes.FailedPrecondition, "CONTROL_SEQ_GAP: 重复序号")
	}

	// 分类处理证据。
	switch e := req.GetEvidence().(type) {
	case *rcsv1.ReportControlEventRequest_Execution:
		if err := applyExecutionEvidence(ctx, tx, siteID, deviceID, e.Execution); err != nil {
			return nil, err
		}
		// 订单序号补推/回退与执行证据同事务：重复事件按（尝试，终态结果）幂等。
		if err := applyOrderSequenceFromEvidence(ctx, tx, siteID, deviceID, e.Execution); err != nil {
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
		 (event_id, site_id, device_id, session_generation, control_seq, kind, evidence,
		  observed_at, site_epoch)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,
		         COALESCE((SELECT epoch FROM rcs_core.current_site_epoch WHERE site_id=$2),1))`,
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

// applyExecutionEvidence 按执行证据更新命令意图结果：绑定命令归属设备、核对
// 协议关联、终态只生效一次（幂等），冲突证据拒绝且不改写状态（Q02）。
func applyExecutionEvidence(ctx context.Context, tx store.Tx, siteID, deviceID string,
	ev *rcsv1.ExecutionEvidence) error {
	if ev == nil {
		return nil
	}
	result := executionResult(ev.GetState())
	if result == "" {
		return nil // 执行中/未知不改变终态
	}
	commandID := ev.GetCommandId()
	if commandID == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 执行证据缺少命令 ID")
	}
	// 锁定命令意图：必须归属当前设备（防跨设备冒用或串号推进结果）。
	var intentDevice *string
	var resultState *string
	err := tx.QueryRow(ctx,
		`SELECT device_id, result_state FROM rcs_core.command_intents
		 WHERE command_id=$1 AND site_id=$2 FOR UPDATE`, commandID, siteID).
		Scan(&intentDevice, &resultState)
	if err == store.ErrNoRows {
		return status.Error(codes.NotFound, "COMMAND_NOT_FOUND: 命令意图未登记")
	}
	if err != nil {
		return err
	}
	if intentDevice == nil || *intentDevice != deviceID {
		return status.Error(codes.FailedPrecondition,
			"COMMAND_DEVICE_MISMATCH: 执行证据与命令归属设备不一致")
	}
	// 协议关联核对：证据携带协议引用时须与最近发送尝试登记的协议引用一致。
	if ev.GetProtocolRef() != nil {
		var attemptRef []byte
		err := tx.QueryRow(ctx,
			`SELECT protocol_ref FROM rcs_core.send_attempts
			 WHERE device_id=$1 AND command_id=$2 AND site_id=$3
			 ORDER BY attempt_no DESC LIMIT 1`, deviceID, commandID, siteID).Scan(&attemptRef)
		switch {
		case err == nil && len(attemptRef) > 0:
			var stored rcsv1.ProtocolCommandRef
			if uerr := protojson.Unmarshal(attemptRef, &stored); uerr == nil &&
				protocolRefConflict(&stored, ev.GetProtocolRef()) {
				return status.Error(codes.FailedPrecondition,
					"EVIDENCE_MISMATCH: 执行证据协议引用与已登记发送尝试不一致")
			}
		case err != nil && err != store.ErrNoRows:
			return err
		}
	}
	// 终态幂等：已终态保持原结果（动作只生效一次，不被后续证据覆盖）。
	if resultState != nil && commandTerminal(*resultState) {
		return nil
	}
	// D+A：段订单（stepPartial）的段末成功只代表“本段已执行”，不得把业务步骤
	// 直接判成功——续段意图由工作者在段末证据落库后申请（否则任务会跳过目标工位的
	// 取货/放货）。序号推进仍由 applyOrderSequenceFromEvidence 按段完成。
	if result == cmdSucceeded {
		orderKey := ev.GetProtocolRef().GetOrderId()
		if orderKey == "" {
			var refRaw []byte
			if err := tx.QueryRow(ctx,
				`SELECT protocol_ref FROM rcs_core.send_attempts
				 WHERE site_id=$1 AND device_id=$2 AND command_id=$3
				 ORDER BY attempt_no DESC LIMIT 1`,
				siteID, deviceID, commandID).Scan(&refRaw); err == nil {
				var ref rcsv1.ProtocolCommandRef
				if uerr := protojson.Unmarshal(refRaw, &ref); uerr == nil {
					orderKey = ref.GetOrderId()
				}
			}
		}
		if partial, perr := orderAuthorizationPartialTx(ctx, tx, siteID, orderKey); perr == nil && partial {
			return nil
		}
		// 末段订单（非段订单）执行成功即本段完成：同一事务内确认段行，避免末段
		// 永远停在 planned（证据链缺少段确认终点）。段确认先于结果落库。
		if orderKey != "" {
			if err := confirmOrderSegmentTx(ctx, tx, siteID, orderKey); err != nil {
				return err
			}
		}
	}
	_, err = tx.Exec(ctx,
		`UPDATE rcs_core.command_intents
		 SET result_state=$4
		 WHERE command_id=$1 AND site_id=$2 AND device_id=$3
		   AND (result_state IS NULL OR result_state IN ('committed','attempted'))`,
		commandID, siteID, deviceID, result)
	return err
}

// protocolRefConflict 判断执行证据协议引用与已登记协议引用是否冲突
// （同一订单/更新号/动作/外设请求标识指向不同目标）。
func protocolRefConflict(stored, ev *rcsv1.ProtocolCommandRef) bool {
	if stored == nil || ev == nil {
		return false
	}
	// 协议版本只要求两侧都声明时一致（旧尝试可能未记录版本）。
	if stored.GetProtocolVersion() != "" && ev.GetProtocolVersion() != "" &&
		stored.GetProtocolVersion() != ev.GetProtocolVersion() {
		return true
	}
	if stored.GetOrderId() != "" || ev.GetOrderId() != "" {
		if stored.GetOrderId() != ev.GetOrderId() {
			return true
		}
		if stored.OrderUpdateId != nil && ev.OrderUpdateId != nil &&
			*stored.OrderUpdateId != *ev.OrderUpdateId {
			return true
		}
	}
	if stored.GetActionId() != "" && ev.GetActionId() != "" &&
		stored.GetActionId() != ev.GetActionId() {
		return true
	}
	if stored.GetPeripheralRequestId() != "" && ev.GetPeripheralRequestId() != "" &&
		stored.GetPeripheralRequestId() != ev.GetPeripheralRequestId() {
		return true
	}
	return false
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

// applyOccupancyEvidence 更新资源实占：比较观测时间与原授权版本（单调约束），
// 旧观测不推进；旧授权版本与当前冲突时转为未知占用保持资源保护（Q02）。
func applyOccupancyEvidence(ctx context.Context, tx store.Tx, siteID, deviceID string,
	obs *rcsv1.ResourceObservation) error {
	if obs == nil {
		return nil
	}
	if obs.GetResourceId() == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 占用证据缺少资源 ID")
	}
	occupancy := "unknown"
	switch obs.GetOccupancy() {
	case rcsv1.OccupancyState_OCCUPANCY_CLEAR:
		occupancy = "clear"
	case rcsv1.OccupancyState_OCCUPANCY_OCCUPIED:
		occupancy = "occupied"
	}
	ver := int64(0)
	if obs.AuthorizationVersion != nil {
		ver = int64(*obs.AuthorizationVersion)
	}
	observedAt := time.Now().UTC()
	if obs.GetObservedAt() != nil {
		observedAt = obs.GetObservedAt().AsTime()
	}
	var existingOcc string
	var existingVer int64
	var existingObserved time.Time
	err := tx.QueryRow(ctx,
		`SELECT occupancy, authorization_version, observed_at FROM rcs_core.device_occupancy
		 WHERE site_id=$1 AND physical_resource_id=$2 FOR UPDATE`,
		siteID, obs.GetResourceId()).Scan(&existingOcc, &existingVer, &existingObserved)
	switch {
	case err == store.ErrNoRows:
		if _, err = tx.Exec(ctx,
			`INSERT INTO rcs_core.device_occupancy
			 (site_id, physical_resource_id, device_id, occupancy, authorization_version,
			  sensor_or_source_id, observed_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			siteID, obs.GetResourceId(), deviceID, occupancy, ver,
			nullableString(obs.GetSensorOrSourceId()), observedAt); err != nil {
			return err
		}
		return markReservationEnteredTx(ctx, tx, siteID, obs.GetResourceId(), occupancy, observedAt)
	case err != nil:
		return err
	}
	// 观测时间回退：旧证据不推进实占状态（保持当前保护）。
	if !observedAt.After(existingObserved) {
		return nil
	}
	nextOcc, nextVer := occupancy, ver
	// 旧授权版本冲突：不允许用旧版本释放/降级当前保护，转为未知占用并保留较新版本。
	if ver < existingVer {
		nextOcc = "unknown"
		nextVer = existingVer
	}
	if _, err = tx.Exec(ctx,
		`UPDATE rcs_core.device_occupancy
		 SET device_id=$3, occupancy=$4, authorization_version=$5,
		     sensor_or_source_id=$6, observed_at=$7
		 WHERE site_id=$1 AND physical_resource_id=$2`,
		siteID, obs.GetResourceId(), deviceID, nextOcc, nextVer,
		nullableString(obs.GetSensorOrSourceId()), observedAt); err != nil {
		return err
	}
	return markReservationEnteredTx(ctx, tx, siteID, obs.GetResourceId(), nextOcc, observedAt)
}

// markReservationEnteredTx 在实占证据明确“已占用”时记录进入时间（R03）：
// entered_at 只写一次（首次证明进入的观测），后续 clear 不清除；离开证据比较
// 只认这个时间，不用预约创建时间。
func markReservationEnteredTx(ctx context.Context, tx store.Tx, siteID, resourceID,
	occupancy string, observedAt time.Time) error {
	if occupancy != "occupied" {
		return nil
	}
	// 与续段提交共用同一把资源父行锁（order_segment.go 对 resource_authorizations
	// 取 FOR UPDATE）：否则 READ COMMITTED 下 count(*) 的快照之后，续段申请可以插入
	// 第二条预约并提交，本次 UPDATE 仍按 count=1 写入，把进入时间记到错误任务上。
	var locked string
	if err := tx.QueryRow(ctx,
		`SELECT physical_resource_id FROM rcs_core.resource_authorizations
		 WHERE site_id=$1 AND physical_resource_id=$2 FOR UPDATE`,
		siteID, resourceID).Scan(&locked); err == store.ErrNoRows {
		// 资源未登记授权父行：无法确认容量与归属，保持 NULL（不可证明）。
		return nil
	} else if err != nil {
		return err
	}
	// 设施观测粒度是“资源”，不携带任务/车辆：只有该资源当前仅有一个活跃预约时
	// 才能唯一对应到任务，才允许写 entered_at；多活跃预约时保持 NULL（不可证明，
	// 结算按保护处理），避免把进入时间挂到别的任务上。
	_, err := tx.Exec(ctx,
		`UPDATE rcs_core.resource_reservations r
		 SET entered_at=$3, updated_at=now()
		 WHERE r.site_id=$1 AND r.physical_resource_id=$2
		   AND r.state IN ('ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND r.entered_at IS NULL
		   AND (SELECT count(*) FROM rcs_core.resource_reservations x
		        WHERE x.site_id=$1 AND x.physical_resource_id=$2
		          AND x.state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		          AND x.window_end > now()) = 1`,
		siteID, resourceID, observedAt)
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
	// D18：状态快照属于现场观测，校验代次与观测门禁（停写期仍可保存观测）。
	var err error
	if ctx, err = s.checkRequest(ctx, siteID, req.GetContext().DispatchEpoch,
		ha.OpObservation, "device:"+deviceID); err != nil {
		return nil, err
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
	// D18：写入事务内复核站点代次。
	if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
		_ = tx.Rollback(ctx)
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
	DispatchEpoch     *uint64 // 站点代次（发令许可与写入前复核）
}

// RegisterSendAttempt 登记命令发送尝试（同命令同尝试号幂等），
// 并把命令意图关联到命令与设备（传输重试复用原 commandId 与协议关联）。
func (s *Store) RegisterSendAttempt(ctx context.Context, in *SendAttemptInput) (*rcsv1.SendCommandReply, error) {
	if in.CommandID == "" || in.DeviceID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少命令或设备")
	}
	// D18：发令写入前校验站点代次与 dispatch 门禁（与 CheckCommandPermit 同源）。
	var err error
	if ctx, err = s.checkRequest(ctx, in.SiteID, in.DispatchEpoch,
		ha.OpDispatch, "device:"+in.DeviceID); err != nil {
		return nil, err
	}
	protocolRef, err := json.Marshal(in.ProtocolRef)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 协议关联编码失败: %v", err)
	}
	// R08：发令必须落在许可有效窗口内（PermittedUntil/expires_at）。窗口已过时
	// 不再登记尝试，也不得借旧窗口外发，由上层重新许可。
	if in.ExpiresAt != nil && !time.Now().Before(*in.ExpiresAt) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"PERMIT_EXPIRED: 命令 %s 的许可有效期已过，拒绝登记与外发", in.CommandID)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	// D18：写入事务内复核站点代次与生产租约。
	if err := s.recheckEpochTx(ctx, tx, in.SiteID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	if err := s.requireLeaseTx(ctx, tx, in.SiteID); err != nil {
		_ = tx.Rollback(ctx)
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
		  task_id, step_id, protocol_ref, disposition, sent_at, expires_at, site_epoch)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'committed',now(),$10,
		         COALESCE((SELECT epoch FROM rcs_core.current_site_epoch WHERE site_id=$2),1))`,
		newID(), in.SiteID, in.DeviceID, in.SessionGeneration, in.CommandID, in.AttemptNo,
		nullableString(in.TaskID), nullableString(in.StepKey), protocolRef, expiresAt); err != nil {
		return nil, err
	}
	// 命令意图关联命令与设备（许可检查与回执按 command_id 定位）。
	// R02：同时落期望终点序号，供终态判定与对账复核“车端是否真的走到终点”。
	var expectedSeq any
	if in.ProtocolRef != nil {
		if seq := in.ProtocolRef.GetExpectedLastNodeSequenceId(); seq > 0 {
			expectedSeq = int64(seq)
		}
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.command_intents
		 SET command_id=$4, device_id=$5, session_generation=$6, result_state='attempted',
		     expected_last_node_sequence_id=COALESCE($7, expected_last_node_sequence_id)
		 WHERE task_id=$1 AND step_key=$2 AND iteration=$3`,
		in.TaskID, nullableString(in.StepKey), in.StepIteration, in.CommandID,
		in.DeviceID, in.SessionGeneration, expectedSeq); err != nil {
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
