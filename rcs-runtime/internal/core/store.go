package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"rcs.local/runtime/internal/core/policy"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
	"rcs.local/runtime/internal/store/postgres"
)

// Store 是 rcs-core 的执行存储：任务、批次、操作、交接、Outbox 与激活。
// 任务状态更新与对应 Outbox 事件在同一事务提交（02任务模型 §4）；
// 数据库访问经适配层接口（D03-1），不依赖具体驱动类型。
// policyReg 是 D15 策略注册表（配置校验用，调度器启动装配后注入）。
// repo 是执行域领域仓储（Q10 方言入引擎）：受理/回传/资源/制品的代表性
// 查询由适配器承载，业务层不持有 SQL。
type Store struct {
	db        store.DB
	repo      store.Repository
	policyReg *policy.Registry
	// ha 是 D18 双机接管门禁运行时（未启用 HA 的兼容部署为 nil）。
	ha *HAGuard
	// 代次强制策略缺省（RCS_EPOCH_MODE / RCS_EPOCH_ENFORCE_SITES）；
	// 数据库中的站点策略优先于这里的缺省值。
	epochPolicyMode   string
	epochEnforceSites map[string]bool
	// capacityMutexMode 是 D14 设施容量互斥灰度（RCS_CAPACITY_MUTEX_MODE，
	// 零值即 observe）；auditAt 按 (站点/资源) 限频 observe 审计。
	capacityMutexMode    CapacityMutexMode
	capacityMutexAuditMu sync.Mutex
	capacityMutexAuditAt map[string]time.Time
	// controlMode 是 D23 在途控制开关（默认 off：ControlTask 保持 V1.1 语义、
	// 不写 0033 新列与新表，既有回归零差异）。
	controlMode ControlMode
	// allowReassignWithCargo 是“落货后改派”站点开关（默认关：已在货腿禁止改派）。
	allowReassignWithCargo bool
	// 等待图货物持有维度模式（RCS_WAITGRAPH_CARGO_MODE，默认 off）：
	// 零值即 off，ResolveDeadlocks 走 V1.1 原 SQL 与原分支。
	waitGraphCargoMode WaitGraphCargoMode
	// freezeTimeout 是 N04 接管冻结窗口（RCS_N04_TAKEOVER_FREEZE_TIMEOUT，
	// 零值按默认 600 s）：FORCED 工单建单即冻结整任务派发，超时自动解冻。
	freezeTimeout time.Duration
	// forcedRecoveryOff 是 N04 强制恢复站点开关的反向存储（RCS_N04_FORCED_RECOVERY，
	// 默认关闭为 false 即开启）：本批只保留判定入口，动作码由第二批实现。
	forcedRecoveryOff bool
}

// NewStore 建立 PostgreSQL 连接池并返回存储（兼容既有调用，D03-1 前行为不变）。
func NewStore(ctx context.Context, url string) (*Store, error) {
	adapter, err := postgres.Open(ctx, url)
	if err != nil {
		return nil, err
	}
	return NewStoreWithDB(adapter), nil
}

// NewStoreWithDB 用适配层数据库连接构造存储（驱动由调用方按配置选择）。
// 适配器必须同时实现领域仓储接口（Q10：SQL 方言在适配器内承载）。
func NewStoreWithDB(db store.DB) *Store {
	repo, ok := db.(store.Repository)
	if !ok {
		panic("数据库适配器未实现 store.Repository（Q10 领域仓储契约）")
	}
	return &Store{db: db, repo: repo}
}

// Close 关闭数据库连接。
func (s *Store) Close() { s.db.Close() }

// newID 生成内部稳定 ID（任务、批次、操作、事件）。
func newID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand 失败属运行环境异常
	}
	return hex.EncodeToString(b)
}

// nullableString 把空字符串转为 SQL NULL，供可空列写入。
func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ---------- 受理 ----------

// SubmitTask 受理单任务：同键同参返回已有，同键异参业务冲突。
// 受理审计与业务同事务（Q04 关键审计可靠，requestID 为调用方追踪 ID）。
// Q07 并发首次受理：唯一约束竞争失败后回滚并以新事务重读，进入幂等分支，
// 不再向上抛裸数据库错误。
func (s *Store) SubmitTask(ctx context.Context, siteID, sourceID, requestID string,
	task *rcsv1.TaskSpec) (*rcsv1.SubmitTaskReply, error) {
	if err := validateTask(task); err != nil {
		return nil, err
	}
	digest, err := requestDigest(task)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: %v", err)
	}

	for attempt := 0; attempt < 2; attempt++ {
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return nil, err
		}
		// D18：关键写入前在同一事务内复核站点代次与生产租约。
		if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		if err := s.requireLeaseTx(ctx, tx, siteID); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}

		// 幂等受理：同键行加锁后比对摘要（仓储承载 SQL，Q10）。
		existing, found, err := s.repo.LockTaskByExternal(ctx, tx, siteID, sourceID, task.GetExternalTaskId())
		if err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		if found {
			if existing.Digest != digest {
				_ = tx.Rollback(ctx)
				return nil, status.Error(codes.AlreadyExists, "IDEMPOTENCY_CONFLICT: 同键异参")
			}
			if err := tx.Commit(ctx); err != nil {
				return nil, err
			}
			return &rcsv1.SubmitTaskReply{
				Disposition: rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED,
				Task:        taskView(mapTaskRow(existing)),
			}, nil
		}

		state := int32(rcsv1.TaskState_TASK_ACCEPTED)
		taskID := newID()
		// 新任务锁定当前激活版本（03统一资源交通与地图.md §5，受理事务内读取）；
		// Q07 区分无版本与查询失败：无版本返回空，查询失败整体拒绝。
		activationID, err := s.repo.CurrentActivation(ctx, tx, siteID)
		if err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		// 新任务固定当前策略版本组合（D15 热加载：受理后保持原版本）。
		policyRevision, err := currentPolicyRevision(ctx, tx, siteID)
		if err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		if len(task.GetDependencies()) > 0 {
			// 单任务依赖校验：前驱同站点且无环；有依赖的任务进入等待依赖态。
			graph, err := resolveDependencies(ctx, tx, siteID, []*rcsv1.TaskSpec{task},
				map[string]string{task.GetExternalTaskId(): taskID})
			if err != nil {
				_ = tx.Rollback(ctx)
				return nil, err
			}
			if len(graph[taskID]) > 0 {
				state = int32(rcsv1.TaskState_TASK_WAITING_DEPENDENCY)
			}
		}
		if err := s.insertTask(ctx, tx, siteID, sourceID, task, taskID, state, digest, activationID, policyRevision); err != nil {
			// 并发首次受理竞争：另一事务已提交同键（唯一约束命中），回滚后重读
			// 进入同参重放或异参冲突分支。
			_ = tx.Rollback(ctx)
			if attempt == 0 && store.Classify(err) == store.ErrClassUnique {
				continue
			}
			return nil, err
		}
		if err := s.insertDependencies(ctx, tx, taskID, task.GetDependencies()); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		if err := s.writeTaskEvent(ctx, tx, siteID, siteID, sourceID, taskID, task.GetExternalTaskId(),
			1, admittedWmsStatus(task)); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		// 受理审计与业务同事务：业务提交则审计必在（审计失败整体回滚）。
		if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
			RequestId: requestID, PrincipalId: sourceID, Action: "task.submit",
			ObjectKey: task.GetExternalTaskId(), Result: auditResultOK,
		}); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			// Q10 提交应答中断（连接类错误、服务器可能已提交）：重查确认——
			// 已提交则下一轮进入同参重放，未提交则重试受理，不直接失败。
			if errors.Is(err, store.ErrCommitUnknown) && attempt == 0 {
				continue
			}
			return nil, err
		}
		return &rcsv1.SubmitTaskReply{
			Disposition: rcsv1.SubmissionDisposition_SUBMISSION_CREATED,
			Task: &rcsv1.TaskView{
				TaskId:         taskID,
				ExternalTaskId: task.GetExternalTaskId(),
				TaskVersion:    1,
				State:          rcsv1.TaskState(state),
				UpdatedAt:      timestamppb.Now(),
				WmsStatus:      &rcsv1.WmsTaskStatus{State: rcsv1.WmsTaskStatus_WAIT},
			},
		}, nil
	}
	// 重试两次后仍冲突：按幂等冲突返回（理论上唯一约束已被占用）。
	return nil, status.Error(codes.AlreadyExists, "IDEMPOTENCY_CONFLICT: 并发受理竞争")
}

// SubmitBatch 整组受理批次任务：任一任务或依赖非法则整组拒绝，无部分受理。
// 批次受理审计与业务同事务（Q04 关键审计可靠）。
// Q07 并发首次受理：唯一约束竞争失败后回滚并以新事务重读，进入幂等分支。
func (s *Store) SubmitBatch(ctx context.Context, siteID, sourceID, externalBatchID, requestID string,
	tasks []*rcsv1.TaskSpec) (*rcsv1.SubmitBatchReply, error) {
	if externalBatchID == "" || len(tasks) == 0 {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 批次缺少外部键或任务")
	}
	// 组内外部键唯一性校验。
	seen := make(map[string]bool, len(tasks))
	for _, t := range tasks {
		if err := validateTask(t); err != nil {
			return nil, err
		}
		if seen[t.GetExternalTaskId()] {
			return nil, status.Error(codes.InvalidArgument,
				"INVALID_REQUEST: 批次内外部任务键重复")
		}
		seen[t.GetExternalTaskId()] = true
	}
	// 批次摘要：组内任务摘要排序拼接，用于批次幂等比对。
	batchDigest := ""
	{
		d := make([]string, 0, len(tasks))
		for _, t := range tasks {
			dig, err := requestDigest(t)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: %v", err)
			}
			d = append(d, dig)
		}
		sort.Strings(d)
		for _, s := range d {
			batchDigest += s
		}
	}

	for attempt := 0; attempt < 2; attempt++ {
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return nil, err
		}
		// D18：关键写入前在同一事务内复核站点代次与生产租约。
		if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		if err := s.requireLeaseTx(ctx, tx, siteID); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}

		// 批次幂等：同批次键已受理时比对摘要。
		var existingBatchID string
		if err := tx.QueryRow(ctx,
			`SELECT batch_id FROM rcs_core.batches
			 WHERE site_id=$1 AND source_id=$2 AND external_batch_id=$3`,
			siteID, sourceID, externalBatchID).Scan(&existingBatchID); err == nil {
			var stored string
			_ = tx.QueryRow(ctx,
				`SELECT string_agg(request_digest, '' ORDER BY request_digest) FROM rcs_core.tasks
				 WHERE task_id IN (SELECT task_id FROM rcs_core.batch_tasks WHERE batch_id=$1)`,
				existingBatchID).Scan(&stored)
			if stored != batchDigest {
				_ = tx.Rollback(ctx)
				return nil, status.Error(codes.AlreadyExists, "IDEMPOTENCY_CONFLICT: 同批次异参")
			}
			view, err := s.buildBatchView(ctx, tx, existingBatchID, siteID)
			if err != nil {
				_ = tx.Rollback(ctx)
				return nil, err
			}
			if err := tx.Commit(ctx); err != nil {
				return nil, err
			}
			return &rcsv1.SubmitBatchReply{
				Disposition: rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED,
				Batch:       view,
			}, nil
		} else if err != store.ErrNoRows {
			_ = tx.Rollback(ctx)
			return nil, err
		}

		// 预分配任务 ID 并解析依赖图（环检测与跨站点引用校验）。
		ids := make(map[string]string, len(tasks))
		for _, t := range tasks {
			ids[t.GetExternalTaskId()] = newID()
		}
		graph, err := resolveDependencies(ctx, tx, siteID, tasks, ids)
		if err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}

		batchID := newID()
		if _, err := tx.Exec(ctx,
			`INSERT INTO rcs_core.batches (batch_id, site_id, source_id, external_batch_id, state)
			 VALUES ($1,$2,$3,$4,'active')`,
			batchID, siteID, sourceID, externalBatchID); err != nil {
			_ = tx.Rollback(ctx)
			// 并发首次受理竞争：另一事务已提交同批次键（唯一约束命中），回滚后重读。
			if attempt == 0 && store.Classify(err) == store.ErrClassUnique {
				continue
			}
			return nil, err
		}
		// 批量受理：组内任务同事务锁定当前激活版本（03 §5）；
		// Q07 区分无版本与查询失败：无版本返回空，查询失败整组拒绝。
		activationID, err := s.repo.CurrentActivation(ctx, tx, siteID)
		if err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		policyRevision, err := currentPolicyRevision(ctx, tx, siteID)
		if err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		for _, t := range tasks {
			taskID := ids[t.GetExternalTaskId()]
			state := int32(rcsv1.TaskState_TASK_ACCEPTED)
			if len(graph[taskID]) > 0 {
				state = int32(rcsv1.TaskState_TASK_WAITING_DEPENDENCY)
			}
			if err := s.insertTask(ctx, tx, siteID, sourceID, t, taskID, state, "", activationID, policyRevision); err != nil {
				_ = tx.Rollback(ctx)
				return nil, err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO rcs_core.batch_tasks (batch_id, task_id) VALUES ($1,$2)`,
				batchID, taskID); err != nil {
				_ = tx.Rollback(ctx)
				return nil, err
			}
			if err := s.insertDependencies(ctx, tx, taskID, t.GetDependencies()); err != nil {
				_ = tx.Rollback(ctx)
				return nil, err
			}
			// 每任务受理事件与状态同事务写入。
			if err := s.writeTaskEvent(ctx, tx, siteID, siteID, sourceID, taskID, t.GetExternalTaskId(),
				1, admittedWmsStatus(t)); err != nil {
				_ = tx.Rollback(ctx)
				return nil, err
			}
		}
		// 批次受理审计与业务同事务：审计失败则整组回滚，无部分受理。
		if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
			RequestId: requestID, PrincipalId: sourceID, Action: "task.submit.batch",
			ObjectKey: externalBatchID, Result: auditResultOK,
		}); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			// Q10 提交应答中断：重查确认（已提交则重放，未提交则重试受理）。
			if errors.Is(err, store.ErrCommitUnknown) && attempt == 0 {
				continue
			}
			return nil, err
		}
		return &rcsv1.SubmitBatchReply{
			Disposition: rcsv1.SubmissionDisposition_SUBMISSION_CREATED,
			Batch:       &rcsv1.BatchView{BatchId: batchID, ExternalBatchId: externalBatchID},
		}, nil
	}
	return nil, status.Error(codes.AlreadyExists, "IDEMPOTENCY_CONFLICT: 并发受理竞争")
}

// validateTask 校验单任务基础约束。
func validateTask(t *rcsv1.TaskSpec) error {
	if t.GetExternalTaskId() == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少外部任务键")
	}
	if len(t.GetProgram().GetActions()) == 0 {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少有序动作")
	}
	return nil
}

// insertTask 插入任务与有序动作（受理事务内，Q10 第二步 SQL 由仓储承载）；
// activationID 为受理时锁定的激活版本，policyRevision 为受理时固定的策略版本
// 组合（D15 热加载：旧任务保持原版本）。
func (s *Store) insertTask(ctx context.Context, tx store.Tx, siteID, sourceID string,
	t *rcsv1.TaskSpec, taskID string, state int32, digest, activationID string, policyRevision uint64) error {
	if digest == "" {
		var err error
		if digest, err = requestDigest(t); err != nil {
			return err
		}
	}
	programJSON, err := json.Marshal(t.GetProgram())
	if err != nil {
		return err
	}
	in := store.InsertTaskInput{
		TaskID: taskID, SiteID: siteID, SourceID: sourceID,
		ExternalTaskID: t.GetExternalTaskId(), State: state,
		Priority: int32(t.GetPriorityClass()), Digest: digest, ProgramJSON: programJSON,
		RequestedVehicle: t.GetProgram().GetRequestedVehicleId(),
		WmsOpTime:        time.Now().UTC(), ActivationID: activationID,
		PolicyRevision: policyRevision,
	}
	for i, a := range t.GetProgram().GetActions() {
		in.Actions = append(in.Actions, store.TaskActionInput{
			Seq: i, Type: int32(a.GetType()), Station: a.GetExternalStationCode(),
			Layer: int32(a.GetLayer()),
		})
	}
	return s.repo.InsertTask(ctx, tx, in)
}

// insertDependencies 写入任务依赖关系（受理事务内，与任务同事务）。
func (s *Store) insertDependencies(ctx context.Context, tx store.Tx, taskID string, deps []*rcsv1.TaskDependency) error {
	for _, dep := range deps {
		var pt, pb string
		switch d := dep.GetPredecessor().(type) {
		case *rcsv1.TaskDependency_TaskId:
			pt = d.TaskId
		case *rcsv1.TaskDependency_BatchExternalTaskId:
			pb = d.BatchExternalTaskId
		}
		if err := s.repo.InsertTaskDependency(ctx, tx, store.TaskDependencyInput{
			TaskID: taskID, PredecessorType: "task",
			PredecessorTaskID: pt, PredecessorBatchID: pb,
		}); err != nil {
			return err
		}
	}
	return nil
}

// writeTaskEvent 写状态变更 Outbox 事件（与业务状态同事务；Q10 第二步 SQL 由
// 仓储承载）。事件携带完整 WMS 投影快照，回传按快照重投并沿用原 ReqId
// （09WMS对接架构 §4）。
func (s *Store) writeTaskEvent(ctx context.Context, tx store.Tx, siteID, destinationID, sourceID, taskID, externalTaskID string,
	taskVersion uint64, ws *rcsv1.WmsTaskStatus) error {
	event := &rcsv1.CallbackEvent{
		EventId:        newID(),
		SiteId:         siteID,
		TaskId:         taskID,
		ExternalTaskId: externalTaskID,
		TaskVersion:    taskVersion,
		OccurredAt:     timestamppb.Now(),
		Payload: &rcsv1.CallbackEvent_StatusChanged{
			StatusChanged: &rcsv1.TaskView{
				TaskId:         taskID,
				ExternalTaskId: externalTaskID,
				TaskVersion:    taskVersion,
				State:          rcsv1.TaskState_TASK_STATE_UNSPECIFIED,
				WmsStatus:      ws,
			},
		},
	}
	payload, err := protojson.Marshal(event)
	if err != nil {
		return err
	}
	if err := s.repo.WriteTaskOutboxEvent(ctx, tx, store.OutboxEventInput{
		SiteID: siteID, DestinationID: destinationID, EventKey: event.GetEventId(),
		TaskID: taskID, ProjectionVersion: taskVersion, Payload: payload,
	}); err != nil {
		return err
	}
	// D24：同一事务内刷新派生投影（开关关闭时不写新表，既有行为零差异）。
	// 投影输入是本事务已更新的腿状态，因此必须放在任务行更新之后。
	return s.syncWmsProjectionTx(ctx, tx, siteID, taskID)
}

// admittedWmsStatus 构造受理后的 WMS 投影：wait + 已登记车辆（若有）。
func admittedWmsStatus(t *rcsv1.TaskSpec) *rcsv1.WmsTaskStatus {
	ws := &rcsv1.WmsTaskStatus{State: rcsv1.WmsTaskStatus_WAIT}
	if v := t.GetProgram().GetRequestedVehicleId(); v != "" {
		ws.VehicleId = &v
	}
	return ws
}

// ---------- 查询 ----------

// taskRow 是 tasks 行的投影。
type taskRow struct {
	taskID        string
	externalID    string
	taskVersion   int64
	state         int32
	priorityClass int32
	digest        string
	wmsState      string
	wmsStation    *string
	wmsLayer      *int32
	wmsVehicle    *string
	wmsOpTime     *time.Time
	updatedAt     time.Time
}

// scanTaskRow 扫描一行任务（含 request_digest）。
func scanTaskRow(row store.Row) (taskRow, error) {
	var r taskRow
	err := row.Scan(&r.taskID, &r.externalID, &r.taskVersion, &r.state, &r.priorityClass,
		&r.digest, &r.wmsState, &r.wmsStation, &r.wmsLayer, &r.wmsVehicle, &r.wmsOpTime, &r.updatedAt)
	return r, err
}

// taskView 构造任务视图与 WMS 投影。
func taskView(r taskRow) *rcsv1.TaskView {
	ws := &rcsv1.WmsTaskStatus{State: rcsv1.WmsTaskStatus_State(wmsStateEnum(r.wmsState))}
	if r.wmsStation != nil {
		ws.ExternalStationCode = r.wmsStation
	}
	if r.wmsLayer != nil {
		l := uint32(*r.wmsLayer)
		ws.Layer = &l
	}
	if r.wmsVehicle != nil {
		ws.VehicleId = r.wmsVehicle
	}
	if r.wmsOpTime != nil {
		ws.OperationAt = timestamppb.New(*r.wmsOpTime)
	}
	return &rcsv1.TaskView{
		TaskId:         r.taskID,
		ExternalTaskId: r.externalID,
		TaskVersion:    uint64(r.taskVersion),
		State:          rcsv1.TaskState(r.state),
		UpdatedAt:      timestamppb.New(r.updatedAt),
		WmsStatus:      ws,
	}
}

// wmsStateEnum 映射 WMS 投影字符串为枚举数值。
// 解析不区分大小写；未识别的值返回 STATE_UNSPECIFIED，原串由调用方通过
// rawState 透传，不得静默丢弃。
func wmsStateEnum(s string) int32 {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "wait":
		return int32(rcsv1.WmsTaskStatus_WAIT)
	case "dispatch":
		return int32(rcsv1.WmsTaskStatus_DISPATCH)
	case "load":
		return int32(rcsv1.WmsTaskStatus_LOAD)
	case "unload":
		return int32(rcsv1.WmsTaskStatus_UNLOAD)
	case "finished":
		return int32(rcsv1.WmsTaskStatus_FINISHED)
	case "finished_manual":
		return int32(rcsv1.WmsTaskStatus_FINISHED_MANUAL)
	case "failed":
		return int32(rcsv1.WmsTaskStatus_FAILED)
	case "cancel":
		return int32(rcsv1.WmsTaskStatus_CANCEL)
	}
	return int32(rcsv1.WmsTaskStatus_STATE_UNSPECIFIED)
}

// mapTaskRow 把仓储任务行投影映射为业务任务行（Q10 适配层类型解耦）。
func mapTaskRow(r store.TaskAdmissionRow) taskRow {
	return taskRow{
		taskID: r.TaskID, externalID: r.ExternalID, taskVersion: r.TaskVersion,
		state: r.State, priorityClass: r.PriorityClass, digest: r.Digest,
		wmsState: r.WmsState, wmsStation: r.WmsStation, wmsLayer: r.WmsLayer,
		wmsVehicle: r.WmsVehicle, wmsOpTime: r.WmsOpTime, updatedAt: r.UpdatedAt,
	}
}

// GetTask 按内部或外部任务键查询（同站点隔离）。
func (s *Store) GetTask(ctx context.Context, siteID string, req *rcsv1.GetTaskRequest) (*rcsv1.TaskView, error) {
	var row store.Row
	switch l := req.GetLookup().(type) {
	case *rcsv1.GetTaskRequest_TaskId:
		row = s.db.QueryRow(ctx,
			`SELECT task_id, external_task_id, task_version, state, priority_class, request_digest,
		         wms_state, wms_station, wms_layer, wms_vehicle_id, wms_op_time, updated_at
		 FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`, l.TaskId, siteID)
	case *rcsv1.GetTaskRequest_ExternalTaskId:
		row = s.db.QueryRow(ctx,
			`SELECT task_id, external_task_id, task_version, state, priority_class, request_digest,
		         wms_state, wms_station, wms_layer, wms_vehicle_id, wms_op_time, updated_at
		 FROM rcs_core.tasks WHERE external_task_id=$1 AND site_id=$2`, l.ExternalTaskId, siteID)
	default:
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少查询键")
	}
	r, err := scanTaskRow(row)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "TASK_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	return taskView(r), nil
}

// GetBatch 按批次键查询并返回批次内任务视图。
func (s *Store) GetBatch(ctx context.Context, siteID string, req *rcsv1.GetBatchRequest) (*rcsv1.BatchView, error) {
	var batchID string
	switch l := req.GetLookup().(type) {
	case *rcsv1.GetBatchRequest_BatchId:
		if err := s.db.QueryRow(ctx,
			`SELECT batch_id FROM rcs_core.batches WHERE batch_id=$1 AND site_id=$2`,
			l.BatchId, siteID).Scan(&batchID); err == store.ErrNoRows {
			return nil, status.Error(codes.NotFound, "TASK_NOT_FOUND")
		} else if err != nil {
			return nil, err
		}
	case *rcsv1.GetBatchRequest_ExternalBatchId:
		if err := s.db.QueryRow(ctx,
			`SELECT batch_id FROM rcs_core.batches WHERE external_batch_id=$1 AND site_id=$2`,
			l.ExternalBatchId, siteID).Scan(&batchID); err == store.ErrNoRows {
			return nil, status.Error(codes.NotFound, "TASK_NOT_FOUND")
		} else if err != nil {
			return nil, err
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少批次查询键")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return s.buildBatchView(ctx, tx, batchID, siteID)
}

// buildBatchView 读取批次及任务视图。
func (s *Store) buildBatchView(ctx context.Context, tx store.Tx, batchID, siteID string) (*rcsv1.BatchView, error) {
	var externalBatchID string
	if err := tx.QueryRow(ctx,
		`SELECT external_batch_id FROM rcs_core.batches WHERE batch_id=$1`,
		batchID).Scan(&externalBatchID); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx,
		`SELECT task_id, external_task_id, task_version, state, priority_class, request_digest,
		         wms_state, wms_station, wms_layer, wms_vehicle_id, wms_op_time, updated_at
		 FROM rcs_core.tasks
		 WHERE task_id IN (SELECT task_id FROM rcs_core.batch_tasks WHERE batch_id=$1)
		 ORDER BY external_task_id`, batchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	batch := &rcsv1.BatchView{BatchId: batchID, ExternalBatchId: externalBatchID}
	for rows.Next() {
		r, err := scanTaskRow(rows)
		if err != nil {
			return nil, err
		}
		batch.Tasks = append(batch.Tasks, taskView(r))
	}
	return batch, rows.Err()
}

// ---------- 控制操作 ----------

// ControlTask 执行等待态控制、暂停恢复、优先级调整或终态归档。
// operation_id 幂等：重复请求返回既有结果；控制审计与业务同事务
// （Q04 关键审计可靠，principalID 为已核验操作者）。
//
// D23：站点在途控制开关（RCS_D23_CONTROL_MODE）关闭时完全走 V1.1 语义
// （controlTaskLegacy）；打开后由 controlTaskV12 扩展 C0–C3 取消、段边界暂停、
// 恢复六项校验，开关关闭不改变任何既有行为。
func (s *Store) ControlTask(ctx context.Context, req *rcsv1.ControlTaskRequest,
	siteID, principalID string) (*rcsv1.OperationView, error) {
	if req.GetOperationId() == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少 operationId")
	}
	if s.controlEnabled() {
		return s.controlTaskV12(ctx, req, siteID, principalID)
	}
	return s.controlTaskLegacy(ctx, req, siteID, principalID)
}

// controlTaskLegacy 是 V1.1 等待态控制：仅 ACCEPTED/WAITING_DEPENDENCY/READY 可取消
// 与暂停，RESUME 仅 PAUSED→READY，进入分配或授权阶段一律 TASK_STATE_CONFLICT。
func (s *Store) controlTaskLegacy(ctx context.Context, req *rcsv1.ControlTaskRequest,
	siteID, principalID string) (*rcsv1.OperationView, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	// D18：控制写前在同一事务内复核站点代次与生产租约。
	if err := s.recheckEpochTx(ctx, tx, siteID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	if err := s.requireLeaseTx(ctx, tx, siteID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 操作幂等：同 operation_id 已有记录时直接返回。
	var existingState, existingReason string
	if err := tx.QueryRow(ctx,
		`SELECT state, COALESCE(reason,'') FROM rcs_core.operations WHERE operation_id=$1`,
		req.GetOperationId()).Scan(&existingState, &existingReason); err == nil {
		var view rcsv1.OperationView
		_ = json.Unmarshal([]byte(existingReason), &view)
		return &view, nil
	} else if err != store.ErrNoRows {
		return nil, err
	}

	r, err := lockTaskByID(ctx, tx, siteID, req.GetTaskId())
	if err != nil {
		return nil, err
	}
	before := rcsv1.TaskState(r.state)

	// 按动作执行状态迁移；CHANGE_PRIORITY 保持状态但更新优先级。
	after, err := applyControl(before, req.GetAction(), req.GetCondition())
	if err != nil {
		return nil, err
	}
	switch req.GetAction() {
	case rcsv1.ControlTaskRequest_CHANGE_PRIORITY:
		// 优先级调整不改变 WMS 投影，只更新优先级并记录审计。
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.tasks SET priority_class=$1, updated_at=now() WHERE task_id=$2`,
			req.GetNewPriorityClass(), r.taskID); err != nil {
			return nil, err
		}
	case rcsv1.ControlTaskRequest_ARCHIVE:
		// 归档只在终态执行，标记归档时间并保留审计与对账证据。
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.tasks SET archived_at=now(), updated_at=now() WHERE task_id=$1`,
			r.taskID); err != nil {
			return nil, err
		}
	default:
		if after != before {
			// 状态变更：递增任务版本并回读完整 WMS 投影快照。
			newWms := wmsStateFor(after)
			var newVersion int64
			var wmsStation *string
			var wmsLayer *int32
			var wmsVehicle *string
			var wmsOpTime *time.Time
			if err := tx.QueryRow(ctx,
				`UPDATE rcs_core.tasks
				 SET state=$1, task_version=task_version+1, wms_state=$2, wms_op_time=$3, updated_at=now()
				 WHERE task_id=$4
				 RETURNING task_version, wms_state, wms_station, wms_layer, wms_vehicle_id, wms_op_time`,
				int32(after), newWms, time.Now().UTC(), r.taskID).Scan(
				&newVersion, &newWms, &wmsStation, &wmsLayer, &wmsVehicle, &wmsOpTime); err != nil {
				return nil, err
			}
			ws := &rcsv1.WmsTaskStatus{State: rcsv1.WmsTaskStatus_State(wmsStateEnum(newWms))}
			if wmsStation != nil {
				ws.ExternalStationCode = wmsStation
			}
			if wmsLayer != nil {
				l := uint32(*wmsLayer)
				ws.Layer = &l
			}
			if wmsVehicle != nil {
				ws.VehicleId = wmsVehicle
			}
			if wmsOpTime != nil {
				ws.OperationAt = timestamppb.New(*wmsOpTime)
			}
			if err := s.writeTaskEvent(ctx, tx, siteID, siteID, "", r.taskID, r.externalID,
				uint64(newVersion), ws); err != nil {
				return nil, err
			}
		}
	}

	// 记录操作审计；reason 序列化操作视图供幂等重放。
	opView := &rcsv1.OperationView{
		OperationId: req.GetOperationId(),
		TaskId:      r.taskID,
		State:       rcsv1.OperationView_SUCCEEDED,
		Task: &rcsv1.TaskView{TaskId: r.taskID, ExternalTaskId: r.externalID,
			State: after, UpdatedAt: timestamppb.Now()},
	}
	opJSON, _ := json.Marshal(opView)
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.operations (operation_id, site_id, task_id, action, state, reason)
		 VALUES ($1,$2,$3,$4,$5,$6)`,
		req.GetOperationId(), siteID, r.taskID, int32(req.GetAction()),
		opView.GetState().String(), string(opJSON)); err != nil {
		return nil, err
	}
	// 控制审计与业务同事务：业务提交则审计必在（审计失败整体回滚）。
	if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
		RequestId: req.GetContext().GetRequestId(), PrincipalId: principalID,
		Action: "task.control", ObjectKey: r.taskID, Result: auditResultOK,
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return opView, nil
}

// lockTaskByID 按内部任务 ID 加锁读取（控制操作用）。
func lockTaskByID(ctx context.Context, tx store.Tx, siteID, taskID string) (taskRow, error) {
	row := tx.QueryRow(ctx,
		`SELECT task_id, external_task_id, task_version, state, priority_class, request_digest,
		        wms_state, wms_station, wms_layer, wms_vehicle_id, wms_op_time, updated_at
		 FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2 FOR UPDATE`,
		taskID, siteID)
	r, err := scanTaskRow(row)
	if err == store.ErrNoRows {
		return taskRow{}, status.Error(codes.NotFound, "TASK_NOT_FOUND")
	}
	return r, err
}

// applyControl 返回动作后的任务状态；非法迁移返回业务拒绝。
func applyControl(before rcsv1.TaskState, action rcsv1.ControlTaskRequest_Action,
	condition rcsv1.ControlTaskRequest_Condition) (rcsv1.TaskState, error) {
	switch action {
	case rcsv1.ControlTaskRequest_CANCEL:
		// 等待态取消：已受理、等待依赖或待调度；进入分配或授权阶段即业务拒绝。
		if waitLikeState(before) {
			return rcsv1.TaskState_TASK_CANCELED, nil
		}
		return 0, status.Error(codes.FailedPrecondition,
			"TASK_STATE_CONFLICT: 任务不在等待态")
	case rcsv1.ControlTaskRequest_PAUSE:
		if waitLikeState(before) {
			return rcsv1.TaskState_TASK_PAUSED, nil
		}
		return 0, status.Error(codes.FailedPrecondition,
			"TASK_STATE_CONFLICT: 任务不可暂停")
	case rcsv1.ControlTaskRequest_RESUME:
		if before == rcsv1.TaskState_TASK_PAUSED {
			return rcsv1.TaskState_TASK_READY, nil
		}
		return 0, status.Error(codes.FailedPrecondition,
			"TASK_STATE_CONFLICT: 任务不在暂停态")
	case rcsv1.ControlTaskRequest_CHANGE_PRIORITY:
		if waitLikeState(before) || before == rcsv1.TaskState_TASK_PAUSED {
			return before, nil
		}
		return 0, status.Error(codes.FailedPrecondition,
			"TASK_STATE_CONFLICT: 任务不可调整优先级")
	case rcsv1.ControlTaskRequest_ARCHIVE:
		if terminalState(before) {
			return before, nil
		}
		return 0, status.Error(codes.FailedPrecondition,
			"TASK_STATE_CONFLICT: 活跃任务不可归档")
	}
	return 0, status.Errorf(codes.InvalidArgument, "INVALID_REQUEST: 未知动作 %s", action)
}

// GetOperation 查询控制操作结果（按任务与操作 ID）。
func (s *Store) GetOperation(ctx context.Context, siteID, taskID, operationID string) (*rcsv1.OperationView, error) {
	var opJSON string
	err := s.db.QueryRow(ctx,
		`SELECT reason FROM rcs_core.operations
		 WHERE operation_id=$1 AND task_id=$2 AND site_id=$3`,
		operationID, taskID, siteID).Scan(&opJSON)
	if err == store.ErrNoRows {
		return nil, status.Error(codes.NotFound, "OPERATION_NOT_FOUND")
	}
	if err != nil {
		return nil, err
	}
	var view rcsv1.OperationView
	if err := json.Unmarshal([]byte(opJSON), &view); err != nil {
		return nil, err
	}
	return &view, nil
}

// ---------- 交接 ----------

// ListTaskHandovers 按任务分页查询交接记录。
func (s *Store) ListTaskHandovers(ctx context.Context, siteID, taskID string,
	pageSize uint32, pageToken string) (*rcsv1.ListTaskHandoversReply, error) {
	if pageSize == 0 || pageSize > 100 {
		pageSize = 20
	}
	// D05 使用 occurred_at 游标分页；nextPageToken 留待数据量增长后落地。
	rows, err := s.db.Query(ctx,
		`SELECT handover_id, step_id, COALESCE(load_id,''), COALESCE(from_point_id,''),
		         COALESCE(to_point_id,''), outcome, occurred_at, COALESCE(reason,'')
		 FROM rcs_core.handovers
		 WHERE site_id=$1 AND task_id=$2
		 ORDER BY occurred_at DESC LIMIT $3`,
		siteID, taskID, pageSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reply := &rcsv1.ListTaskHandoversReply{}
	for rows.Next() {
		var (
			handoverID, stepID, loadID, fromPoint, toPoint string
			outcome                                        int32
			occurredAt                                     time.Time
			reason                                         string
		)
		if err := rows.Scan(&handoverID, &stepID, &loadID, &fromPoint, &toPoint,
			&outcome, &occurredAt, &reason); err != nil {
			return nil, err
		}
		reply.Handovers = append(reply.Handovers, &rcsv1.HandoverResult{
			HandoverId:  handoverID,
			StepId:      stepID,
			LoadId:      loadID,
			FromPointId: fromPoint,
			ToPointId:   toPoint,
			Outcome:     rcsv1.HandoverResult_Outcome(outcome),
			OccurredAt:  timestamppb.New(occurredAt),
			Reason:      &rcsv1.Issue{Message: reason},
		})
	}
	return reply, rows.Err()
}
