package core

// 机器人订单序号状态（R1/M6）：核心在 order_sequence_state 维护每个
// (site, device, robotOrderKey) 的计划尾序号与已确认尾序号。
//
//   - planned 只在本尝试确实可能到达车端时写入（适配器回 ATTEMPTED 或 RESULT_UNKNOWN）；
//   - confirmed 只在适配器回 ATTEMPTED，或执行证据确认订单已执行后推进一次；
//   - 确认未执行时把 planned 回退到 confirmed，允许按已确认尾序号重新编译；
//   - 幂等键为（发送尝试，终态结果）：send_attempts.disposition 只允许一次终态迁移，
//     重复回执/重复查询不会二次推进序号。

import (
	"context"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// 发送尝试处置状态（持久化于 send_attempts.disposition）。
const (
	attemptCommitted   = "committed"
	attemptAttempted   = "attempted"
	attemptUnknown     = "unknown"
	attemptRejected    = "rejected"
	attemptSucceeded   = "succeeded"
	attemptFailed      = "failed"
	attemptCanceled    = "canceled"
	attemptNotExecuted = "not_executed"
)

// SendOutcomeInput 是适配器 SendCommand 回执的持久化输入。
type SendOutcomeInput struct {
	SiteID        string
	DeviceID      string
	CommandID     string
	AttemptNo     uint32
	Disposition   rcsv1.SendCommandReply_Disposition
	RobotOrderKey string
	PlannedSeq    int
	UpdateIndex   int
}

// RecordSendOutcome 在同一事务内记录发送尝试处置并推进序号状态：
// ATTEMPTED 推进 confirmed，RESULT_UNKNOWN 只写 planned，REJECTED_BEFORE_SEND
// 不消耗序号。重复同处置返回原结果（幂等）。
func (s *Store) RecordSendOutcome(ctx context.Context, in *SendOutcomeInput) error {
	if in == nil || in.DeviceID == "" || in.CommandID == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少设备或命令")
	}
	disposition := "committed"
	switch in.Disposition {
	case rcsv1.SendCommandReply_ATTEMPTED:
		disposition = attemptAttempted
	case rcsv1.SendCommandReply_RESULT_UNKNOWN:
		disposition = attemptUnknown
	case rcsv1.SendCommandReply_REJECTED_BEFORE_SEND:
		disposition = attemptRejected
	default:
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 未知发送处置")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// 处置迁移即幂等键：只允许从初始 committed 迁移一次；若执行证据已先行
	// 写入终态（适配器同步上报），迟到的 ATTEMPTED 不得把终态回退。
	tag, err := tx.Exec(ctx,
		`UPDATE rcs_core.send_attempts SET disposition=$4
		 WHERE site_id=$1 AND device_id=$2 AND command_id=$3 AND attempt_no=$5
		   AND disposition='committed'`,
		in.SiteID, in.DeviceID, in.CommandID, disposition, in.AttemptNo)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return tx.Commit(ctx)
	}
	switch disposition {
	case attemptAttempted:
		if err := confirmOrderSequence(ctx, tx, in.SiteID, in.DeviceID,
			in.RobotOrderKey, in.PlannedSeq, in.UpdateIndex); err != nil {
			return err
		}
		// R03：订单已送达车端即授权进入生效，记录本段覆盖资源的进入时间。
		if err := markSegmentReservationsEntered(ctx, tx, in.SiteID, in.RobotOrderKey); err != nil {
			return err
		}
	case attemptUnknown:
		if err := planOrderSequence(ctx, tx, in.SiteID, in.DeviceID,
			in.RobotOrderKey, in.PlannedSeq); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// OrderSequence 是订单序号状态视图（供工作者与对账读取）。
type OrderSequence struct {
	Found        bool
	PlannedSeq   int
	ConfirmedSeq int
	UpdateIndex  int
}

// LoadOrderSequence 读取订单序号状态；不存在返回 Found=false。
func (s *Store) LoadOrderSequence(ctx context.Context, siteID, deviceID,
	robotOrderKey string) (OrderSequence, error) {
	var out OrderSequence
	if robotOrderKey == "" {
		return out, nil
	}
	var planned, confirmed, updateIndex int
	err := s.db.QueryRow(ctx,
		`SELECT last_planned_seq, last_confirmed_seq, confirmed_update_index
		 FROM rcs_core.order_sequence_state
		 WHERE site_id=$1 AND device_id=$2 AND robot_order_key=$3`,
		siteID, deviceID, robotOrderKey).Scan(&planned, &confirmed, &updateIndex)
	if err == store.ErrNoRows {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	return OrderSequence{Found: true, PlannedSeq: planned,
		ConfirmedSeq: confirmed, UpdateIndex: updateIndex}, nil
}

// LatestAttemptDisposition 返回命令最近一次发送尝试的处置（无记录返回空）。
func (s *Store) LatestAttemptDisposition(ctx context.Context, siteID, deviceID,
	commandID string) (string, error) {
	return latestAttemptDispositionTx(ctx, s.db, siteID, deviceID, commandID)
}

// latestAttemptDispositionTx 是任意查询器版本的最近发送处置读取。
func latestAttemptDispositionTx(ctx context.Context, q store.Querier, siteID, deviceID,
	commandID string) (string, error) {
	var disposition string
	err := q.QueryRow(ctx,
		`SELECT disposition FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND device_id=$2 AND command_id=$3
		 ORDER BY attempt_no DESC LIMIT 1`,
		siteID, deviceID, commandID).Scan(&disposition)
	if err == store.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return disposition, nil
}

// AttemptFailureStreak 是同一命令连续“未送达”发送尝试的统计（许可失败退避依据）。
//
// 只统计“本次尝试没有送达设备”的处置：
//   - rejected：适配器在发送前拒绝（含许可不可达、许可窗口缺失等 fail-closed 拒绝）；
//   - committed：已登记但从未拿到回执，典型是核心侧许可复核失败后中断。
//
// 边界：attempted/unknown 视为“已有结果”，不参与退避累计，连续段在此中断；空处置或
// 未识别处置（旧数据/人工写入）同样按 unknown 处理，避免脏数据让连续段永不中断、
// 退避与预算永不生效。Count 为 0 表示没有许可失败连续段；LastAt 是最近一次尝试的
// 登记时间（供指数退避比较）。
type AttemptFailureStreak struct {
	Count  int
	LastAt time.Time
}

// AttemptFailureStreak 读取命令的连续“未送达”尝试段（按尝试号倒序扫描）。
func (s *Store) AttemptFailureStreak(ctx context.Context, siteID, deviceID,
	commandID string) (AttemptFailureStreak, error) {
	var out AttemptFailureStreak
	if commandID == "" {
		return out, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT disposition, sent_at FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND device_id=$2 AND command_id=$3
		 ORDER BY attempt_no DESC`, siteID, deviceID, commandID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var disposition string
		var sentAt time.Time
		if err := rows.Scan(&disposition, &sentAt); err != nil {
			return out, err
		}
		if out.Count == 0 {
			out.LastAt = sentAt
		}
		switch trimDisposition(disposition) {
		case attemptRejected, attemptCommitted:
			out.Count++
			continue
		case attemptAttempted, attemptUnknown, attemptSucceeded, attemptFailed,
			attemptCanceled, attemptNotExecuted, "":
			// 已有结果（unknown/空处置按已有结果处理）：连续段到此为止。
			return out, rows.Err()
		default:
			// 未识别处置按 unknown 处理，不得让退避/预算因脏数据失效。
			return out, rows.Err()
		}
	}
	return out, rows.Err()
}

// ApplyQueryEvidence 把 QueryExecution 证据落库：终态结果更新命令意图，并按
// （发送尝试，终态结果）幂等推进或回退订单序号。非终态证据不做任何写入。
func (s *Store) ApplyQueryEvidence(ctx context.Context, siteID, deviceID string,
	ev *rcsv1.ExecutionEvidence) error {
	if ev == nil || executionResult(ev.GetState()) == "" {
		return nil
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// R08：旧代次/旧租约不得推进语义（零业务写），旧证据只作诊断。
	if err := s.commitFenceTx(ctx, tx, siteID, commitOpIntentResult); err != nil {
		return err
	}
	if err := applyExecutionEvidence(ctx, tx, siteID, deviceID, ev); err != nil {
		return err
	}
	if err := applyOrderSequenceFromEvidence(ctx, tx, siteID, deviceID, ev); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// planOrderSequence 单调写入计划尾序号（不推进 confirmed）。
func planOrderSequence(ctx context.Context, q store.Querier, siteID, deviceID,
	robotOrderKey string, planned int) error {
	if robotOrderKey == "" || planned < 0 {
		return nil
	}
	_, err := q.Exec(ctx,
		`INSERT INTO rcs_core.order_sequence_state
		 (site_id, device_id, robot_order_key, last_planned_seq, last_confirmed_seq,
		  confirmed_update_index, updated_at)
		 VALUES ($1,$2,$3,$4,0,0,now())
		 ON CONFLICT (site_id, device_id, robot_order_key) DO UPDATE
		 SET last_planned_seq=GREATEST(order_sequence_state.last_planned_seq, EXCLUDED.last_planned_seq),
		     updated_at=now()`,
		siteID, deviceID, robotOrderKey, planned)
	return err
}

// confirmOrderSequence 单调推进计划与已确认尾序号，并记录已确认更新号。
func confirmOrderSequence(ctx context.Context, q store.Querier, siteID, deviceID,
	robotOrderKey string, planned, updateIndex int) error {
	if robotOrderKey == "" || planned < 0 {
		return nil
	}
	_, err := q.Exec(ctx,
		`INSERT INTO rcs_core.order_sequence_state
		 (site_id, device_id, robot_order_key, last_planned_seq, last_confirmed_seq,
		  confirmed_update_index, updated_at)
		 VALUES ($1,$2,$3,$4,$4,$5,now())
		 ON CONFLICT (site_id, device_id, robot_order_key) DO UPDATE
		 SET last_planned_seq=GREATEST(order_sequence_state.last_planned_seq, EXCLUDED.last_planned_seq),
		     last_confirmed_seq=GREATEST(order_sequence_state.last_confirmed_seq, EXCLUDED.last_confirmed_seq),
		     confirmed_update_index=GREATEST(order_sequence_state.confirmed_update_index, EXCLUDED.confirmed_update_index),
		     updated_at=now()`,
		siteID, deviceID, robotOrderKey, planned, updateIndex)
	return err
}

// applyOrderSequenceFromEvidence 按执行证据推进或回退订单序号：已执行（成功/
// 失败/取消）补推 confirmed 一次；确认未执行（含车端拒绝）回退 planned 到
// confirmed。终态迁移写 send_attempts.disposition，重复证据不再改变序号。
func applyOrderSequenceFromEvidence(ctx context.Context, q store.Querier,
	siteID, deviceID string, ev *rcsv1.ExecutionEvidence) error {
	commandID := ev.GetCommandId()
	orderID := ev.GetProtocolRef().GetOrderId()
	if commandID == "" || orderID == "" {
		return nil // 无订单语义的证据不参与序号状态
	}
	target, executed, ok := evidenceAttemptDisposition(ev.GetState())
	if !ok {
		return nil
	}
	var attemptNo int64
	var planned, updateIndex int
	var refRaw []byte
	err := q.QueryRow(ctx,
		`SELECT attempt_no, protocol_ref FROM rcs_core.send_attempts
		 WHERE site_id=$1 AND device_id=$2 AND command_id=$3
		 ORDER BY attempt_no DESC LIMIT 1`,
		siteID, deviceID, commandID).Scan(&attemptNo, &refRaw)
	if err == store.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var stored rcsv1.ProtocolCommandRef
	if uerr := protojson.Unmarshal(refRaw, &stored); uerr == nil {
		if stored.LastSequenceId != nil {
			planned = int(*stored.LastSequenceId)
		}
		if stored.OrderUpdateId != nil {
			updateIndex = int(*stored.OrderUpdateId)
		}
	}
	// 幂等键（尝试，终态结果）：同尝试已是该终态时不再推进。
	tag, err := q.Exec(ctx,
		`UPDATE rcs_core.send_attempts SET disposition=$4
		 WHERE site_id=$1 AND device_id=$2 AND command_id=$3 AND attempt_no=$5
		   AND disposition IN ('committed','attempted','unknown')`,
		siteID, deviceID, commandID, target, attemptNo)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	if executed {
		return confirmOrderSequence(ctx, q, siteID, deviceID, orderID, planned, updateIndex)
	}
	// 确认未执行：把计划尾序号回退到已确认值，允许按权威序号重新编译下发。
	_, err = q.Exec(ctx,
		`UPDATE rcs_core.order_sequence_state
		 SET last_planned_seq=last_confirmed_seq, updated_at=now()
		 WHERE site_id=$1 AND device_id=$2 AND robot_order_key=$3`,
		siteID, deviceID, orderID)
	return err
}

// evidenceAttemptDisposition 把执行状态映射为发送尝试终态与是否已执行。
func evidenceAttemptDisposition(state rcsv1.ExecutionState) (string, bool, bool) {
	switch state {
	case rcsv1.ExecutionState_EXECUTION_SUCCEEDED:
		return attemptSucceeded, true, true
	case rcsv1.ExecutionState_EXECUTION_FAILED:
		return attemptFailed, true, true
	case rcsv1.ExecutionState_EXECUTION_CANCELED:
		return attemptCanceled, true, true
	case rcsv1.ExecutionState_EXECUTION_CONFIRMED_NOT_EXECUTED,
		rcsv1.ExecutionState_EXECUTION_REJECTED:
		return attemptNotExecuted, false, true
	default:
		return "", false, false
	}
}

// isExecutedState 判断执行状态是否证明订单已在车端执行（含失败/取消）。
func isExecutedState(state rcsv1.ExecutionState) bool {
	switch state {
	case rcsv1.ExecutionState_EXECUTION_SUCCEEDED,
		rcsv1.ExecutionState_EXECUTION_FAILED,
		rcsv1.ExecutionState_EXECUTION_CANCELED:
		return true
	}
	return false
}

// isNotExecutedState 判断执行状态是否证明订单未执行（确认未执行或车端拒绝）。
func isNotExecutedState(state rcsv1.ExecutionState) bool {
	switch state {
	case rcsv1.ExecutionState_EXECUTION_CONFIRMED_NOT_EXECUTED,
		rcsv1.ExecutionState_EXECUTION_REJECTED:
		return true
	}
	return false
}

// trimDisposition 统一处置字符串（诊断日志与断言用）。
func trimDisposition(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}
