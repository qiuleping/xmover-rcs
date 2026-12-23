package core

// 站点生产状态、降级授权与 HA 门禁（D18）：把 20双机接管设计.md §4.1 的五状态
// 与四阶段映射、§4.3 本地门禁、§6.1 四档保护、§7.1 降级授权落成可持久化、
// 可审计的实现。门禁判定顺序：代次 → 模式与保护档 → 生产租约 → 门禁文件
// （boot_id/站点/代次/到期运行时复核）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
	"rcs.local/runtime/internal/store"
)

// 降级授权有效期（20 §7.1 U7）：默认 30 分钟，最长 60 分钟，不自动续期。
const (
	DefaultDegradedAuthTTL = 30 * time.Minute
	MaxDegradedAuthTTL     = 60 * time.Minute
)

// 降级授权状态。
const (
	degradedStateActive  = "active"
	degradedStateExpired = "expired"
	degradedStateRevoked = "revoked"
)

// DegradedGrant 是一条降级授权记录（20 §7.1 site_epoch/degradation_grants）。
type DegradedGrant struct {
	GrantID         string
	SiteID          string
	Scope           ha.DegradedScope
	TimelineID      uint64
	SiteEpoch       uint64
	ProtectionLevel string
	Reason          string
	RequestedBy     string
	ApprovedBy      []string
	Ticket          string
	GrantedAt       time.Time
	ExpiresAt       time.Time
	RevokedAt       *time.Time
	State           string
	Evidence        map[string]any
}

// ValidAt 判断授权在给定时点、站点代次与时间线下是否可用；返回不可用原因。
func (g *DegradedGrant) ValidAt(now time.Time, epoch, timeline uint64) (bool, string) {
	if g == nil {
		return false, "none"
	}
	if g.State != degradedStateActive {
		return false, "state:" + g.State
	}
	if !g.ExpiresAt.After(now) {
		return false, "expired"
	}
	if g.SiteEpoch != epoch {
		return false, "epoch-mismatch"
	}
	if g.TimelineID != 0 && timeline != 0 && g.TimelineID != timeline {
		return false, "timeline-mismatch"
	}
	return true, ""
}

// DegradedGrantInput 是授予降级授权的输入：双签审批人至少两名且不同、禁止自批；
// 范围为域/设施组/区域白名单与允许动作；TTL 默认 30 分钟、最长 60 分钟。
type DegradedGrantInput struct {
	GrantID         string
	SiteID          string
	Scope           ha.DegradedScope
	ProtectionLevel string
	Reason          string
	RequestedBy     string
	ApprovedBy      []string
	Ticket          string
	TTL             time.Duration
	Evidence        map[string]any
}

// GrantDegradedAuthorization 授予降级授权：绑定站点、时间线、当前站点代次、
// 范围与过期时间。同 ID 同参幂等返回已有记录，异参冲突；授权写门禁台账与审计。
func (s *Store) GrantDegradedAuthorization(ctx context.Context,
	in DegradedGrantInput) (*DegradedGrant, error) {
	if in.GrantID == "" || in.SiteID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少授权 ID 或站点")
	}
	protection := strings.TrimSpace(in.ProtectionLevel)
	if protection != ha.ProtectionDegraded {
		return nil, status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: 降级保护档只允许 DEGRADED，收到 %q", protection)
	}
	if strings.TrimSpace(in.Reason) == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 降级授权必须写明原因")
	}
	approved := normalizeApprovers(in.ApprovedBy)
	// 20 §7.1 U6：值班运维负责人 + 站点业务负责人，至少两名不同审批人，禁止自批。
	if len(approved) < 2 {
		return nil, status.Error(codes.InvalidArgument,
			"INVALID_REQUEST: 降级授权需要两名不同审批人双签")
	}
	requestedBy := strings.TrimSpace(in.RequestedBy)
	for _, a := range approved {
		if a == requestedBy {
			return nil, status.Error(codes.InvalidArgument,
				"INVALID_REQUEST: 降级授权禁止自批（申请人不能作为审批人）")
		}
	}
	ttl := in.TTL
	if ttl <= 0 {
		ttl = DefaultDegradedAuthTTL
	}
	if ttl > MaxDegradedAuthTTL {
		return nil, status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: 降级授权有效期 %s 超过上限 %s", ttl, MaxDegradedAuthTTL)
	}
	scope := in.Scope.Normalize()
	if !scope.InFlightOnly && len(scope.Domains) == 0 &&
		len(scope.FacilityGroups) == 0 && len(scope.Areas) == 0 &&
		len(scope.AllowedActions) == 0 {
		// 未声明范围时按 U5 默认：只保已受理/在途任务。
		scope.InFlightOnly = true
	}
	scopeJSON, err := json.Marshal(scope)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 授权范围编码失败: %v", err)
	}
	approvedJSON, err := json.Marshal(approved)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 审批人编码失败: %v", err)
	}
	evidence := in.Evidence
	if evidence == nil {
		evidence = map[string]any{}
	}
	evidenceJSON, _ := json.Marshal(evidence)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('rcs-degraded-grant:'||$1))`, in.SiteID); err != nil {
		return nil, err
	}

	// 授权必须绑定站点当前代次与时间线；晋升后旧授权不得复用。
	snap, err := s.loadEpochSnapshot(ctx, tx, in.SiteID)
	if err != nil {
		return nil, err
	}
	// 幂等：同授权 ID 已存在时比对范围/保护档/审批人/代次，同参返回已有记录；
	// 续期等于新授权（新 grant_id + 重新审批），不允许原地延长（20 §7.1 规则 4）。
	existing, found, err := queryDegradedGrant(ctx, tx, in.GrantID)
	if err != nil {
		return nil, err
	}
	if found {
		if existing.SiteID != in.SiteID || existing.ProtectionLevel != protection ||
			existing.SiteEpoch != snap.Epoch || existing.TimelineID != snap.TimelineID ||
			!sameStringSet(existing.ApprovedBy, approved) ||
			!sameScope(existing.Scope, scope) {
			return nil, status.Error(codes.AlreadyExists,
				"IDEMPOTENCY_CONFLICT: 同授权 ID 异参或跨代次")
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return existing, nil
	}

	now := time.Now().UTC()
	expiresAt := now.Add(ttl)
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.degradation_grants
		 (grant_id, site_id, epoch, timeline_id, scope, reason, requested_by,
		  approved_by, ticket, granted_at, expires_at, state, evidence, protection_level)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,
		         ARRAY(SELECT jsonb_array_elements_text($8::jsonb)),$9,$10,$11,'active',$12,$13)`,
		in.GrantID, in.SiteID, snap.Epoch, int64(snap.TimelineID), scopeJSON,
		in.Reason, nullableString(requestedBy), approvedJSON, nullableString(in.Ticket),
		now, expiresAt, evidenceJSON, protection); err != nil {
		return nil, err
	}
	epoch := snap.Epoch
	if err := recordGateEventTx(ctx, tx, &GateEventInput{
		SiteID: in.SiteID, Gate: "degraded-grant", Operation: "ha.degrade.grant",
		Decision: gateDecisionTransition, Reason: "授予降级授权",
		Epoch: &epoch, Actor: requestedBy,
		Approver: strings.Join(approved, ","), Ticket: in.Ticket, ExpiresAt: &expiresAt,
		Detail: map[string]any{
			"grantId": in.GrantID, "scope": scope, "protectionLevel": protection,
			"approvedBy": approved, "expiresAt": expiresAt,
		},
	}); err != nil {
		return nil, err
	}
	if err := recordAuditTx(ctx, tx, in.SiteID, &rcsv1.AuditRecord{
		PrincipalId: requestedBy, Action: "ha.degrade.grant",
		ObjectKey: in.GrantID, Result: auditResultOK,
		Detail: string(evidenceJSON),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &DegradedGrant{
		GrantID: in.GrantID, SiteID: in.SiteID, Scope: scope,
		TimelineID: snap.TimelineID, SiteEpoch: snap.Epoch,
		ProtectionLevel: protection, Reason: in.Reason, RequestedBy: requestedBy,
		ApprovedBy: approved, Ticket: in.Ticket,
		GrantedAt: now, ExpiresAt: expiresAt, State: degradedStateActive,
	}, nil
}

// GetActiveDegradedGrant 返回站点最近一条未过期且状态为 active 的授权。
func (s *Store) GetActiveDegradedGrant(ctx context.Context,
	siteID string) (*DegradedGrant, bool, error) {
	return queryLatestActiveDegradedGrant(ctx, s.db, siteID, time.Now().UTC())
}

// RevokeDegradedAuthorization 撤销降级授权（撤销立即生效并转 WRITE_PAUSED）。
func (s *Store) RevokeDegradedAuthorization(ctx context.Context,
	siteID, grantID, actor, reason string) error {
	if siteID == "" || grantID == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点或授权 ID")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx,
		`UPDATE rcs_core.degradation_grants
		 SET state='revoked', revoked_at=now()
		 WHERE site_id=$1 AND grant_id=$2 AND state='active'`,
		siteID, grantID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return status.Error(codes.NotFound, "AUTHORIZATION_NOT_FOUND: 无有效降级授权")
	}
	if err := recordGateEventTx(ctx, tx, &GateEventInput{
		SiteID: siteID, Gate: "degraded-grant", Operation: "ha.degrade.revoke",
		Decision: gateDecisionTransition, Reason: reason, Actor: actor,
		Approver: actor, Detail: map[string]any{"grantId": grantID},
	}); err != nil {
		return err
	}
	if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
		PrincipalId: actor, Action: "ha.degrade.revoke",
		ObjectKey: grantID, Result: auditResultOK,
		Detail: fmt.Sprintf(`{"reason":%q}`, reason),
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	// 撤销后若站点仍处于降级主用，立即转停写（20 §7.1 规则 3）。
	if state, serr := s.GetProductionState(ctx, siteID); serr == nil &&
		state.Mode == ha.ModeActiveDegraded {
		if _, err := s.SetProductionState(ctx, ProductionStateInput{
			SiteID: siteID, Mode: ha.ModeWritePaused, ProtectionLevel: ha.ProtectionPaused,
			Reason: "降级授权被撤销，关键写入暂停", Actor: actor,
			LeaseToken: state.LeaseToken,
		}); err != nil {
			return err
		}
	}
	return nil
}

// ProductionState 是站点生产状态视图（20 §14.2：五状态 + RECONCILING 子阶段）。
type ProductionState struct {
	SiteID          string
	Mode            string
	ReconcilePhase  string
	ProtectionLevel string
	Reason          string
	SiteEpoch       uint64
	LeaseToken      string
	DegradedGrantID string
	UpdatedBy       string
	UpdatedAt       time.Time
	Exists          bool
}

// ProductionStateInput 是生产状态迁移输入。
type ProductionStateInput struct {
	SiteID          string
	Mode            string
	ReconcilePhase  string
	ProtectionLevel string
	Reason          string
	Actor           string
	LeaseToken      string
	DegradedGrantID string
	// HolderBootID 是发起状态迁移的本节点启动标识：站点级生产状态只允许当前
	// 生产租约持有者改写，失权节点（如旧主复电后重新 bootstrap）只能保持节点
	// 本地待命判定，不得把站点状态覆盖成 STANDBY（D19-BUG-02）。
	// 空值表示运维/兼容路径，不做持有者校验。
	HolderBootID string
}

// GetProductionState 返回站点生产状态；缺行时 Exists=false（调用方按部署方式判定）。
func (s *Store) GetProductionState(ctx context.Context, siteID string) (ProductionState, error) {
	var st ProductionState
	var leaseToken, grantID, updatedBy *string
	err := s.db.QueryRow(ctx,
		`SELECT site_id, mode, coalesce(reconcile_phase,''), protection_level, reason,
		        site_epoch, lease_token, degraded_grant_id, updated_by, updated_at
		 FROM rcs_core.site_production_states WHERE site_id=$1`, siteID).
		Scan(&st.SiteID, &st.Mode, &st.ReconcilePhase, &st.ProtectionLevel, &st.Reason,
			&st.SiteEpoch, &leaseToken, &grantID, &updatedBy, &st.UpdatedAt)
	if err == store.ErrNoRows {
		return ProductionState{SiteID: siteID}, nil
	}
	if err != nil {
		return ProductionState{}, err
	}
	st.Exists = true
	if leaseToken != nil {
		st.LeaseToken = *leaseToken
	}
	if grantID != nil {
		st.DegradedGrantID = *grantID
	}
	if updatedBy != nil {
		st.UpdatedBy = *updatedBy
	}
	return st, nil
}

// ErrProductionStateHeld 表示站点级生产状态由其他启动实例（当前生产租约持有者）
// 维护：失权节点不得改写站点状态（D19-BUG-02）。
var ErrProductionStateHeld = errors.New("PRODUCTION_STATE_HELD")

// SetProductionState 迁移站点生产状态：校验模式、RECONCILING 子阶段与保护档组合，
// 生产状态要求有效租约，降级状态要求有效的 DEGRADED 授权；同事务写门禁台账与审计。
//
// 站点级状态只由当前生产租约持有者改写：租约被其他 boot 持有时，本节点传入
// HolderBootID 的写入返回 ErrProductionStateHeld 并零写入，避免旧主复电后的
// bootstrap 用 STANDBY 覆盖在线节点的 ACTIVE_SYNC（D19-BUG-02）。
func (s *Store) SetProductionState(ctx context.Context, in ProductionStateInput) (ProductionState, error) {
	if in.SiteID == "" {
		return ProductionState{}, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点")
	}
	if !ha.ValidMode(in.Mode) || !ha.ValidProtection(in.ProtectionLevel) {
		return ProductionState{}, status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: 生产模式 %q 或保护档 %q 非法", in.Mode, in.ProtectionLevel)
	}
	if in.Mode == ha.ModeReconciling && !ha.ValidReconcilePhase(in.ReconcilePhase) {
		return ProductionState{}, status.Error(codes.InvalidArgument,
			"INVALID_REQUEST: RECONCILING 必须指定 data/ingress 子阶段")
	}
	if !ha.ValidProtectionTierForMode(in.Mode, in.ProtectionLevel) {
		return ProductionState{}, status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: 模式 %s 与保护档 %s 不匹配", in.Mode, in.ProtectionLevel)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return ProductionState{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('rcs-production-state:'||$1))`, in.SiteID); err != nil {
		return ProductionState{}, err
	}
	// 与取得租约共用同一把锁：租约取得与站点状态写入串行化，持有者判定不会
	// 落在「旧主读到过期租约、新主随后取得」的窗口里（D19-BUG-02）。
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('rcs-production-lease:'||$1))`, in.SiteID); err != nil {
		return ProductionState{}, err
	}

	snap, err := s.loadEpochSnapshot(ctx, tx, in.SiteID)
	if err != nil {
		return ProductionState{}, err
	}
	now := time.Now().UTC()
	lease, leaseFound, err := queryLease(ctx, tx, in.SiteID)
	if err != nil {
		return ProductionState{}, err
	}
	if leaseFound && lease.Active(now) && in.HolderBootID != "" && lease.BootID != in.HolderBootID {
		return ProductionState{}, fmt.Errorf(
			"%w: 站点生产租约由 boot_id %s 持有至 %s，本节点 %s 不得改写站点生产状态",
			ErrProductionStateHeld, lease.BootID,
			lease.ExpiresAt.Format(time.RFC3339), in.HolderBootID)
	}
	leaseToken := ""
	grantID := ""
	if in.Mode == ha.ModeActiveSync || in.Mode == ha.ModeActiveDegraded {
		if !leaseFound || !lease.Active(now) {
			return ProductionState{}, status.Error(codes.FailedPrecondition,
				"NOT_PRODUCER: 未持有有效生产租约，不能进入 "+in.Mode)
		}
		if in.LeaseToken != "" && in.LeaseToken != lease.LeaseToken {
			return ProductionState{}, status.Error(codes.FailedPrecondition,
				"NOT_PRODUCER: 租约令牌不匹配")
		}
		leaseToken = lease.LeaseToken
	}
	if in.Mode == ha.ModeActiveDegraded {
		grant, found, err := queryDegradedGrant(ctx, tx, in.DegradedGrantID)
		if err != nil {
			return ProductionState{}, err
		}
		if in.DegradedGrantID == "" || !found {
			grant, found, err = queryLatestActiveDegradedGrant(ctx, tx, in.SiteID, now)
			if err != nil {
				return ProductionState{}, err
			}
		}
		if !found {
			return ProductionState{}, status.Error(codes.FailedPrecondition,
				"DEGRADED_AUTH_REQUIRED: 没有可用的降级授权")
		}
		if ok, reason := grant.ValidAt(now, snap.Epoch, snap.TimelineID); !ok {
			if reason == "expired" {
				return ProductionState{}, status.Error(codes.FailedPrecondition,
					"DEGRADED_AUTH_EXPIRED: 降级授权已过期，应进入 WRITE_PAUSED")
			}
			return ProductionState{}, status.Errorf(codes.FailedPrecondition,
				"DEGRADED_AUTH_REQUIRED: 降级授权不可用（%s）", reason)
		}
		grantID = grant.GrantID
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.site_production_states
		 (site_id, mode, reconcile_phase, protection_level, reason, site_epoch,
		  lease_token, degraded_grant_id, updated_by, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,now())
		 ON CONFLICT (site_id) DO UPDATE
		 SET mode=$2, reconcile_phase=$3, protection_level=$4, reason=$5, site_epoch=$6,
		     lease_token=$7, degraded_grant_id=$8, updated_by=$9, updated_at=now()`,
		in.SiteID, in.Mode, nullableString(in.ReconcilePhase), in.ProtectionLevel,
		in.Reason, snap.Epoch, nullableString(leaseToken), nullableString(grantID),
		nullableString(in.Actor)); err != nil {
		return ProductionState{}, err
	}
	// 租约行同步模式与档位（20 §4.2 表结构），供跨节点状态展示与事务内复核。
	// 租约 mode 只允许 ACTIVE/PAUSED/DEGRADED，需与五状态做映射。
	if leaseToken != "" {
		if _, err := tx.Exec(ctx,
			`UPDATE rcs_core.site_production_lease
			 SET mode=$3, protection_tier=$4, grant_id=$5
			 WHERE site_id=$1 AND lease_token=$2`,
			in.SiteID, leaseToken, leaseModeForState(in.Mode), in.ProtectionLevel,
			nullableString(grantID)); err != nil {
			return ProductionState{}, err
		}
	}
	epoch := snap.Epoch
	if err := recordGateEventTx(ctx, tx, &GateEventInput{
		SiteID: in.SiteID, Gate: "production-state", Operation: "ha.state.transition",
		Decision: gateDecisionTransition, Reason: in.Reason, Actor: in.Actor,
		Epoch: &epoch, LeaseToken: leaseToken,
		Detail: map[string]any{
			"mode": in.Mode, "reconcilePhase": in.ReconcilePhase,
			"protectionLevel": in.ProtectionLevel, "degradedGrantId": grantID,
		},
	}); err != nil {
		return ProductionState{}, err
	}
	if err := recordAuditTx(ctx, tx, in.SiteID, &rcsv1.AuditRecord{
		PrincipalId: in.Actor, Action: "ha.production.state",
		ObjectKey: "site:" + in.SiteID, Result: auditResultOK,
		Detail: fmt.Sprintf(
			`{"mode":%q,"reconcilePhase":%q,"protectionLevel":%q,"reason":%q}`,
			in.Mode, in.ReconcilePhase, in.ProtectionLevel, in.Reason),
	}); err != nil {
		return ProductionState{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ProductionState{}, err
	}
	return ProductionState{
		SiteID: in.SiteID, Mode: in.Mode, ReconcilePhase: in.ReconcilePhase,
		ProtectionLevel: in.ProtectionLevel, Reason: in.Reason, SiteEpoch: snap.Epoch,
		LeaseToken: leaseToken, DegradedGrantID: grantID,
		UpdatedBy: in.Actor, UpdatedAt: now, Exists: true,
	}, nil
}

// leaseModeForState 把五状态映射为租约允许的 mode 枚举。
func leaseModeForState(mode string) string {
	switch mode {
	case ha.ModeActiveSync:
		return "ACTIVE"
	case ha.ModeActiveDegraded:
		return "DEGRADED"
	default:
		return "PAUSED"
	}
}

// HAView 是一次门禁判定所需的站点快照。
type HAView struct {
	SiteID      string
	Epoch       uint64
	HasEpoch    bool
	Enforcement string
	TimelineID  uint64
	State       ProductionState
	Lease       *ProductionLease
	Grant       *DegradedGrant
}

// LoadHAView 读取站点代次、策略、生产状态、租约与降级授权（按状态绑定的 ID）。
func (s *Store) LoadHAView(ctx context.Context, siteID string) (HAView, error) {
	snap, err := s.loadEpochSnapshot(ctx, s.db, siteID)
	if err != nil {
		return HAView{}, err
	}
	state, err := s.GetProductionState(ctx, siteID)
	if err != nil {
		return HAView{}, err
	}
	lease, _, err := queryLease(ctx, s.db, siteID)
	if err != nil {
		return HAView{}, err
	}
	// 降级判定优先使用状态绑定的授权 ID：站点可能先后授予多条授权，
	// 必须按当前生效的那条核对有效期与代次，不能简单取到期最晚的一条。
	var grant *DegradedGrant
	if state.DegradedGrantID != "" {
		grant, _, err = queryDegradedGrant(ctx, s.db, state.DegradedGrantID)
		if err != nil {
			return HAView{}, err
		}
	}
	if grant == nil {
		grant, _, err = queryLatestDegradedGrant(ctx, s.db, siteID)
		if err != nil {
			return HAView{}, err
		}
	}
	return HAView{
		SiteID: siteID, Epoch: snap.Epoch, HasEpoch: snap.HasEpoch,
		Enforcement: snap.Enforcement, TimelineID: snap.TimelineID,
		State: state, Lease: lease, Grant: grant,
	}, nil
}

// HAConfig 是核心 HA 运行时配置（20 §11.2）。
type HAConfig struct {
	Enabled      bool          // 启用后按生产状态与门禁文件严格判定
	Mode         string        // active/standby（standby 不取得租约、不分配代次）
	SiteID       string        // 站点标识
	GateDir      string        // /run/rcs-ha 目录
	BootID       string        // 当前启动标识（空则从环境/内核读取）
	NodeID       string        // 节点标识（审计与租约展示）
	LeaseTTL     time.Duration // 生产租约有效期（缺省 6s）
	Heartbeat    time.Duration // 续约周期（缺省 2s）
	Allocator    string        // script/core（接管脚本优先，核心兜底）
	AutoActivate bool          // 启动即进入 ACTIVE_SYNC（仅开发/演练；生产由运维显式开放）
}

// HAGuard 是核心的 HA 门禁运行时：读取门禁文件、复核 boot_id/站点/代次/到期，
// 按生产状态与租约判定操作是否放行。
type HAGuard struct {
	store  *Store
	cfg    HAConfig
	gates  *ha.Checker
	logger *slog.Logger
	bootID string
	// epoch 是本进程启动接管时确认的权威站点代次：提交事务内与库内
	// current_site_epoch 比对，新主晋升后旧进程仍持旧代次即为脑裂证据
	// （D18 加固，20 §3.4：不能只信本地库与入口值）。
	epoch atomic.Uint64
}

// NewHAGuard 构造 HA 门禁运行时并解析当前 boot_id。
func NewHAGuard(store *Store, cfg HAConfig, logger *slog.Logger) *HAGuard {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(&discardWriter{}, nil))
	}
	guard := &HAGuard{store: store, cfg: cfg, gates: ha.NewChecker(cfg.GateDir), logger: logger}
	bootID := strings.TrimSpace(cfg.BootID)
	if bootID == "" {
		if v, err := ha.CurrentBootID(); err == nil {
			bootID = strings.TrimSpace(v)
		} else {
			logger.Warn("read boot_id failed", "error", err)
		}
	}
	guard.bootID = bootID
	// 门禁读取器与运行时使用同一 boot_id（cfg 显式注入时不再回读内核）。
	guard.gates.SetBootIDFunc(func() (string, error) { return guard.bootID, nil })
	return guard
}

// Enabled 返回是否启用严格 HA 判定。
func (g *HAGuard) Enabled() bool { return g != nil && g.cfg.Enabled }

// CurrentEpoch 返回本进程在启动接管时确认的权威站点代次（D18 加固）。
// 未启用 HA 或代次尚未确认（备库/待命/证据不可用）时 ok=false。
func (g *HAGuard) CurrentEpoch() (uint64, bool) {
	if !g.Enabled() {
		return 0, false
	}
	e := g.epoch.Load()
	return e, e != 0
}

// setEpoch 记录本进程权威代次：只增不减（R2），零值与回退一律忽略，避免
// 误把旧代次写回缓存而放宽栅栏。
func (g *HAGuard) setEpoch(epoch uint64) {
	if epoch == 0 {
		return
	}
	for {
		current := g.epoch.Load()
		if epoch <= current {
			return
		}
		if g.epoch.CompareAndSwap(current, epoch) {
			return
		}
	}
}

// BootID 返回本进程使用的启动标识。
func (g *HAGuard) BootID() string { return g.bootID }

// SiteID 返回站点标识。
func (g *HAGuard) SiteID() string { return g.cfg.SiteID }

// Attach 把门禁运行时挂到存储，使内部工作者路径（发令许可、Outbox 投递、
// 会话登记、激活）与 gRPC 入口使用同一判定。
func (g *HAGuard) Attach() { g.store.ha = g }

// GateEpoch 返回门禁文件声明的站点代次（供接入进程携带 dispatchEpoch）。
func (g *HAGuard) GateEpoch(gate string) *uint64 {
	return g.gates.EpochOf(gate)
}

// GateStatus 返回两个门禁的读取快照（运维状态展示）。
func (g *HAGuard) GateStatus() map[string]ha.GateReading {
	return g.gates.Status()
}

// Authorize 按站点生产状态、租约与门禁文件判定操作是否放行。
// 拒绝时写门禁台账（尽力而为），降级授权过期时顺带转 WRITE_PAUSED。
func (g *HAGuard) Authorize(ctx context.Context, op, actor string) error {
	if !g.Enabled() {
		return nil
	}
	view, err := g.store.LoadHAView(ctx, g.cfg.SiteID)
	if err != nil {
		return status.Errorf(codes.Unavailable, "HA_STATE_UNAVAILABLE: 读取生产状态失败: %v", err)
	}
	now := time.Now().UTC()
	mode := view.State.Mode
	protection := view.State.ProtectionLevel
	phase := view.State.ReconcilePhase
	if !view.State.Exists || mode == "" {
		// 启用 HA 但未登记生产状态：安全默认待命，由接管流程写入状态后放行。
		mode = ha.ModeStandby
	}
	// 无有效租约即 STANDBY（20 §4.1 角色判定函数），存储状态不覆盖运行时事实。
	leaseHeld := view.Lease != nil && view.Lease.Active(now) &&
		view.Lease.BootID == g.bootID
	if !leaseHeld && mode != ha.ModeStandby {
		mode = ha.ModeStandby
		protection = ha.ProtectionPaused
		phase = ""
	}
	if protection == "" || mode == ha.ModeStandby {
		protection = ha.ProtectionForMode(mode)
	}
	decision := ha.Decision{
		Mode: mode, ReconcilePhase: phase, Protection: protection, LeaseHeld: leaseHeld,
	}
	if view.Grant != nil {
		decision.Scope = view.Grant.Scope
		ok, reason := view.Grant.ValidAt(now, view.Epoch, view.TimelineID)
		decision.DegradedValid = ok
		decision.DegradedReason = reason
	} else {
		decision.DegradedReason = "none"
	}

	if denial := ha.Allow(decision, op); denial != nil {
		g.recordDenial(ctx, op, actor, view, mode, protection, phase, denial)
		// 降级授权过期：按 20 §7.1 规则 3 自动转停写（重复请求不再重复迁移）。
		if d, ok := denial.(*ha.Denial); ok && d.Code == ha.CodeDegradedExpired &&
			mode == ha.ModeActiveDegraded {
			g.pauseOnDegradedExpiry(ctx, view, actor)
		}
		return denialStatus(denial)
	}

	// 门禁文件运行时复核（20 §4.3 规则 4）：入口写看 ingress，发令/领取/激活看 dispatch。
	// WRITE_PAUSED 与 RECONCILING(ingress) 下已提交 Outbox 的幂等投递按 U9 例外，
	// 只校验租约/代次/事件幂等键（接入对账期 dispatch 门禁可能尚未创建）。
	gate := gateForOp(op)
	skipGate := isOutboxOp(op) &&
		(mode == ha.ModeWritePaused ||
			(mode == ha.ModeReconciling && phase == ha.ReconcilePhaseIngress))
	if gate != "" && !skipGate {
		if _, err := g.gates.Check(gate, g.cfg.SiteID, &view.Epoch); err != nil {
			g.recordDenial(ctx, op, actor, view, mode, protection, phase, err)
			return denialStatus(err)
		}
	}
	return nil
}

// isOutboxOp 判断是否为已提交 Outbox 的投递操作。
func isOutboxOp(op string) bool {
	return op == ha.OpOutboxClaim || op == ha.OpOutboxConfirm || op == ha.OpConsoleResend
}

// recordDenial 记录门禁拒绝事件（尽力而为，不改变业务错误）。
func (g *HAGuard) recordDenial(ctx context.Context, op, actor string, view HAView,
	mode, protection, phase string, err error) {
	detail := map[string]any{
		"mode": mode, "protectionLevel": protection, "reconcilePhase": phase,
	}
	reason := err.Error()
	code := ha.CodeGateDenied
	var denial *ha.Denial
	if errors.As(err, &denial) {
		code = denial.Code
		reason = denial.Detail
		detail["code"] = denial.Code
	}
	if gerr := g.store.RecordGateEvent(ctx, &GateEventInput{
		SiteID: g.cfg.SiteID, Gate: gateForOp(op), Operation: op,
		Decision: gateDecisionDeny, Reason: code + ": " + reason,
		BootID: g.bootID, Epoch: &view.Epoch, Actor: actor, Detail: detail,
	}); gerr != nil {
		g.logger.Warn("ha gate event write failed", "operation", op, "error", gerr)
	}
}

// pauseOnDegradedExpiry 把过期的降级授权置 expired，并落为 WRITE_PAUSED。
func (g *HAGuard) pauseOnDegradedExpiry(ctx context.Context, view HAView, actor string) {
	if view.Grant != nil {
		if err := g.store.expireDegradedGrant(ctx, g.cfg.SiteID, view.Grant.GrantID, actor); err != nil {
			g.logger.Warn("expire degraded grant failed", "error", err)
		}
	}
	_, err := g.store.SetProductionState(ctx, ProductionStateInput{
		SiteID: g.cfg.SiteID, Mode: ha.ModeWritePaused,
		ProtectionLevel: ha.ProtectionPaused,
		Reason:          "降级授权已过期，关键写入暂停",
		Actor:           actor, LeaseToken: view.State.LeaseToken,
		HolderBootID: g.bootID,
	})
	if err != nil {
		g.logger.Warn("pause on degraded expiry failed", "error", err)
	}
}

// ActivateProduction 在接入对账完成、双门禁通过且业务探针通过后进入 ACTIVE_SYNC。
// 生产入口由运维/演练显式调用，核心不在启动时自动开放（20 §9.1 第 11 步）。
func (g *HAGuard) ActivateProduction(ctx context.Context, actor, tier string) error {
	if !g.Enabled() {
		return nil
	}
	if tier == "" {
		tier = ha.ProtectionAsyncWAL
	}
	if tier != ha.ProtectionSyncCritical && tier != ha.ProtectionAsyncWAL {
		return status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: ACTIVE_SYNC 保护档只允许 SYNC_CRITICAL/ASYNC_WAL")
	}
	view, err := g.store.LoadHAView(ctx, g.cfg.SiteID)
	if err != nil {
		return err
	}
	if view.State.Mode != ha.ModeReconciling && view.State.Mode != ha.ModeWritePaused {
		return status.Errorf(codes.FailedPrecondition,
			"SITE_NOT_READY: 当前模式 %s 不允许开放生产", view.State.Mode)
	}
	// 两个门禁都必须通过：入口已恢复不代表派发已批准。
	if _, err := g.gates.Check(ha.GateIngress, g.cfg.SiteID, &view.Epoch); err != nil {
		return denialStatus(err)
	}
	if _, err := g.gates.Check(ha.GateDispatch, g.cfg.SiteID, &view.Epoch); err != nil {
		return denialStatus(err)
	}
	lease, found, err := g.store.GetProductionLease(ctx, g.cfg.SiteID)
	if err != nil {
		return err
	}
	if !found || !lease.Active(time.Now().UTC()) || lease.BootID != g.bootID {
		return status.Error(codes.FailedPrecondition,
			"NOT_PRODUCER: 未持有有效生产租约，不能开放生产")
	}
	// R2：租约与门禁校验通过后才刷新权威代次（只增不减），避免失败路径放宽栅栏。
	g.setEpoch(view.Epoch)
	_, err = g.store.SetProductionState(ctx, ProductionStateInput{
		SiteID: g.cfg.SiteID, Mode: ha.ModeActiveSync, ProtectionLevel: tier,
		Reason: "接入对账、双门禁与业务探针通过", Actor: actor,
		LeaseToken: lease.LeaseToken, HolderBootID: g.bootID,
	})
	return err
}

// gateForOp 把操作映射到门禁文件（20 §4.3/§14.3）；只读查询不要求门禁。
func gateForOp(op string) string {
	switch op {
	case ha.OpQuery, ha.OpConsoleRead, ha.OpConsoleExport,
		ha.OpDegradeGrant, ha.OpDegradeRevoke:
		// 只读查询、导出与降级授权授予/撤销不要求 HA 门禁文件，只要求生产状态与租约：
		// 恢复降级授权的目的恰是门禁被撤销/同步丢失后的受控回调，不能反向依赖门禁文件。
		return ""
	case ha.OpIngressAccept, ha.OpSessionRegister, ha.OpObservation:
		return ha.GateIngress
	default:
		return ha.GateDispatch
	}
}

// denialStatus 把门禁拒绝映射为 gRPC FailedPrecondition（附带稳定业务码）。
func denialStatus(err error) error {
	var denial *ha.Denial
	if errors.As(err, &denial) {
		return status.Error(codes.FailedPrecondition, denial.Error())
	}
	return status.Error(codes.FailedPrecondition, err.Error())
}

// staleEpochError 构造 STALE_EPOCH 业务错误（旧或更大代次统一返回）。
func staleEpochError(format string, args ...any) error {
	return status.Errorf(codes.FailedPrecondition, "STALE_EPOCH: "+format, args...)
}

// checkDispatchEpoch 校验请求上下文中的站点代次（20 §3.4）：
//   - 携带且等于当前代次：放行；
//   - 携带但不等于（旧或更大）：STALE_EPOCH，并写门禁台账；
//   - 缺失且站点 enforce：INVALID_ARGUMENT（不接受无代次写入）；
//   - 缺失且站点 observe：放行并记录一次 epoch_missing 审计/告警。
func (s *Store) checkDispatchEpoch(ctx context.Context, siteID string,
	reqEpoch *uint64, op, actor string) error {
	snap, err := s.loadEpochSnapshot(ctx, s.db, siteID)
	if err != nil {
		return status.Errorf(codes.Unavailable, "EPOCH_STATE_UNAVAILABLE: 读取站点代次失败: %v", err)
	}
	if reqEpoch != nil {
		if *reqEpoch == snap.Epoch {
			return nil
		}
		s.recordEpochDenial(ctx, siteID, op, actor, snap.Epoch,
			fmt.Sprintf("请求代次 %d 与当前 %d（timeline %d）不一致",
				*reqEpoch, snap.Epoch, snap.TimelineID))
		return staleEpochError("请求代次 %d 与当前站点代次 %d（timeline %d）不一致",
			*reqEpoch, snap.Epoch, snap.TimelineID)
	}
	if snap.Enforcement == EpochEnforcementEnforce {
		s.recordEpochDenial(ctx, siteID, op, actor, snap.Epoch,
			"请求缺少 dispatchEpoch（站点已 enforce）")
		return status.Errorf(codes.InvalidArgument,
			"INVALID_ARGUMENT: 缺少 dispatchEpoch，站点 %s 已启用强制校验（当前代次 %d）",
			siteID, snap.Epoch)
	}
	// observe：放行并记录一次 epoch_missing 审计，避免每个请求写事件放大。
	if !missingEpochObserved.Swap(true) {
		if err := s.RecordGateEvent(ctx, &GateEventInput{
			SiteID: siteID, Gate: "site-epoch", Operation: op,
			Decision: gateDecisionObserve,
			Reason:   fmt.Sprintf("EPOCH_MISSING: 请求未携带 dispatchEpoch，observe 放行（当前 %d）", snap.Epoch),
			BootID:   s.bootIDForEvent(), Epoch: &snap.Epoch, Actor: actor,
		}); err != nil && s.ha != nil {
			s.ha.logger.Warn("epoch missing event write failed", "error", err)
		}
	}
	return nil
}

// bootIDForEvent 返回门禁台账使用的 boot_id（未启用 HA 时为空）。
func (s *Store) bootIDForEvent() string {
	if s.ha == nil {
		return ""
	}
	return s.ha.BootID()
}

// recordEpochDenial 写代次拒绝事件（尽力而为）。
func (s *Store) recordEpochDenial(ctx context.Context, siteID, op, actor string,
	epoch uint64, reason string) {
	if err := s.RecordGateEvent(ctx, &GateEventInput{
		SiteID: siteID, Gate: "site-epoch", Operation: op,
		Decision: gateDecisionDeny, Reason: "STALE_EPOCH: " + reason,
		BootID: s.bootIDForEvent(), Epoch: &epoch, Actor: actor,
	}); err != nil && s.ha != nil {
		s.ha.logger.Warn("epoch denial event write failed", "operation", op, "error", err)
	}
}

// authorize 是存储入口的统一门禁调用：未启用 HA 的兼容部署直接放行。
func (s *Store) authorize(ctx context.Context, op, actor string) error {
	if s.ha == nil || !s.ha.Enabled() {
		return nil
	}
	return s.ha.Authorize(ctx, op, actor)
}

// checkRequest 是存储入口的统一校验：站点代次 + HA 门禁，并返回携带请求
// 代次的 context，供同事务写入前复核（20 §3.4 第 1 条）。
func (s *Store) checkRequest(ctx context.Context, siteID string, reqEpoch *uint64,
	op, actor string) (context.Context, error) {
	if err := s.checkDispatchEpoch(ctx, siteID, reqEpoch, op, actor); err != nil {
		return ctx, err
	}
	if err := s.authorize(ctx, op, actor); err != nil {
		return ctx, err
	}
	return WithRequestEpoch(ctx, reqEpoch), nil
}

// sameStringSet 判断两个集合是否一致（顺序无关）。
func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]bool, len(a))
	for _, v := range a {
		set[v] = true
	}
	for _, v := range b {
		if !set[v] {
			return false
		}
	}
	return true
}

// sameScope 判断两个降级范围是否一致。
func sameScope(a, b ha.DegradedScope) bool {
	if a.InFlightOnly != b.InFlightOnly {
		return false
	}
	return sameStringSet(a.Domains, b.Domains) &&
		sameStringSet(a.FacilityGroups, b.FacilityGroups) &&
		sameStringSet(a.Areas, b.Areas) &&
		sameStringSet(a.AllowedActions, b.AllowedActions)
}

// normalizeApprovers 去空白、去重并保持顺序。
func normalizeApprovers(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// queryDegradedGrant 按授权 ID 读取（任意状态）。
func queryDegradedGrant(ctx context.Context, q store.Querier,
	grantID string) (*DegradedGrant, bool, error) {
	if grantID == "" {
		return nil, false, nil
	}
	grant, err := scanDegradedGrant(q.QueryRow(ctx,
		`SELECT grant_id, site_id, epoch, timeline_id, scope, reason, requested_by,
		        array_to_string(approved_by, ','), coalesce(ticket,''),
		        granted_at, expires_at, revoked_at, state, evidence, protection_level
		 FROM rcs_core.degradation_grants WHERE grant_id=$1`, grantID))
	if err == store.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return grant, true, nil
}

// queryLatestDegradedGrant 返回最近一条授权（含过期/撤销，用于判定原因）。
func queryLatestDegradedGrant(ctx context.Context, q store.Querier,
	siteID string) (*DegradedGrant, bool, error) {
	grant, err := scanDegradedGrant(q.QueryRow(ctx,
		`SELECT grant_id, site_id, epoch, timeline_id, scope, reason, requested_by,
		        array_to_string(approved_by, ','), coalesce(ticket,''),
		        granted_at, expires_at, revoked_at, state, evidence, protection_level
		 FROM rcs_core.degradation_grants WHERE site_id=$1
		 ORDER BY expires_at DESC LIMIT 1`, siteID))
	if err == store.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return grant, true, nil
}

// queryLatestActiveDegradedGrant 返回最近一条状态 active 且未过期的授权。
func queryLatestActiveDegradedGrant(ctx context.Context, q store.Querier,
	siteID string, now time.Time) (*DegradedGrant, bool, error) {
	grant, err := scanDegradedGrant(q.QueryRow(ctx,
		`SELECT grant_id, site_id, epoch, timeline_id, scope, reason, requested_by,
		        array_to_string(approved_by, ','), coalesce(ticket,''),
		        granted_at, expires_at, revoked_at, state, evidence, protection_level
		 FROM rcs_core.degradation_grants
		 WHERE site_id=$1 AND state='active' AND expires_at > $2
		 ORDER BY expires_at DESC LIMIT 1`, siteID, now))
	if err == store.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return grant, true, nil
}

// expireDegradedGrant 把已过期的授权置为 expired（审计与台账）。
func (s *Store) expireDegradedGrant(ctx context.Context, siteID, grantID, actor string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx,
		`UPDATE rcs_core.degradation_grants
		 SET state='expired'
		 WHERE grant_id=$1 AND state='active' AND expires_at <= now()`, grantID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return tx.Commit(ctx)
	}
	if err := recordGateEventTx(ctx, tx, &GateEventInput{
		SiteID: siteID, Gate: "degraded-grant", Operation: "ha.degrade.expire",
		Decision: gateDecisionTransition, Reason: "降级授权到期", Actor: actor,
		Detail: map[string]any{"grantId": grantID},
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// scanDegradedGrant 把授权行投影为领域类型（scope JSON 解码失败按空处理）。
func scanDegradedGrant(row store.Row) (*DegradedGrant, error) {
	var (
		grant    DegradedGrant
		scopeRaw []byte
		evidence []byte
		timeline int64
		epoch    int64
		approved string
		revoked  *time.Time
	)
	if err := row.Scan(&grant.GrantID, &grant.SiteID, &epoch, &timeline, &scopeRaw,
		&grant.Reason, &grant.RequestedBy, &approved, &grant.Ticket,
		&grant.GrantedAt, &grant.ExpiresAt, &revoked, &grant.State, &evidence,
		&grant.ProtectionLevel); err != nil {
		return nil, err
	}
	_ = json.Unmarshal(scopeRaw, &grant.Scope)
	grant.Scope = grant.Scope.Normalize()
	if strings.TrimSpace(approved) != "" {
		grant.ApprovedBy = normalizeApprovers(strings.Split(approved, ","))
	}
	if len(evidence) > 0 {
		_ = json.Unmarshal(evidence, &grant.Evidence)
	}
	grant.TimelineID = uint64(timeline)
	grant.SiteEpoch = uint64(epoch)
	grant.RevokedAt = revoked
	return &grant, nil
}
