package store

// 执行域领域仓储接口（Q10 方言入引擎第一步）：把任务受理、回传积压、资源容量
// 与制品激活的代表性查询从业务层抽到适配器承载——SQL 由具体引擎实现（postgres
// 包），业务模块只依赖领域方法签名与行视图类型，不依赖具体方言。
//
// 事务语义：查询在调用方给定 Querier（事务或连接池）内执行，保持与既有调用
// 的锁序与提交边界一致（受理幂等锁查在受理事务内、容量核算在提交事务内）。

import (
	"context"
	"time"
)

// TaskAdmissionRow 是任务受理/查询的行投影（对应 rcs_core.tasks 业务列）。
type TaskAdmissionRow struct {
	TaskID        string
	ExternalID    string
	TaskVersion   int64
	State         int32
	PriorityClass int32
	Digest        string
	WmsState      string
	WmsStation    *string
	WmsLayer      *int32
	WmsVehicle    *string
	WmsOpTime     *time.Time
	UpdatedAt     time.Time
}

// DestinationBacklog 是回传积压按目的端的统计行（06监控 §3 口径）。
type DestinationBacklog struct {
	Destination string
	Pending     int
	Review      int
	Oldest      *time.Time // 最老未确认事件创建时间（nil 表示无未确认）
}

// TaskActionInput 是任务有序动作行（Q10 第二步：受理写路径入仓储）。
type TaskActionInput struct {
	Seq     int
	Type    int32
	Station string
	Layer   int32
}

// InsertTaskInput 是任务受理插入输入（tasks 行 + 有序动作；Q10 第二步写路径）。
type InsertTaskInput struct {
	TaskID           string
	SiteID           string
	SourceID         string
	ExternalTaskID   string
	State            int32
	Priority         int32
	Digest           string
	ProgramJSON      []byte
	RequestedVehicle string
	WmsOpTime        time.Time
	ActivationID     string // 空 → NULL（无激活版本）
	PolicyRevision   uint64
	Actions          []TaskActionInput
}

// TaskDependencyInput 是任务依赖行（Q10 第二步写路径）。
type TaskDependencyInput struct {
	TaskID             string
	PredecessorType    string
	PredecessorTaskID  string
	PredecessorBatchID string
}

// OutboxEventInput 是状态变更回传事件插入输入（Q10 第二步写路径，与业务同事务）。
type OutboxEventInput struct {
	SiteID            string
	DestinationID     string
	EventKey          string
	TaskID            string
	ProjectionVersion uint64
	Payload           []byte
}

// TakeoverRow 是接管工单的只读行投影（0034 manual_takeovers + 创建时消费的确认令牌）。
//
// 签发人/有效期不是工单本身的列：强制接管在创建时消费第二操作者签发的
// `takeover.create` 令牌，读模型按「站点 + TASK 目标 + 已消费」取最近一次回填；
// 常规协助接管（ASSIST）不需要双人确认，这两个字段为空/nil。
type TakeoverRow struct {
	TakeoverID   string
	TaskID       string
	Kind         string
	State        string
	Forced       bool
	Reason       string
	CreatedBy    string
	IssuedBy     string
	IssuedAt     *time.Time
	ExpiresAt    *time.Time
	ConfirmedBy  string
	ConfirmedAt  *time.Time
	ConfirmNote  string
	CargoID      string
	PositionNode string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Repository 是执行域领域仓储：受理幂等锁查、回传积压、资源容量与制品激活查询，
// 以及受理/回传写路径（Q10 第二步：方言写收口适配器，与业务同事务）。
type Repository interface {
	// LockTaskByExternal 按外部任务键加锁读取任务行（幂等受理比对用）。
	LockTaskByExternal(ctx context.Context, q Querier, siteID, sourceID, externalID string) (TaskAdmissionRow, bool, error)
	// OutboxBacklog 统计回传积压：按目的端未确认与待修复数量及最老未确认事件。
	OutboxBacklog(ctx context.Context, q Querier, siteID string) ([]DestinationBacklog, error)
	// ActiveResourceCapacity 返回资源活跃容量水位（预约+授权+实占+未知各计一次）。
	ActiveResourceCapacity(ctx context.Context, q Querier, siteID, resourceID string) (int64, error)
	// ActiveWaitPointCapacity 返回等待点活跃容量水位（放行需段末合法等待点）。
	ActiveWaitPointCapacity(ctx context.Context, q Querier, siteID, waitPointID string) (int64, error)
	// CurrentActivation 返回当前生效激活版本；无激活返回空串（受理事务内读取）。
	CurrentActivation(ctx context.Context, q Querier, siteID string) (string, error)
	// InsertTask 插入任务与有序动作（受理事务内，与调用方事务同提交）。
	InsertTask(ctx context.Context, q Querier, in InsertTaskInput) error
	// InsertTaskDependency 写入单条任务依赖（受理事务内）。
	InsertTaskDependency(ctx context.Context, q Querier, in TaskDependencyInput) error
	// WriteTaskOutboxEvent 写入状态变更回传事件（与业务状态同事务）。
	WriteTaskOutboxEvent(ctx context.Context, q Querier, in OutboxEventInput) error
}
