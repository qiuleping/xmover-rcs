package postgres

// 执行域领域仓储实现（Q10 方言入引擎第一步）：把任务受理幂等锁查、回传积压、
// 资源容量核算与制品激活查询的 SQL 收口到适配器承载，业务层经 store.Repository
// 调用，不依赖 PostgreSQL 方言。查询在调用方给定 Querier（事务或连接池）内执行，
// 保持与既有调用的锁序与提交边界一致。

import (
	"context"

	"rcs.local/runtime/internal/store"
)

// 编译期断言：Postgres 适配器实现领域仓储接口。
var _ store.Repository = (*Postgres)(nil)

// LockTaskByExternal 按外部任务键加锁读取任务行（幂等受理比对用）。
func (p *Postgres) LockTaskByExternal(ctx context.Context, q store.Querier,
	siteID, sourceID, externalID string) (store.TaskAdmissionRow, bool, error) {
	r := store.TaskAdmissionRow{}
	err := q.QueryRow(ctx,
		`SELECT task_id, external_task_id, task_version, state, priority_class, request_digest,
		        wms_state, wms_station, wms_layer, wms_vehicle_id, wms_op_time, updated_at
		 FROM rcs_core.tasks
		 WHERE site_id=$1 AND source_id=$2 AND external_task_id=$3 FOR UPDATE`,
		siteID, sourceID, externalID).Scan(
		&r.TaskID, &r.ExternalID, &r.TaskVersion, &r.State, &r.PriorityClass, &r.Digest,
		&r.WmsState, &r.WmsStation, &r.WmsLayer, &r.WmsVehicle, &r.WmsOpTime, &r.UpdatedAt)
	if err == store.ErrNoRows {
		return store.TaskAdmissionRow{}, false, nil
	}
	if err != nil {
		return store.TaskAdmissionRow{}, false, err
	}
	return r, true, nil
}

// OutboxBacklog 统计回传积压：按目的端未确认（pending/claimed 过期未确认）
// 与待修复（review）数量及最老未确认事件（06监控 §3 回传积压口径）。
func (p *Postgres) OutboxBacklog(ctx context.Context, q store.Querier, siteID string) ([]store.DestinationBacklog, error) {
	rows, err := q.Query(ctx,
		`SELECT destination_id,
		        count(*) FILTER (WHERE status IN ('pending','claimed')) AS pending,
		        count(*) FILTER (WHERE status='review') AS review,
		        max(CASE WHEN status IN ('pending','claimed') THEN created_at END) AS oldest
		 FROM rcs_core.outbox
		 WHERE site_id=$1
		 GROUP BY destination_id
		 ORDER BY destination_id`, siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.DestinationBacklog
	for rows.Next() {
		var b store.DestinationBacklog
		if err := rows.Scan(&b.Destination, &b.Pending, &b.Review, &b.Oldest); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ActiveResourceCapacity 返回资源活跃容量水位：预约+授权+实占+未知（各计一次）。
func (p *Postgres) ActiveResourceCapacity(ctx context.Context, q store.Querier,
	siteID, resourceID string) (int64, error) {
	var used int64
	if err := q.QueryRow(ctx,
		`SELECT coalesce(sum(capacity_unit),0) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND physical_resource_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND (state <> 'RESERVED' OR window_end > now())`,
		siteID, resourceID).Scan(&used); err != nil {
		return 0, err
	}
	// Q08：现场未登记占用与预约共存时也计 1（不再只在预约合计为零时加算）；
	// 若同资源已有 OCCUPIED/UNKNOWN 预约（同一物理占用的预约侧记录），避免重复计数。
	var occ string
	if err := q.QueryRow(ctx,
		`SELECT occupancy FROM rcs_core.device_occupancy
		 WHERE site_id=$1 AND physical_resource_id=$2`,
		siteID, resourceID).Scan(&occ); err == nil && (occ == "occupied" || occ == "unknown") {
		var occReserved int64
		if err := q.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.resource_reservations
			 WHERE site_id=$1 AND physical_resource_id=$2 AND state IN ('OCCUPIED','UNKNOWN')`,
			siteID, resourceID).Scan(&occReserved); err == nil && occReserved == 0 {
			used++
		}
	}
	return used, nil
}

// ActiveWaitPointCapacity 返回等待点活跃容量水位（放行需段末合法等待点）。
func (p *Postgres) ActiveWaitPointCapacity(ctx context.Context, q store.Querier,
	siteID, waitPointID string) (int64, error) {
	var used int64
	err := q.QueryRow(ctx,
		`SELECT coalesce(sum(capacity_unit),0) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND wait_point_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND (state <> 'RESERVED' OR window_end > now())`,
		siteID, waitPointID).Scan(&used)
	return used, err
}

// CurrentActivation 返回当前生效激活版本；无激活返回空串。
func (p *Postgres) CurrentActivation(ctx context.Context, q store.Querier, siteID string) (string, error) {
	var id string
	err := q.QueryRow(ctx,
		`SELECT activation_id FROM rcs_core.active_activation WHERE site_id=$1`, siteID).Scan(&id)
	if err == store.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return id, nil
}
