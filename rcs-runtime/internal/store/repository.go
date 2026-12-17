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

// Repository 是执行域领域仓储：受理幂等锁查、回传积压、资源容量与制品激活查询。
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
}
