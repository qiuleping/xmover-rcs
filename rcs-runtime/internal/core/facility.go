package core

// D13/D14 设施联动闭环（电梯/门）：设施动作的联锁前置、交接设施资源的按证据释放、
// 跨交接持有保护与跨域容量互斥的可诊断等待。
//
// 边界与约束（25 §1/§8、03 §4、01 等待图扩展设计）：
//   - 不新增表、不新增迁移：容量账本仍是 rcs_core.resource_authorizations.capacity_unit
//     （加上 resource_reservations.capacity_unit 的活跃合计），等待边复用 0032 的
//     类型化持有者维度，释放审计复用 0025 的 released_by_evidence 三列；
//   - 容量互斥不使用冲突组：冲突组只表达物理遮挡与未知保护（OCCUPIED/UNKNOWN），
//     把 RESERVED 纳入组判定会改变 V1.1 通行能力，属未申报行为变更；
//   - 设施资源一律“按证据释放”：超窗只撤销从未放行的普通预约；设施交接预约
//     （handoff_id 非空）必须等现场离开证据（车端可信位置或设施 clear）才释放；
//   - 灰度开关 RCS_CAPACITY_MUTEX_MODE 只到 observe：observe 只写审计与等待边，
//     不改变任何放行结果；enforce 需要边级共享资源绑定（0033），本版解析即拒绝。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/store"
)

// ---------- 容量互斥灰度开关 ----------

// CapacityMutexMode 是设施容量互斥的站点开关（D14 灰度，默认 observe）。
//
//	off：不写容量互斥观测（行为与 V1.1 完全一致）；
//	observe：争用只写审计 traffic_capacity_mutex 与等待边，放行结果不变；
//	enforce：本版不提供（需要 0033 边级共享资源绑定），解析即拒绝，避免误以为已生效。
type CapacityMutexMode string

// 容量互斥模式取值。
const (
	// CapacityMutexOff 关闭观测。
	CapacityMutexOff CapacityMutexMode = "off"
	// CapacityMutexObserve 只观测不改变结果（默认）。
	CapacityMutexObserve CapacityMutexMode = "observe"
	// CapacityMutexEnforce 保留取值用于后续灰度；本版不启用。
	CapacityMutexEnforce CapacityMutexMode = "enforce"
)

// capacityMutexObserveInterval 是 observe 模式 would-block 审计的限频窗口：
// 同一站点同一资源 30 秒内只记一条，避免每轮调度写审计（02 §7）。
const capacityMutexObserveInterval = 30 * time.Second

// ParseCapacityMutexMode 解析站点开关：空值取默认 observe；enforce 明确拒绝。
// 拒绝 enforce 是本次交付的安全约束——在没有边级共享资源绑定的版本里放行
// enforce 会让运维误判容量互斥已强制生效。
func ParseCapacityMutexMode(raw string) (CapacityMutexMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(CapacityMutexObserve):
		return CapacityMutexObserve, nil
	case string(CapacityMutexOff):
		return CapacityMutexOff, nil
	case string(CapacityMutexEnforce):
		return "", fmt.Errorf("RCS_CAPACITY_MUTEX_MODE=enforce 在本版未启用（需要边级共享资源绑定 0033），请使用 observe")
	default:
		return "", fmt.Errorf("RCS_CAPACITY_MUTEX_MODE=%q 非法，取值 off 或 observe", raw)
	}
}

// ConfigureCapacityMutex 注入容量互斥模式（启动时按环境变量解析；零值即 observe）。
func (s *Store) ConfigureCapacityMutex(mode CapacityMutexMode) {
	if mode != CapacityMutexOff {
		mode = CapacityMutexObserve
	}
	s.capacityMutexMode = mode
}

// CapacityMutexMode 返回当前生效的容量互斥模式（诊断与审计用）。
func (s *Store) CapacityMutexMode() CapacityMutexMode {
	if s.capacityMutexMode == "" {
		return CapacityMutexObserve
	}
	return s.capacityMutexMode
}

// ---------- 设施联锁（门 / 电梯） ----------

// 设施联锁动作类别（D13 只覆盖已冻结的两条硬规则）。
const (
	// FacilityActionRequestFloor 选层/呼梯：门未关不得选层。
	FacilityActionRequestFloor = "request_floor"
	// FacilityActionOpenDoor 开门：出口未清空不得开门。
	FacilityActionOpenDoor = "open_door"
)

// 设施联锁判定码（等待边原因与运维诊断共用稳定字符串）。
const (
	// FacilityAllowed 联锁满足。
	FacilityAllowed = "OK"
	// FacilityDoorNotClosed 门未关到位或门通道存在通过证据。
	FacilityDoorNotClosed = "DOOR_NOT_CLOSED"
	// FacilityExitNotClear 出口/出梯落点未清空。
	FacilityExitNotClear = "EXIT_NOT_CLEAR"
	// FacilityEvidenceUnknown 现场证据缺失或过期，按不可证明处理。
	FacilityEvidenceUnknown = "FACILITY_EVIDENCE_UNKNOWN"
	// FacilityActionUnknown 未登记的联锁动作类别。
	FacilityActionUnknown = "FACILITY_ACTION_UNKNOWN"
)

// FacilityInterlockInput 是一次设施动作的联锁前置输入。
type FacilityInterlockInput struct {
	SiteID string
	// HandoffID 是交接单标识（诊断与等待边原因用，可空）。
	HandoffID string
	// Action 取 FacilityActionRequestFloor / FacilityActionOpenDoor。
	Action string
	// DoorResourceID 是门通道资源（选层前置：必须已关/清空）。
	DoorResourceID string
	// ExitResourceID 是出口或出梯落点资源（开门前置：必须已清空）。
	ExitResourceID string
}

// FacilityInterlockVerdict 是联锁判定结果：Allowed=false 时 Code/ResourceID/Detail
// 可直接写入等待边原因与告警，调用方据此等待而不是空转。
type FacilityInterlockVerdict struct {
	Allowed    bool
	Code       string
	ResourceID string
	Detail     string
}

// Reason 返回可诊断的联锁原因文本（写入等待边 reason）。
func (v *FacilityInterlockVerdict) Reason() string {
	if v == nil {
		return ""
	}
	return "facility_interlock:" + v.Code
}

// EvaluateFacilityInterlock 按现场证据判定设施动作前置联锁（只读，不写业务状态）。
//
// 证据来源是 rcs_core.device_occupancy（24 §2.3 资源占用观测）：
//   - request_floor：门通道必须“已清空且新鲜”，否则 DOOR_NOT_CLOSED；
//   - open_door：出口资源必须“已清空且新鲜”，否则 EXIT_NOT_CLEAR。
//
// 无观测、来源不可识别、观测过期一律按“不可证明”拒绝（fail-closed）：不得以
// “没有反馈”替代“已清空”，否则联动失败会被当成成功放行。
func (s *Store) EvaluateFacilityInterlock(ctx context.Context,
	in FacilityInterlockInput) (*FacilityInterlockVerdict, error) {
	if strings.TrimSpace(in.SiteID) == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 设施联锁缺少站点")
	}
	switch in.Action {
	case FacilityActionRequestFloor:
		if strings.TrimSpace(in.DoorResourceID) == "" {
			return nil, status.Error(codes.InvalidArgument,
				"INVALID_REQUEST: 选层联锁缺少门通道资源")
		}
		return s.facilityClearVerdict(ctx, in.SiteID, in.DoorResourceID,
			FacilityDoorNotClosed, "门未关到位或门通道存在通过证据，禁止选层")
	case FacilityActionOpenDoor:
		if strings.TrimSpace(in.ExitResourceID) == "" {
			return nil, status.Error(codes.InvalidArgument,
				"INVALID_REQUEST: 开门联锁缺少出口资源")
		}
		return s.facilityClearVerdict(ctx, in.SiteID, in.ExitResourceID,
			FacilityExitNotClear, "出口未清空，禁止开门")
	default:
		return &FacilityInterlockVerdict{
			Allowed: false, Code: FacilityActionUnknown, ResourceID: "",
			Detail: "未登记的设施联锁动作: " + in.Action,
		}, nil
	}
}

// facilityClearVerdict 把资源占用观测映射为联锁判定：只有 clear 且新鲜才放行，
// 其余（occupied/unknown/无观测/来源不可识别/过期）一律拒绝并给出稳定判定码。
func (s *Store) facilityClearVerdict(ctx context.Context, siteID, resourceID,
	denyCode, denyDetail string) (*FacilityInterlockVerdict, error) {
	obs, err := occupancyObservation(ctx, s.db, siteID, resourceID)
	if err != nil {
		// 读取异常按“不可证明”拒绝，不吞错误也不放行。
		return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 读取设施占用证据失败: %v", err)
	}
	if obs == nil {
		return &FacilityInterlockVerdict{Allowed: false, Code: FacilityEvidenceUnknown,
			ResourceID: resourceID, Detail: denyDetail + "（无占用观测）"}, nil
	}
	if obs.sourceID == "" {
		return &FacilityInterlockVerdict{Allowed: false, Code: FacilityEvidenceUnknown,
			ResourceID: resourceID, Detail: denyDetail + "（观测来源不可识别）"}, nil
	}
	if obs.observedAt.IsZero() || time.Since(obs.observedAt) > occupancyMaxAge {
		return &FacilityInterlockVerdict{Allowed: false, Code: FacilityEvidenceUnknown,
			ResourceID: resourceID, Detail: denyDetail + "（观测已过期）"}, nil
	}
	if obs.occupancy != "clear" {
		return &FacilityInterlockVerdict{Allowed: false, Code: denyCode,
			ResourceID: resourceID, Detail: denyDetail}, nil
	}
	return &FacilityInterlockVerdict{Allowed: true, Code: FacilityAllowed,
		ResourceID: resourceID}, nil
}

// ---------- 设施容量争用诊断 ----------

// FacilityCapacityError 是设施候选容量争用的可诊断原因（D14）：
// 携带资源、容量、已占水位与持有者身份（任务/车辆/预约/交接单），供等待边
// 原因、告警与运维定位；容量口径仍是 capacity_unit 的活跃合计。
type FacilityCapacityError struct {
	ResourceID string
	Capacity   int64
	Used       int64
	Holder     Holder
	Mode       CapacityMutexMode
}

// Error 输出稳定可解析的原因文本（保留原有 CAPACITY_CONFLICT 前缀，兼容既有排查口径）。
func (e *FacilityCapacityError) Error() string {
	if e == nil {
		return "CAPACITY_CONFLICT"
	}
	return fmt.Sprintf(
		"CAPACITY_CONFLICT: 设施资源 %s 容量 %d，活跃占用 %d，持有者 task=%s vehicle=%s reservation=%s handoff=%s（capacityMutexMode=%s）",
		e.ResourceID, e.Capacity, e.Used,
		e.Holder.TaskID, e.Holder.VehicleID, e.Holder.ReservationID, e.Holder.HandoffID, e.Mode)
}

// capacityHolder 返回资源首个活跃预约持有者（与容量水位同一口径）。
func (s *Store) capacityHolder(ctx context.Context, q store.Querier,
	siteID, resourceID string) (Holder, error) {
	var holder Holder
	err := q.QueryRow(ctx,
		`SELECT COALESCE(task_id,''), COALESCE(vehicle_id,''), reservation_id, COALESCE(handoff_id,'')
		 FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND physical_resource_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')
		   AND (state <> 'RESERVED' OR window_end > now() OR hold_state = 'CARGO_HELD')
		 ORDER BY window_start, reservation_id
		 LIMIT 1`, siteID, resourceID).
		Scan(&holder.TaskID, &holder.VehicleID, &holder.ReservationID, &holder.HandoffID)
	if err == store.ErrNoRows {
		return Holder{}, nil
	}
	if err != nil {
		return Holder{}, err
	}
	return holder, nil
}

// recordCapacityMutexObserve 在 observe 模式记录“本应阻塞”的设施容量争用：
// 只写审计与等待边，不改变放行结果；同一 (站点, 资源) 30 秒内限频一条。
func (s *Store) recordCapacityMutexObserve(ctx context.Context, siteID, resourceID,
	taskID, handoffID string, capacity, used int64, holder Holder) {
	mode := s.CapacityMutexMode()
	if mode != CapacityMutexObserve {
		return
	}
	if !s.allowCapacityMutexAudit(siteID + "/" + resourceID) {
		return
	}
	detail, err := json.Marshal(map[string]any{
		"capacityMutexMode": string(mode),
		"resourceId":        resourceID,
		"capacity":          capacity,
		"used":              used,
		"holderTaskId":      holder.TaskID,
		"holderVehicleId":   holder.VehicleID,
		"holderReservation": holder.ReservationID,
		"holderHandoffId":   holder.HandoffID,
		"taskId":            taskID,
		"handoffId":         handoffID,
	})
	if err != nil {
		detail = []byte(`{}`)
	}
	if _, err := s.db.Exec(ctx,
		`INSERT INTO rcs_core.audit_log
		 (site_id, request_id, principal_id, action, object_key, result, detail)
		 VALUES ($1,$2,'rcs-core','traffic_capacity_mutex',$3,'would_block',$4::jsonb)`,
		siteID, newID(), resourceID, string(detail)); err != nil {
		s.logger().Warn("capacity mutex observe audit failed",
			"siteId", siteID, "resourceId", resourceID, "error", err.Error())
	}
}

// allowCapacityMutexAudit 按 (站点, 资源) 限频，返回是否允许写本次观测审计。
func (s *Store) allowCapacityMutexAudit(key string) bool {
	s.capacityMutexAuditMu.Lock()
	defer s.capacityMutexAuditMu.Unlock()
	now := time.Now()
	if s.capacityMutexAuditAt == nil {
		s.capacityMutexAuditAt = make(map[string]time.Time)
	}
	if at, ok := s.capacityMutexAuditAt[key]; ok && now.Sub(at) < capacityMutexObserveInterval {
		return false
	}
	s.capacityMutexAuditAt[key] = now
	return true
}

// ---------- 交接设施资源：按证据释放 ----------

// FacilityReleaseNote 是一条设施交接资源的释放结论（诊断与对账用）：
// Released=true 时 Evidence 是写入 released_by_evidence 的证据摘要；
// Released=false 时 Reason 是保持保护的稳定原因码（容量继续计入）。
type FacilityReleaseNote struct {
	ResourceID    string
	ReservationID string
	Released      bool
	Evidence      string
	Reason        string
}

// releaseHandoffFacilitiesTx 在交接提交事务内按现场离开证据释放设施交接预约（D13）。
//
// 判定口径与 settleOccupancy 一致（R03 / ACC-R03-00）：车端可信位置已到达授权出口，
// 或设施 clear 观测发生在 entered_at 之后且授权版本不落后，才写 released_by_evidence；
// 证据不足时保持预约活跃并落 protection_reason（容量继续计入），绝不按窗口时间释放。
// 从未放行的 RESERVED 预约不在本函数处理（撤销走 AbortHandoff）。
func (s *Store) releaseHandoffFacilitiesTx(ctx context.Context, tx store.Tx, siteID, handoffID,
	taskID, vehicleID string) ([]FacilityReleaseNote, map[string]bool, error) {
	affected := make(map[string]bool)
	rows, err := tx.Query(ctx,
		`SELECT reservation_id, physical_resource_id, authorization_version, entered_at
		 FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND handoff_id=$2
		   AND state IN ('ENTER_GRANTED','OCCUPIED','UNKNOWN')
		 ORDER BY physical_resource_id
		 FOR UPDATE`, siteID, handoffID)
	if err != nil {
		return nil, nil, err
	}
	type facilityReservation struct {
		id, resourceID string
		authVersion    int64
		enteredAt      *time.Time
	}
	var pending []facilityReservation
	for rows.Next() {
		var r facilityReservation
		if err := rows.Scan(&r.id, &r.resourceID, &r.authVersion, &r.enteredAt); err != nil {
			rows.Close()
			return nil, nil, err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(pending) == 0 {
		return nil, affected, nil
	}
	// 授权段提供“资源 → 出口节点”的判据（与任务终态结算同源）。
	segments, err := taskAuthorizedSegments(ctx, tx, siteID, taskID)
	if err != nil {
		return nil, nil, err
	}
	notes := make([]FacilityReleaseNote, 0, len(pending))
	for _, r := range pending {
		evidence, reason := s.departureEvidence(ctx, tx, siteID, segments, vehicleID,
			r.resourceID, r.authVersion, r.enteredAt)
		if evidence != "" {
			if err := releaseReservation(ctx, tx, siteID, r.id, evidence); err != nil {
				return nil, nil, err
			}
			affected[r.resourceID] = true
			notes = append(notes, FacilityReleaseNote{
				ResourceID: r.resourceID, ReservationID: r.id, Released: true, Evidence: evidence,
			})
			continue
		}
		if reason == "" {
			reason = "DEPARTURE_UNPROVEN"
		}
		// 保持保护：设施资源不得因交接提交被“顺手释放”，容量水位不下降。
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.resource_reservations
			 SET protection_reason=$3, protected_since=COALESCE(protected_since, now()),
			     updated_at=now()
			 WHERE reservation_id=$1 AND site_id=$2`,
			r.id, siteID, reason); err != nil {
			return nil, nil, err
		}
		notes = append(notes, FacilityReleaseNote{
			ResourceID: r.resourceID, ReservationID: r.id, Released: false, Reason: reason,
		})
	}
	return notes, affected, nil
}
