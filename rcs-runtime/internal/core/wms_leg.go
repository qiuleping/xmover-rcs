package core

// 腿映射与派生 WMS 投影（D24 前一半，25 §8-8 P-49）。
//
// 方案（V1.2 已定案，25 §11.4）：一条外部 WMS 任务 = 一个对外状态投影 + 一到两条
// 车辆腿。腿是内部结构：`wms_task_leg` 承担外部单到腿任务的映射与唯一性，
// `wms_task_projection` 存放**派生**的对外状态，只由本文件的纯函数计算、只单调前进。
//
// 边界：
//   - 投影行不得存放任何“只存在于此表”的业务事实（可由腿状态整表重算，D24R-2）；
//   - 单腿（SINGLE）：派生结果与该腿自己的 wms_state 逐字一致，V1.1 行为零差异；
//   - 两腿（SOURCE+TARGET）：`finished` 只在两腿都成功时发出，取消单腿不得直接发
//     `cancel`（§5.3/§5.5）；
//   - 改派不改变 wms_status、不产生 WMS 回调（§5.4-3）。
//
// 上线顺序（D24R-1 三步）：本步只加表与列并按需双写投影；`tasks` 侧
// UNIQUE (site_id, source_id, external_task_id) 保持不变，因此真正两腿（同一外部单
// 两条 task）要到第三步切约束后才可能出现，本步不会撞键。

import (
	"context"
	"time"

	"rcs.local/runtime/internal/store"
)

// 腿角色与对外投影状态的稳定取值（与 09 §3、0023/0003 的 wms_state 同一词表）。
const (
	wmsLegRoleSingle = "SINGLE"
	wmsLegRoleSource = "SOURCE"
	wmsLegRoleTarget = "TARGET"

	wmsStatusWait           = "wait"
	wmsStatusDispatch       = "dispatch"
	wmsStatusLoad           = "load"
	wmsStatusUnload         = "unload"
	wmsStatusFinished       = "finished"
	wmsStatusFinishedManual = "finished_manual"
	wmsStatusFailed         = "failed"
	wmsStatusCancel         = "cancel"
)

// wmsStatusRank 返回对外状态在单调序列上的序号：wait→dispatch→load→unload→finished。
// 终态（finished/finished_manual/failed/cancel）返回 statusTerminalRank，可覆盖任何前序；
// 未知状态返回 0，不参与前进判定（也不允许被当作可写值）。
func wmsStatusRank(s string) int {
	switch s {
	case wmsStatusWait:
		return 1
	case wmsStatusDispatch:
		return 2
	case wmsStatusLoad:
		return 3
	case wmsStatusUnload:
		return 4
	case wmsStatusFinished, wmsStatusFinishedManual, wmsStatusFailed, wmsStatusCancel:
		return statusTerminalRank
	}
	return 0
}

// statusTerminalRank 是终态投影的序号（大于任何前序状态）。
const statusTerminalRank = 100

// wmsTerminalStatus 判断对外状态是否为终态。
func wmsTerminalStatus(s string) bool {
	switch s {
	case wmsStatusFinished, wmsStatusFinishedManual, wmsStatusFailed, wmsStatusCancel:
		return true
	}
	return false
}

// wmsProjectionAdvance 判定派生投影能否前进（§5.4-1/§5.4-2）。
// 返回应写入的状态与是否前进：同值不写、倒退不写、未知值不写。
func wmsProjectionAdvance(current, next string) (string, bool) {
	nextRank := wmsStatusRank(next)
	if nextRank == 0 {
		return current, false
	}
	curRank := wmsStatusRank(current)
	if wmsTerminalStatus(next) {
		// 终态可覆盖任何前序状态；与当前同值时不必重写（不进则不动）。
		return next, next != current
	}
	if nextRank <= curRank {
		return current, false
	}
	return next, true
}

// wmsLegState 是聚合输入的一腿状态（派生函数的唯一输入）。
type wmsLegState struct {
	LegSeq int
	Role   string
	Status string
}

// aggregateWmsStatus 按 §5.3 从腿状态派生外部单的对外状态。
//
// 规则（唯一判定）：
//  1. 只有一条腿：直接取该腿状态——与 V1.1 完全一致，零变化；
//  2. 多条腿：活跃腿 = 非终态腿中 leg_seq 最小者，对外状态取活跃腿状态；
//  3. 全部终态时才给聚合终态：全成功→finished；全取消→cancel；含 failed→failed；
//     含人工接管收尾→finished_manual；其余混合（成功+取消）→cancel。
//
// 由此“源腿完成、目标腿在途”只会派生 unload，不会提前发 finished；
// “单腿取消”不会直接发 cancel（另一腿仍为非终态时映射为其活跃腿状态）。
func aggregateWmsStatus(legs []wmsLegState) string {
	if len(legs) == 0 {
		return ""
	}
	ordered := append([]wmsLegState(nil), legs...)
	// 按 leg_seq 稳定排序（同序号按角色），保证聚合可复现。
	for i := 1; i < len(ordered); i++ {
		for j := i; j > 0 && lessLeg(ordered[j], ordered[j-1]); j-- {
			ordered[j], ordered[j-1] = ordered[j-1], ordered[j]
		}
	}
	if len(ordered) == 1 {
		return ordered[0].Status
	}
	var active *wmsLegState
	allFinished, allCanceled := true, true
	hasFailed, hasManual := false, false
	for i := range ordered {
		leg := ordered[i]
		if !wmsTerminalStatus(leg.Status) && active == nil {
			active = &ordered[i]
		}
		if leg.Status != wmsStatusFinished {
			allFinished = false
		}
		if leg.Status != wmsStatusCancel {
			allCanceled = false
		}
		switch leg.Status {
		case wmsStatusFailed:
			hasFailed = true
		case wmsStatusFinishedManual:
			hasManual = true
		}
	}
	if allFinished {
		return wmsStatusFinished
	}
	if allCanceled {
		return wmsStatusCancel
	}
	if hasFailed {
		return wmsStatusFailed
	}
	if hasManual {
		return wmsStatusFinishedManual
	}
	if active != nil {
		return active.Status
	}
	// 无活跃腿且终态混合（成功+取消）：按取消收敛，避免把“部分完成”报成 finished。
	return wmsStatusCancel
}

// lessLeg 是腿排序比较（leg_seq 升序，同序号按角色名）。
func lessLeg(a, b wmsLegState) bool {
	if a.LegSeq != b.LegSeq {
		return a.LegSeq < b.LegSeq
	}
	return a.Role < b.Role
}

// ensureWmsLegTx 幂等创建单腿映射（开关打开后才写新表）。
// 存量任务没有映射行时按需补一行 SINGLE，避免依赖一次性数据回填。
func ensureWmsLegTx(ctx context.Context, tx store.Tx, siteID, taskID string) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.wms_task_leg
		 (site_id, source_id, external_task_id, leg_seq, leg_role, task_id)
		 SELECT t.site_id, t.source_id, t.external_task_id, 1, 'SINGLE', t.task_id
		 FROM rcs_core.tasks t
		 WHERE t.task_id=$1 AND t.site_id=$2
		 ON CONFLICT DO NOTHING`, taskID, siteID)
	return err
}

// loadWmsLegStatesTx 读取外部单下所有腿的当前对外状态（按 leg_seq 升序）。
// source_id 由调用方任务行取得：同一外部单的腿必属同一来源。
func loadWmsLegStatesTx(ctx context.Context, tx store.Tx, siteID, sourceID, externalTaskID string) ([]wmsLegState, error) {
	rows, err := tx.Query(ctx,
		`SELECT l.leg_seq, l.leg_role, t.wms_state
		 FROM rcs_core.wms_task_leg l
		 JOIN rcs_core.tasks t ON t.task_id = l.task_id AND t.site_id = l.site_id
		 WHERE l.site_id=$1 AND l.source_id=$2 AND l.external_task_id=$3
		 ORDER BY l.leg_seq`, siteID, sourceID, externalTaskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []wmsLegState
	for rows.Next() {
		var leg wmsLegState
		if err := rows.Scan(&leg.LegSeq, &leg.Role, &leg.Status); err != nil {
			return nil, err
		}
		out = append(out, leg)
	}
	return out, rows.Err()
}

// syncWmsProjectionTx 在状态事件同事务内刷新派生投影（只前进；不进则不动）。
//
// 投影的输入是腿的当前 wms_state，因此必须在任务行已更新之后调用；写入失败与
// 业务同事务回滚，避免“对外投影与腿状态不一致”的中间态。
func (s *Store) syncWmsProjectionTx(ctx context.Context, tx store.Tx, siteID, taskID string) error {
	if !s.controlEnabled() {
		return nil
	}
	if err := ensureWmsLegTx(ctx, tx, siteID, taskID); err != nil {
		return err
	}
	var sourceID, externalID, wmsState string
	var station *string
	var layer *int32
	var vehicle *string
	var opTime *time.Time
	if err := tx.QueryRow(ctx,
		`SELECT source_id, external_task_id, wms_state, wms_station, wms_layer,
		        wms_vehicle_id, wms_op_time
		 FROM rcs_core.tasks WHERE task_id=$1 AND site_id=$2`,
		taskID, siteID).Scan(&sourceID, &externalID, &wmsState, &station, &layer,
		&vehicle, &opTime); err == store.ErrNoRows {
		// 任务不存在（受理前事件）：不写派生投影。
		return nil
	} else if err != nil {
		return err
	}
	legs, err := loadWmsLegStatesTx(ctx, tx, siteID, sourceID, externalID)
	if err != nil {
		return err
	}
	next := aggregateWmsStatus(legs)
	if next == "" {
		next = wmsState
	}
	var current string
	var activeLeg *int
	err = tx.QueryRow(ctx,
		`SELECT wms_status, active_leg_seq FROM rcs_core.wms_task_projection
		 WHERE site_id=$1 AND source_id=$2 AND external_task_id=$3`,
		siteID, sourceID, externalID).Scan(&current, &activeLeg)
	if err != nil && err != store.ErrNoRows {
		return err
	}
	advanced, ok := wmsProjectionAdvance(current, next)
	if !ok {
		// 同值或倒退：不写投影、不发事件（与既有“投影未变化则幂等返回”一致）。
		return nil
	}
	activeSeq := activeLegSeq(legs)
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.wms_task_projection
		 (site_id, source_id, external_task_id, wms_status, projection_version,
		  active_leg_seq, wms_station, wms_layer, wms_vehicle_id, op_time)
		 VALUES ($1,$2,$3,$4,1,$5,$6,$7,$8,$9)
		 ON CONFLICT (site_id, source_id, external_task_id) DO UPDATE
		 SET wms_status=EXCLUDED.wms_status,
		     projection_version=rcs_core.wms_task_projection.projection_version+1,
		     active_leg_seq=EXCLUDED.active_leg_seq,
		     wms_station=EXCLUDED.wms_station,
		     wms_layer=EXCLUDED.wms_layer,
		     wms_vehicle_id=EXCLUDED.wms_vehicle_id,
		     op_time=EXCLUDED.op_time,
		     updated_at=now()`,
		siteID, sourceID, externalID, advanced, activeSeq,
		station, layer, vehicle, opTime); err != nil {
		return err
	}
	return nil
}

// activeLegSeq 返回活跃腿序号（非终态腿中 leg_seq 最小者）；全部终态时返回 nil。
func activeLegSeq(legs []wmsLegState) *int {
	best := 0
	for _, leg := range legs {
		if wmsTerminalStatus(leg.Status) {
			continue
		}
		if best == 0 || leg.LegSeq < best {
			best = leg.LegSeq
		}
	}
	if best == 0 {
		return nil
	}
	return &best
}
