package core

// Lua 流程提交（D10）：检查点、步骤与命令意图同事务提交，稳定步骤键防重复
// 动作，运行器重启后按原键复用已提交结果（05智能充电算法插件与Lua.md §3、
// 08服务间接口契约.md §6）。核心在事务外取意图（rcs-lua 求值），提交时复核
// 任务版本、检查点版本与步骤幂等。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// WorkflowStepCommit 是一次检查点/步骤/命令意图提交的输入。
type WorkflowStepCommit struct {
	TaskID                    string
	ExpectedTaskVersion       uint64
	Workflow                  *rcsv1.WorkflowRef
	EvaluationID              string
	InputsDigest              string
	ExpectedCheckpointVersion uint64
	ConfirmedEvents           []*rcsv1.WorkflowEvent
	Reply                     *rcsv1.EvaluateNextStepReply // 步骤、下一检查点与意图
}

// WorkflowStepResult 是提交结果：AlreadyCommitted 表示步骤已存在（幂等重放），
// 不产生新的命令意图（恢复后已提交动作只生效一次）。
type WorkflowStepResult struct {
	CheckpointVersion uint64
	AlreadyCommitted  bool
}

// CommitWorkflowStep 事务内提交检查点、步骤与命令意图。
//
// 语义（08契约 §6）：
//   - 任务版本不匹配 → VERSION_CONFLICT；
//   - 检查点版本不匹配（旧求值响应无法覆盖新检查点）→ CHECKPOINT_CONFLICT；
//   - 稳定步骤键已存在且意图相同 → 幂等重放（不写库，动作不重复）；
//   - 稳定步骤键已存在且意图不同 → IDEMPOTENCY_CONFLICT；
//   - 新步骤：检查点版本 +1，步骤、等待记录与命令意图同事务写入。
func (s *Store) CommitWorkflowStep(ctx context.Context, siteID string,
	in *WorkflowStepCommit) (*WorkflowStepResult, error) {
	// 提交前校验与编码（纯函数，可独立验证）。
	intentJSON, checkpointJSON, eventsJSON, err := workflowCommitPayload(in)
	if err != nil {
		return nil, err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 1. 锁任务行并复核任务版本（调度链路上任务状态所有者是核心）。
	var taskVersion int64
	if err := tx.QueryRow(ctx,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2 FOR UPDATE`,
		in.TaskID, siteID).Scan(&taskVersion); err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "TASK_NOT_FOUND")
	} else if err != nil {
		return nil, err
	}
	if uint64(taskVersion) != in.ExpectedTaskVersion {
		return nil, status.Error(codes.FailedPrecondition,
			"VERSION_CONFLICT: 任务版本已推进，本次提交失效")
	}

	// 2. 读当前检查点（无行视为版本 0，首次提交）。
	var cpVersion int64
	var waitEvent, waitSubject *string
	var waitUntil *time.Time
	err = tx.QueryRow(ctx,
		`SELECT checkpoint_version, wait_event_type, wait_subject_id, wait_until
		 FROM rcs_core.workflow_checkpoints WHERE task_id=$1 FOR UPDATE`, in.TaskID).
		Scan(&cpVersion, &waitEvent, &waitSubject, &waitUntil)
	switch {
	case err == nil:
	case err == store.ErrNoRows:
		cpVersion = 0
	default:
		return nil, err
	}

	// 3. 检查点版本比较：旧求值响应无法覆盖新检查点。
	if uint64(cpVersion) != in.ExpectedCheckpointVersion {
		return nil, status.Error(codes.FailedPrecondition,
			"CHECKPOINT_CONFLICT: 检查点已推进，旧求值响应丢弃")
	}

	// 4. 稳定步骤键幂等检查：同键同意图幂等重放，异意图冲突。
	var existingIntent []byte
	err = tx.QueryRow(ctx,
		`SELECT intent FROM rcs_core.workflow_steps
		 WHERE task_id=$1 AND step_key=$2 AND iteration=$3`,
		in.TaskID, stepOf(in).GetKey(), stepOf(in).GetIteration()).Scan(&existingIntent)
	switch {
	case err == nil:
		if !bytesEqualNormalized(existingIntent, intentJSON) {
			return nil, status.Error(codes.AlreadyExists,
				"IDEMPOTENCY_CONFLICT: 重复步骤键产生不同意图，无法再次产生既有设备动作")
		}
		// 幂等重放：复用已提交步骤，检查点与命令意图保持不变（动作只生效一次）。
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return &WorkflowStepResult{CheckpointVersion: uint64(cpVersion), AlreadyCommitted: true}, nil
	case err == store.ErrNoRows:
	default:
		return nil, err
	}

	// 5. 等待记录：wait 意图的匹配条件与期限随检查点落库（重启恢复等待）。
	waitFields, err := waitFields(in.Reply.GetWait())
	if err != nil {
		return nil, err
	}
	nextVersion := cpVersion + 1
	if err := upsertWorkflowCheckpoint(ctx, tx, in, siteID, nextVersion,
		checkpointJSON, eventsJSON, waitFields); err != nil {
		return nil, err
	}

	// 6. 写入已提交步骤。
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.workflow_steps (task_id, step_key, iteration, intent)
		 VALUES ($1,$2,$3,$4)`,
		in.TaskID, stepOf(in).GetKey(), stepOf(in).GetIteration(), intentJSON); err != nil {
		return nil, err
	}

	// 7. 命令意图：动作步骤（含补偿）产生待执行命令，与检查点同事务提交。
	if action := in.Reply.GetAction(); action != nil {
		if err := insertWorkflowCommandIntent(ctx, tx, in, siteID, action); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &WorkflowStepResult{CheckpointVersion: uint64(nextVersion), AlreadyCommitted: false}, nil
}

// stepOf 返回求值响应的步骤键（调用前已校验非空）。
func stepOf(in *WorkflowStepCommit) *rcsv1.StepKey {
	return in.Reply.GetStep()
}

// workflowCommitPayload 校验提交输入并编码意图/检查点/事件（幂等比较用的
// 规范化 JSON；纯函数，不触库，可独立单测）。
func workflowCommitPayload(in *WorkflowStepCommit) (intentJSON, checkpointJSON, eventsJSON []byte, err error) {
	step := in.Reply.GetStep()
	if in.TaskID == "" || in.Reply == nil || step == nil ||
		step.GetKey() == "" || in.Workflow == nil || in.Workflow.GetWorkflowId() == "" {
		return nil, nil, nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少任务、工作流或步骤")
	}
	intentJSON, err = encodeIntent(in.Reply)
	if err != nil {
		return nil, nil, nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 意图编码失败: %v", err)
	}
	checkpointJSON, err = protojson.Marshal(in.Reply.GetNextCheckpoint())
	if err != nil {
		return nil, nil, nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 检查点编码失败: %v", err)
	}
	eventsJSON, err = encodeEvents(in.ConfirmedEvents)
	if err != nil {
		return nil, nil, nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 事件编码失败: %v", err)
	}
	return intentJSON, checkpointJSON, eventsJSON, nil
}

// upsertWorkflowCheckpoint 写入下一版本检查点（首次插入、后续更新；与步骤/意图
// 同事务，由调用方持有事务所有权）。
func upsertWorkflowCheckpoint(ctx context.Context, tx store.Tx, in *WorkflowStepCommit,
	siteID string, nextVersion int64, checkpointJSON, eventsJSON []byte,
	waitFields waitFieldsResult) error {
	if nextVersion == 1 {
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_core.workflow_checkpoints
			 (task_id, site_id, workflow_id, workflow_revision, runtime_abi,
			  checkpoint_version, evaluation_id, inputs_digest, checkpoint, confirmed_events,
			  wait_event_type, wait_subject_id, wait_until)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
			in.TaskID, siteID, in.Workflow.GetWorkflowId(), in.Workflow.GetWorkflowRevision(),
			in.Workflow.GetRuntimeAbi(), nextVersion, in.EvaluationID, in.InputsDigest,
			checkpointJSON, eventsJSON, waitFields.eventType, waitFields.subjectID,
			waitFields.waitUntil); err != nil {
			return err
		}
		return nil
	}
	if _, err := tx.Exec(ctx,
		`UPDATE rcs_core.workflow_checkpoints
		 SET checkpoint_version=$3, evaluation_id=$4, inputs_digest=$5, checkpoint=$6,
		     confirmed_events=$7, wait_event_type=$8, wait_subject_id=$9, wait_until=$10,
		     updated_at=now()
		 WHERE task_id=$1 AND site_id=$2`,
		in.TaskID, siteID, nextVersion, in.EvaluationID, in.InputsDigest,
		checkpointJSON, eventsJSON, waitFields.eventType, waitFields.subjectID,
		waitFields.waitUntil); err != nil {
		return err
	}
	return nil
}

// insertWorkflowCommandIntent 写入动作步骤的命令意图（含补偿引用，state=committed；
// 与检查点同事务，由调用方持有事务所有权）。
func insertWorkflowCommandIntent(ctx context.Context, tx store.Tx, in *WorkflowStepCommit,
	siteID string, action *rcsv1.WorkflowActionIntent) error {
	compensates := ""
	if action.GetCompensatesStepId() != "" {
		compensates = action.GetCompensatesStepId()
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.command_intents
		 (intent_id, site_id, task_id, step_key, iteration, action_type,
		  target_resource_id, parameter_schema_id, parameters, compensates_step_id, state,
		  dispatch_epoch)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'committed',
		         COALESCE((SELECT dispatch_epoch FROM rcs_core.site_epochs WHERE site_id=$2),1))`,
		newID(), siteID, in.TaskID, stepOf(in).GetKey(), stepOf(in).GetIteration(),
		action.GetActionType(), action.GetTargetResourceId(),
		nullableString(action.GetParameterSchemaId()),
		mustJSON(action.GetParameters()), compensates); err != nil {
		return err
	}
	return nil
}

// ---------- 恢复查询 ----------

// WorkflowStepView 是已提交步骤视图（恢复重放时与新的求值结果比较）。
type WorkflowStepView struct {
	StepKey   string
	Iteration uint32
	Intent    []byte // 规范化意图 JSON（与 encodeIntent 相同格式）
}

// WorkflowState 是任务当前流程状态（运行器重启恢复入口）。
type WorkflowState struct {
	Workflow          *rcsv1.WorkflowRef
	TaskVersion       uint64
	CheckpointVersion uint64
	EvaluationID      string
	InputsDigest      string
	Checkpoint        *structpb.Struct
	ConfirmedEvents   []*rcsv1.WorkflowEvent
	Wait              *rcsv1.WorkflowWaitIntent
	Steps             []*WorkflowStepView
}

// GetWorkflowState 读取任务当前检查点与已提交步骤（05 §3 恢复：以持久化检查点
// 重新求取下一步，按原键复用步骤结果）。
func (s *Store) GetWorkflowState(ctx context.Context, siteID, taskID string) (*WorkflowState, error) {
	var workflowID, revision, abi, evalID, digest, checkpointRaw, eventsRaw string
	var cpVersion int64
	var waitEvent, waitSubject *string
	var waitUntil *time.Time
	err := s.db.QueryRow(ctx,
		`SELECT workflow_id, workflow_revision, runtime_abi, checkpoint_version, evaluation_id,
		         inputs_digest, checkpoint, confirmed_events, wait_event_type, wait_subject_id, wait_until
		 FROM rcs_core.workflow_checkpoints WHERE task_id=$1 AND site_id=$2`,
		taskID, siteID).
		Scan(&workflowID, &revision, &abi, &cpVersion, &evalID, &digest,
			&checkpointRaw, &eventsRaw, &waitEvent, &waitSubject, &waitUntil)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "WORKFLOW_NOT_STARTED")
	}
	if err != nil {
		return nil, err
	}
	st := &WorkflowState{
		Workflow: &rcsv1.WorkflowRef{
			WorkflowId: workflowID, WorkflowRevision: revision, RuntimeAbi: abi,
		},
		CheckpointVersion: uint64(cpVersion),
		EvaluationID:      evalID,
		InputsDigest:      digest,
	}
	cp := &structpb.Struct{}
	if err := protojson.Unmarshal([]byte(checkpointRaw), cp); err == nil {
		st.Checkpoint = cp
	}
	events, err := decodeEvents([]byte(eventsRaw))
	if err == nil {
		st.ConfirmedEvents = events
	}
	if waitEvent != nil && *waitEvent != "" {
		wait := &rcsv1.WorkflowWaitIntent{EventType: *waitEvent}
		if waitSubject != nil {
			wait.SubjectId = *waitSubject
		}
		if waitUntil != nil {
			wait.WaitUntil = timestamppb.New(*waitUntil)
		}
		st.Wait = wait
	}

	rows, err := s.db.Query(ctx,
		`SELECT step_key, iteration, intent FROM rcs_core.workflow_steps
		 WHERE task_id=$1 ORDER BY committed_at, step_key`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var iteration int
		var intent []byte
		if err := rows.Scan(&key, &iteration, &intent); err != nil {
			return nil, err
		}
		st.Steps = append(st.Steps, &WorkflowStepView{
			StepKey: key, Iteration: uint32(iteration), Intent: intent,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 任务版本一并返回（恢复求值用 expectedTaskVersion）。
	var taskVersion int64
	if err := s.db.QueryRow(ctx,
		`SELECT task_version FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, siteID).Scan(&taskVersion); err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "TASK_NOT_FOUND")
	} else if err != nil {
		return nil, err
	}
	st.TaskVersion = uint64(taskVersion)
	return st, nil
}

// ---------- 输入摘要与编码 ----------

// WorkflowInputsDigest 计算求值输入的规范化摘要：输入、已确认事件与回放种子，
// 供检查点记录输入指纹（输入变化时核心以新求值 ID 重新求值）。
func WorkflowInputsDigest(inputs *structpb.Struct, events []*rcsv1.WorkflowEvent,
	seed uint64, versions *rcsv1.VersionSet) (string, error) {
	payload := map[string]any{"replaySeed": seed}
	if inputs != nil {
		payload["inputs"] = inputs.AsMap()
	}
	if versions != nil {
		payload["versions"] = versionsAsMap(versions)
	}
	arr := make([]map[string]any, 0, len(events))
	for _, e := range events {
		row := map[string]any{
			"eventId": e.GetEventId(), "eventType": e.GetEventType(),
			"subjectId": e.GetSubjectId(),
		}
		if e.GetPayload() != nil {
			row["payload"] = e.GetPayload().AsMap()
		}
		arr = append(arr, row)
	}
	payload["events"] = arr
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// versionsAsMap 把版本组合转为确定性映射。
func versionsAsMap(v *rcsv1.VersionSet) map[string]any {
	return map[string]any{
		"releaseId": v.GetReleaseId(), "mapRevision": v.GetMapRevision(),
		"domainRevision": v.GetDomainRevision(), "deviceProfileRevision": v.GetDeviceProfileRevision(),
		"workflowRevision": v.GetWorkflowRevision(), "policyRevision": v.GetPolicyRevision(),
	}
}

// encodeIntent 把求值响应编码为规范化意图 JSON（幂等比较：字段顺序无关）。
func encodeIntent(reply *rcsv1.EvaluateNextStepReply) ([]byte, error) {
	m := map[string]any{
		"step": map[string]any{
			"key": reply.GetStep().GetKey(), "iteration": reply.GetStep().GetIteration(),
		},
	}
	switch {
	case reply.GetAction() != nil:
		a := reply.GetAction()
		am := map[string]any{
			"actionType": a.GetActionType(), "targetResourceId": a.GetTargetResourceId(),
			"parameterSchemaId": a.GetParameterSchemaId(),
		}
		if a.GetParameters() != nil {
			am["parameters"] = a.GetParameters().AsMap()
		}
		if a.GetCompensatesStepId() != "" {
			am["compensatesStepId"] = a.GetCompensatesStepId()
		}
		m["action"] = am
	case reply.GetReserve() != nil:
		rv := reply.GetReserve()
		rm := map[string]any{"resourceIds": rv.GetResourceIds()}
		if rv.GetWaitUntil() != nil {
			rm["waitUntil"] = rv.GetWaitUntil().AsTime().Format(time.RFC3339)
		}
		m["reserve"] = rm
	case reply.GetWait() != nil:
		w := reply.GetWait()
		wm := map[string]any{"eventType": w.GetEventType(), "subjectId": w.GetSubjectId()}
		if w.GetWaitUntil() != nil {
			wm["waitUntil"] = w.GetWaitUntil().AsTime().Format(time.RFC3339)
		}
		m["wait"] = wm
	case reply.GetComplete() != nil:
		c := reply.GetComplete()
		cm := map[string]any{"succeeded": c.GetSucceeded()}
		if c.GetReason() != nil {
			cm["reason"] = map[string]any{
				"code": c.GetReason().GetCode(), "subject": c.GetReason().GetSubject(),
				"message": c.GetReason().GetMessage(),
			}
		}
		m["complete"] = cm
	}
	return json.Marshal(m)
}

// bytesEqualNormalized 规范化 JSON 幂等比较（与 activation 的 normalizeJSON 相同语义）。
func bytesEqualNormalized(a, b []byte) bool {
	return string(normalizeJSON(a)) == string(normalizeJSON(b))
}

// encodeEvents 把已确认事件编码为 JSON 数组。
func encodeEvents(events []*rcsv1.WorkflowEvent) ([]byte, error) {
	arr := make([]map[string]any, 0, len(events))
	for _, e := range events {
		row := map[string]any{
			"eventId": e.GetEventId(), "eventType": e.GetEventType(),
			"subjectId": e.GetSubjectId(),
		}
		if e.GetPayload() != nil {
			row["payload"] = e.GetPayload().AsMap()
		}
		arr = append(arr, row)
	}
	return json.Marshal(arr)
}

// decodeEvents 把 JSON 数组解码为事件列表。
func decodeEvents(raw []byte) ([]*rcsv1.WorkflowEvent, error) {
	var arr []struct {
		EventID   string         `json:"eventId"`
		EventType string         `json:"eventType"`
		SubjectID string         `json:"subjectId"`
		Payload   map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil, err
	}
	out := make([]*rcsv1.WorkflowEvent, 0, len(arr))
	for _, r := range arr {
		e := &rcsv1.WorkflowEvent{EventId: r.EventID, EventType: r.EventType, SubjectId: r.SubjectID}
		if r.Payload != nil {
			if s, err := structpb.NewStruct(r.Payload); err == nil {
				e.Payload = s
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// waitFields 提取 wait 意图的等待记录（其他意图清空等待）。
type waitFieldsResult struct {
	eventType *string
	subjectID *string
	waitUntil *time.Time
}

func waitFields(wait *rcsv1.WorkflowWaitIntent) (waitFieldsResult, error) {
	if wait == nil {
		return waitFieldsResult{}, nil
	}
	if wait.GetEventType() == "" {
		return waitFieldsResult{}, status.Error(codes.InvalidArgument,
			"INVALID_REQUEST: wait 意图缺少 eventType")
	}
	et, sid := wait.GetEventType(), wait.GetSubjectId()
	var until *time.Time
	if wait.GetWaitUntil() != nil {
		t := wait.GetWaitUntil().AsTime()
		until = &t
	}
	return waitFieldsResult{
		eventType: &et, subjectID: nullableStringPtr(sid), waitUntil: until,
	}, nil
}

// nullableStringPtr 空字符串转为 nil 指针（可空列）。
func nullableStringPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// mustJSON 把 Struct 编码为 JSON 字节（调用前已校验，编码失败视内部错误）。
func mustJSON(s *structpb.Struct) []byte {
	if s == nil {
		return []byte("{}")
	}
	b, err := json.Marshal(s.AsMap())
	if err != nil {
		return []byte("{}")
	}
	return b
}
