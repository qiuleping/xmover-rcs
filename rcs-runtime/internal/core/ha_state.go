package core

// 站点生产状态、降级授权与 HA 门禁（D18）：把 06部署恢复监控与验收.md §2 的
// 生产模式、四档保护、期限降级与派发门禁落成可持久化、可审计的实现。
// 门禁判定顺序：模式与保护档 → 生产租约 → 门禁文件（boot_id/代次运行时复核）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/ha"
	"rcs.local/runtime/internal/store"
)

// 降级授权有效期：站点审批单次最长 30 分钟，过期自动转 WRITE_PAUSED。
const MaxDegradedAuthTTL = 30 * time.Minute

// 降级授权状态。
const (
	degradedStateActive  = "active"
	degradedStateExpired = "expired"
	degradedStateRevoked = "revoked"
)

// DegradedAuthorization 是一条降级授权记录。
type DegradedAuthorization struct {
	AuthorizationID     string
	SiteID              string
	Scope               []string
	TimelineID          uint64
	DispatchEpoch       uint64
	ProtectionLevel     string
	RequestedBy         string
	ApprovedByPrimary   string
	ApprovedBySecondary string
	GrantedAt           time.Time
	ExpiresAt           time.Time
	RevokedAt           *time.Time
	State               string
}

// ValidAt 判断授权在给定时点、代次与时间线下是否可用；返回不可用原因。
func (a *DegradedAuthorization) ValidAt(now time.Time, epoch, timeline uint64) (bool, string) {
	if a == nil {
		return false, "none"
	}
	if a.State != degradedStateActive {
		return false, "state:" + a.State
	}
	if !a.ExpiresAt.After(now) {
		return false, "expired"
	}
	if a.DispatchEpoch != epoch {
		return false, "epoch-mismatch"
	}
	if a.TimelineID != 0 && timeline != 0 && a.TimelineID != timeline {
		return false, "timeline-mismatch"
	}
	return true, ""
}

// DegradedAuthorizationInput 是授予降级授权的输入：双签审批人必须不同，
// 范围至少一项，保护档只允许 ASYNC_WAL/DEGRADED，TTL 不超过 30 分钟。
type DegradedAuthorizationInput struct {
	AuthorizationID     string
	SiteID              string
	Scope               []string
	ProtectionLevel     string
	RequestedBy         string
	ApprovedByPrimary   string
	ApprovedBySecondary string
	TTL                 time.Duration
	Evidence            map[string]any
}

// GrantDegradedAuthorization 授予降级授权：绑定站点、时间线、当前站点代次、
// 范围与过期时间。同 ID 同参幂等返回已有记录，异参冲突；授权本身写门禁台账与审计。
func (s *Store) GrantDegradedAuthorization(ctx context.Context,
	in DegradedAuthorizationInput) (*DegradedAuthorization, error) {
	if in.AuthorizationID == "" || in.SiteID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少授权 ID 或站点")
	}
	scope := ha.NormalizeScope(in.Scope)
	if len(scope) == 0 {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 降级授权范围不能为空")
	}
	protection := strings.TrimSpace(in.ProtectionLevel)
	if protection != ha.ProtectionAsyncWAL && protection != ha.ProtectionDegraded {
		return nil, status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: 降级保护档 %q 仅支持 ASYNC_WAL/DEGRADED", protection)
	}
	primary := strings.TrimSpace(in.ApprovedByPrimary)
	secondary := strings.TrimSpace(in.ApprovedBySecondary)
	if primary == "" || secondary == "" || primary == secondary {
		return nil, status.Error(codes.InvalidArgument,
			"INVALID_REQUEST: 降级授权需要两名不同审批人双签")
	}
	ttl := in.TTL
	if ttl <= 0 {
		ttl = MaxDegradedAuthTTL
	}
	if ttl > MaxDegradedAuthTTL {
		return nil, status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: 降级授权有效期 %s 超过上限 %s", ttl, MaxDegradedAuthTTL)
	}
	scopeJSON, err := json.Marshal(scope)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "INTERNAL_ERROR: 授权范围编码失败: %v", err)
	}
	evidenceJSON, _ := json.Marshal(in.Evidence)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('rcs-degraded-auth:'||$1))`, in.SiteID); err != nil {
		return nil, err
	}

	// 幂等：同授权 ID 已存在时比对范围/保护档/审批人/TTL，同参返回已有记录。
	existing, found, err := queryDegradedAuthorization(ctx, tx, in.AuthorizationID)
	if err != nil {
		return nil, err
	}
	if found {
		if existing.SiteID != in.SiteID || existing.ProtectionLevel != protection ||
			existing.ApprovedByPrimary != primary || existing.ApprovedBySecondary != secondary ||
			!sameStringSet(existing.Scope, scope) {
			return nil, status.Error(codes.AlreadyExists,
				"IDEMPOTENCY_CONFLICT: 同授权 ID 异参")
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return existing, nil
	}

	snap, err := s.loadEpochSnapshot(ctx, tx, in.SiteID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	expiresAt := now.Add(ttl)
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.degraded_authorizations
		 (authorization_id, site_id, scope, timeline_id, dispatch_epoch, protection_level,
		  requested_by, approved_by_primary, approved_by_secondary,
		  granted_at, expires_at, state, evidence)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'active',$12)`,
		in.AuthorizationID, in.SiteID, scopeJSON, int64(snap.TimelineID), snap.Epoch,
		protection, nullableString(in.RequestedBy), primary, secondary,
		now, expiresAt, evidenceJSON); err != nil {
		return nil, err
	}
	epoch := snap.Epoch
	if err := recordGateEventTx(ctx, tx, &GateEventInput{
		SiteID: in.SiteID, Gate: "degraded-authorization", Operation: "degraded.grant",
		Decision: gateDecisionTransition, Reason: "授予降级授权",
		Epoch: &epoch, Actor: primary,
		Detail: map[string]any{
			"authorizationId": in.AuthorizationID, "scope": scope,
			"protectionLevel": protection, "expiresAt": expiresAt,
			"approvedBySecondary": secondary,
		},
	}); err != nil {
		return nil, err
	}
	if err := recordAuditTx(ctx, tx, in.SiteID, &rcsv1.AuditRecord{
		PrincipalId: primary, Action: "ha.degraded.grant",
		ObjectKey: in.AuthorizationID, Result: auditResultOK,
		Detail: string(evidenceJSON),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &DegradedAuthorization{
		AuthorizationID: in.AuthorizationID, SiteID: in.SiteID, Scope: scope,
		TimelineID: snap.TimelineID, DispatchEpoch: snap.Epoch,
		ProtectionLevel: protection, RequestedBy: in.RequestedBy,
		ApprovedByPrimary: primary, ApprovedBySecondary: secondary,
		GrantedAt: now, ExpiresAt: expiresAt, State: degradedStateActive,
	}, nil
}

// GetActiveDegradedAuthorization 返回站点最近一条未过期且状态为 active 的授权；
// 无可用授权时 has=false。
func (s *Store) GetActiveDegradedAuthorization(ctx context.Context,
	siteID string) (*DegradedAuthorization, bool, error) {
	return queryLatestActiveDegradedAuthorization(ctx, s.db, siteID, time.Now().UTC())
}

// RevokeDegradedAuthorization 撤销降级授权（授权失效立即转 WRITE_PAUSED）。
func (s *Store) RevokeDegradedAuthorization(ctx context.Context,
	siteID, authorizationID, actor, reason string) error {
	if siteID == "" || authorizationID == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点或授权 ID")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx,
		`UPDATE rcs_core.degraded_authorizations
		 SET state='revoked', revoked_at=now()
		 WHERE site_id=$1 AND authorization_id=$2 AND state='active'`,
		siteID, authorizationID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return status.Error(codes.NotFound, "AUTHORIZATION_NOT_FOUND: 无有效降级授权")
	}
	if err := recordGateEventTx(ctx, tx, &GateEventInput{
		SiteID: siteID, Gate: "degraded-authorization", Operation: "degraded.revoke",
		Decision: gateDecisionTransition, Reason: reason, Actor: actor,
		Detail: map[string]any{"authorizationId": authorizationID},
	}); err != nil {
		return err
	}
	if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
		PrincipalId: actor, Action: "ha.degraded.revoke",
		ObjectKey: authorizationID, Result: auditResultOK,
		Detail: fmt.Sprintf(`{"reason":%q}`, reason),
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ProductionState 是站点生产状态视图。
type ProductionState struct {
	SiteID                  string
	Mode                    string
	ProtectionLevel         string
	Reason                  string
	DispatchEpoch           uint64
	LeaseToken              string
	DegradedAuthorizationID string
	UpdatedBy               string
	UpdatedAt               time.Time
	Exists                  bool
}

// ProductionStateInput 是生产状态迁移输入。
type ProductionStateInput struct {
	SiteID                  string
	Mode                    string
	ProtectionLevel         string
	Reason                  string
	Actor                   string
	LeaseToken              string
	DegradedAuthorizationID string
}

// GetProductionState 返回站点生产状态；缺行时 Exists=false（调用方按部署方式判定）。
func (s *Store) GetProductionState(ctx context.Context, siteID string) (ProductionState, error) {
	var st ProductionState
	var leaseToken, authID, updatedBy *string
	err := s.db.QueryRow(ctx,
		`SELECT site_id, mode, protection_level, reason, dispatch_epoch,
		        lease_token, degraded_authorization_id, updated_by, updated_at
		 FROM rcs_core.site_production_states WHERE site_id=$1`, siteID).
		Scan(&st.SiteID, &st.Mode, &st.ProtectionLevel, &st.Reason, &st.DispatchEpoch,
			&leaseToken, &authID, &updatedBy, &st.UpdatedAt)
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
	if authID != nil {
		st.DegradedAuthorizationID = *authID
	}
	if updatedBy != nil {
		st.UpdatedBy = *updatedBy
	}
	return st, nil
}

// SetProductionState 迁移站点生产状态：校验模式与保护档组合、生产租约与降级
// 授权有效性，并同事务写门禁台账与审计。ACTIVE_DEGRADED 必须持有未过期的
// 降级授权；授权过期返回 DEGRADED_AUTH_EXPIRED，调用方应改设 WRITE_PAUSED。
func (s *Store) SetProductionState(ctx context.Context, in ProductionStateInput) (ProductionState, error) {
	if in.SiteID == "" {
		return ProductionState{}, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点")
	}
	if !ha.ValidMode(in.Mode) || !ha.ValidProtection(in.ProtectionLevel) {
		return ProductionState{}, status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: 生产模式 %q 或保护档 %q 非法", in.Mode, in.ProtectionLevel)
	}
	expected := ha.ProtectionForMode(in.Mode)
	// 降级模式允许 ASYNC_WAL/DEGRADED 两档；其余模式保护档必须与模式一致。
	if in.Mode == ha.ModeActiveDegraded {
		if in.ProtectionLevel != ha.ProtectionAsyncWAL && in.ProtectionLevel != ha.ProtectionDegraded {
			return ProductionState{}, status.Errorf(codes.InvalidArgument,
				"INVALID_REQUEST: ACTIVE_DEGRADED 保护档只允许 ASYNC_WAL/DEGRADED")
		}
	} else if in.ProtectionLevel != expected {
		return ProductionState{}, status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: 模式 %s 的保护档应为 %s", in.Mode, expected)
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

	snap, err := s.loadEpochSnapshot(ctx, tx, in.SiteID)
	if err != nil {
		return ProductionState{}, err
	}
	now := time.Now().UTC()
	leaseToken := ""
	authID := ""
	if in.Mode == ha.ModeActiveSync || in.Mode == ha.ModeActiveDegraded {
		lease, found, err := queryLease(ctx, tx, in.SiteID)
		if err != nil {
			return ProductionState{}, err
		}
		if !found || !lease.Active(now) {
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
		auth, found, err := queryDegradedAuthorization(ctx, tx, in.DegradedAuthorizationID)
		if err != nil {
			return ProductionState{}, err
		}
		if in.DegradedAuthorizationID == "" || !found {
			auth, found, err = queryLatestActiveDegradedAuthorization(ctx, tx, in.SiteID, now)
			if err != nil {
				return ProductionState{}, err
			}
		}
		if !found {
			return ProductionState{}, status.Error(codes.FailedPrecondition,
				"DEGRADED_AUTH_REQUIRED: 没有可用的降级授权")
		}
		if ok, reason := auth.ValidAt(now, snap.Epoch, snap.TimelineID); !ok {
			if reason == "expired" {
				return ProductionState{}, status.Error(codes.FailedPrecondition,
					"DEGRADED_AUTH_EXPIRED: 降级授权已过期，应进入 WRITE_PAUSED")
			}
			return ProductionState{}, status.Errorf(codes.FailedPrecondition,
				"DEGRADED_AUTH_REQUIRED: 降级授权不可用（%s）", reason)
		}
		authID = auth.AuthorizationID
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.site_production_states
		 (site_id, mode, protection_level, reason, dispatch_epoch, lease_token,
		  degraded_authorization_id, updated_by, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,now())
		 ON CONFLICT (site_id) DO UPDATE
		 SET mode=$2, protection_level=$3, reason=$4, dispatch_epoch=$5, lease_token=$6,
		     degraded_authorization_id=$7, updated_by=$8, updated_at=now()`,
		in.SiteID, in.Mode, in.ProtectionLevel, in.Reason, snap.Epoch,
		nullableString(leaseToken), nullableString(authID), nullableString(in.Actor)); err != nil {
		return ProductionState{}, err
	}
	epoch := snap.Epoch
	if err := recordGateEventTx(ctx, tx, &GateEventInput{
		SiteID: in.SiteID, Gate: "production-state", Operation: "state.transition",
		Decision: gateDecisionTransition, Reason: in.Reason, Actor: in.Actor,
		Epoch: &epoch, LeaseToken: leaseToken,
		Detail: map[string]any{
			"mode": in.Mode, "protectionLevel": in.ProtectionLevel,
			"degradedAuthorizationId": authID,
		},
	}); err != nil {
		return ProductionState{}, err
	}
	if err := recordAuditTx(ctx, tx, in.SiteID, &rcsv1.AuditRecord{
		PrincipalId: in.Actor, Action: "ha.production.state",
		ObjectKey: "site:" + in.SiteID, Result: auditResultOK,
		Detail: fmt.Sprintf(`{"mode":%q,"protectionLevel":%q,"reason":%q}`,
			in.Mode, in.ProtectionLevel, in.Reason),
	}); err != nil {
		return ProductionState{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ProductionState{}, err
	}
	return ProductionState{
		SiteID: in.SiteID, Mode: in.Mode, ProtectionLevel: in.ProtectionLevel,
		Reason: in.Reason, DispatchEpoch: snap.Epoch, LeaseToken: leaseToken,
		DegradedAuthorizationID: authID, UpdatedBy: in.Actor, UpdatedAt: now, Exists: true,
	}, nil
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
	Auth        *DegradedAuthorization
}

// LoadHAView 读取站点代次、策略、生产状态、租约与最近降级授权。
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
	var auth *DegradedAuthorization
	if state.DegradedAuthorizationID != "" {
		auth, _, err = queryDegradedAuthorization(ctx, s.db, state.DegradedAuthorizationID)
		if err != nil {
			return HAView{}, err
		}
	}
	if auth == nil {
		auth, _, err = queryLatestDegradedAuthorization(ctx, s.db, siteID)
		if err != nil {
			return HAView{}, err
		}
	}
	return HAView{
		SiteID: siteID, Epoch: snap.Epoch, HasEpoch: snap.HasEpoch,
		Enforcement: snap.Enforcement, TimelineID: snap.TimelineID,
		State: state, Lease: lease, Auth: auth,
	}, nil
}

// HAConfig 是核心 HA 运行时配置。
type HAConfig struct {
	Enabled  bool          // 启用后按生产状态与门禁文件严格判定
	SiteID   string        // 站点标识
	GateDir  string        // /run/rcs-ha 目录
	BootID   string        // 当前启动标识（空则从环境/内核读取）
	NodeID   string        // 节点标识（审计与租约展示）
	LeaseTTL time.Duration // 生产租约时长（缺省 30s）
}

// HAGuard 是核心的 HA 门禁运行时：读取门禁文件、复核 boot_id/代次，
// 按生产状态与租约判定操作是否放行。
type HAGuard struct {
	store  *Store
	cfg    HAConfig
	gates  *ha.Checker
	logger *slog.Logger
	bootID string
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

// Authorize 按站点生产状态、租约与门禁文件判定操作是否放行。
// 拒绝时写门禁台账（尽力而为），降级授权过期时顺带把状态落为 WRITE_PAUSED。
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
	if !view.State.Exists || mode == "" {
		// 启用 HA 但未登记生产状态：安全默认待命，由接管流程写入状态后放行。
		mode = ha.ModeStandby
		protection = ha.ProtectionWriteStop
	}
	if protection == "" {
		protection = ha.ProtectionForMode(mode)
	}
	decision := ha.Decision{
		Mode: mode, Protection: protection,
		LeaseHeld: view.Lease != nil && view.Lease.Active(now) && view.Lease.BootID == g.bootID,
	}
	if view.Auth != nil {
		decision.Scope = view.Auth.Scope
		ok, reason := view.Auth.ValidAt(now, view.Epoch, view.TimelineID)
		decision.DegradedValid = ok
		decision.DegradedReason = reason
	} else {
		decision.DegradedReason = "none"
	}

	if denial := ha.Allow(decision, op); denial != nil {
		g.recordDenial(ctx, op, actor, view, denial)
		// 降级授权过期：按 06 §2 自动转停写（重复请求看到 STOP 后不再重复迁移）。
		if d, ok := denial.(*ha.Denial); ok && d.Code == ha.CodeDegradedExpired &&
			mode == ha.ModeActiveDegraded {
			g.pauseOnDegradedExpiry(ctx, view, actor)
		}
		return denialStatus(denial)
	}

	// 门禁文件运行时复核：入口写看 ingress，发令/观测/投递看 dispatch。
	if gate := gateForOp(op); gate != "" {
		if _, err := g.gates.Check(gate, view.Epoch); err != nil {
			g.recordDenial(ctx, op, actor, view, err)
			return denialStatus(err)
		}
	}
	return nil
}

// recordDenial 记录门禁拒绝事件（尽力而为，不改变业务错误）。
func (g *HAGuard) recordDenial(ctx context.Context, op, actor string, view HAView, err error) {
	detail := map[string]any{"mode": view.State.Mode, "protectionLevel": view.State.ProtectionLevel}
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

// pauseOnDegradedExpiry 把过期的降级授权落为 WRITE_PAUSED（仅一次有效）。
func (g *HAGuard) pauseOnDegradedExpiry(ctx context.Context, view HAView, actor string) {
	_, err := g.store.SetProductionState(ctx, ProductionStateInput{
		SiteID: g.cfg.SiteID, Mode: ha.ModeWritePaused,
		ProtectionLevel: ha.ProtectionWriteStop,
		Reason:          "降级授权已过期，关键写入暂停",
		Actor:           actor, LeaseToken: view.State.LeaseToken,
	})
	if err != nil {
		g.logger.Warn("pause on degraded expiry failed", "error", err)
	}
}

// gateForOp 把操作映射到门禁文件；只读查询不要求门禁。
func gateForOp(op string) string {
	switch op {
	case ha.OpQuery:
		return ""
	case ha.OpIngressAccept, ha.OpActivate:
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

// staleEpochError 构造 STALE_EPOCH 业务错误。
func staleEpochError(format string, args ...any) error {
	return status.Errorf(codes.FailedPrecondition, "STALE_EPOCH: "+format, args...)
}

// checkDispatchEpoch 校验请求上下文中的站点代次：
//   - 携带且等于当前代次：放行；
//   - 携带但不等于（旧或更大）：STALE_EPOCH，并写门禁台账；
//   - 缺失：站点策略 observe 放行（迁移期观察），enforce 返回 STALE_EPOCH。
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
			fmt.Sprintf("请求代次 %d 与当前 %d 不一致", *reqEpoch, snap.Epoch))
		return staleEpochError("请求代次 %d 与当前站点代次 %d 不一致", *reqEpoch, snap.Epoch)
	}
	if snap.Enforcement == EpochEnforcementEnforce {
		s.recordEpochDenial(ctx, siteID, op, actor, snap.Epoch, "请求缺少 dispatchEpoch")
		return staleEpochError("缺少 dispatchEpoch，站点 %s 已启用强制校验", siteID)
	}
	// observe：放行但保留审计口径；不在每个请求写事件，避免入口日志放大。
	return nil
}

// recordEpochDenial 写代次拒绝事件（尽力而为）。
func (s *Store) recordEpochDenial(ctx context.Context, siteID, op, actor string,
	epoch uint64, reason string) {
	bootID := ""
	if s.ha != nil {
		bootID = s.ha.BootID()
	}
	if err := s.RecordGateEvent(ctx, &GateEventInput{
		SiteID: siteID, Gate: "dispatch-epoch", Operation: op,
		Decision: gateDecisionDeny, Reason: "STALE_EPOCH: " + reason,
		BootID: bootID, Epoch: &epoch, Actor: actor,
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

// checkRequest 是存储入口的统一校验：站点代次 + HA 门禁。
func (s *Store) checkRequest(ctx context.Context, siteID string, reqEpoch *uint64,
	op, actor string) error {
	if err := s.checkDispatchEpoch(ctx, siteID, reqEpoch, op, actor); err != nil {
		return err
	}
	return s.authorize(ctx, op, actor)
}

// sameStringSet 判断两个已去重范围集合是否一致（顺序无关）。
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

// queryDegradedAuthorization 按授权 ID 读取（任意状态）。
func queryDegradedAuthorization(ctx context.Context, q store.Querier,
	authorizationID string) (*DegradedAuthorization, bool, error) {
	if authorizationID == "" {
		return nil, false, nil
	}
	auth, err := scanDegradedAuthorization(q.QueryRow(ctx,
		`SELECT authorization_id, site_id, scope, timeline_id, dispatch_epoch,
		        protection_level, requested_by, approved_by_primary, approved_by_secondary,
		        granted_at, expires_at, revoked_at, state
		 FROM rcs_core.degraded_authorizations WHERE authorization_id=$1`,
		authorizationID))
	if err == store.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return auth, true, nil
}

// queryLatestDegradedAuthorization 返回最近一条授权（含过期/撤销，用于判定原因）。
func queryLatestDegradedAuthorization(ctx context.Context, q store.Querier,
	siteID string) (*DegradedAuthorization, bool, error) {
	auth, err := scanDegradedAuthorization(q.QueryRow(ctx,
		`SELECT authorization_id, site_id, scope, timeline_id, dispatch_epoch,
		        protection_level, requested_by, approved_by_primary, approved_by_secondary,
		        granted_at, expires_at, revoked_at, state
		 FROM rcs_core.degraded_authorizations WHERE site_id=$1
		 ORDER BY expires_at DESC LIMIT 1`, siteID))
	if err == store.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return auth, true, nil
}

// queryLatestActiveDegradedAuthorization 返回最近一条状态 active 且未过期的授权。
func queryLatestActiveDegradedAuthorization(ctx context.Context, q store.Querier,
	siteID string, now time.Time) (*DegradedAuthorization, bool, error) {
	auth, err := scanDegradedAuthorization(q.QueryRow(ctx,
		`SELECT authorization_id, site_id, scope, timeline_id, dispatch_epoch,
		        protection_level, requested_by, approved_by_primary, approved_by_secondary,
		        granted_at, expires_at, revoked_at, state
		 FROM rcs_core.degraded_authorizations
		 WHERE site_id=$1 AND state='active' AND expires_at > $2
		 ORDER BY expires_at DESC LIMIT 1`, siteID, now))
	if err == store.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return auth, true, nil
}

// scanDegradedAuthorization 把授权行投影为领域类型（scope JSON 解码失败按空处理）。
func scanDegradedAuthorization(row store.Row) (*DegradedAuthorization, error) {
	var (
		auth     DegradedAuthorization
		scopeRaw []byte
		timeline int64
		epoch    int64
		revoked  *time.Time
	)
	if err := row.Scan(&auth.AuthorizationID, &auth.SiteID, &scopeRaw, &timeline, &epoch,
		&auth.ProtectionLevel, &auth.RequestedBy, &auth.ApprovedByPrimary,
		&auth.ApprovedBySecondary, &auth.GrantedAt, &auth.ExpiresAt, &revoked, &auth.State); err != nil {
		return nil, err
	}
	_ = json.Unmarshal(scopeRaw, &auth.Scope)
	auth.Scope = ha.NormalizeScope(auth.Scope)
	auth.TimelineID = uint64(timeline)
	auth.DispatchEpoch = uint64(epoch)
	auth.RevokedAt = revoked
	return &auth, nil
}
