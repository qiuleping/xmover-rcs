package core

// 站点代次与生产租约（D18）：代次只在 PG 晋升或时间线变化时分配，普通重启
// 命中同一「系统标识 + 时间线 + 晋升标识」证据时幂等返回，不推进代次；
// 生产租约绑定 boot_id，保证同一站点只有一个写入与派发者
// （06部署恢复监控与验收.md §2、07服务化架构与接口.md §5）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// 代次策略与租约缺省值。
const (
	EpochEnforcementObserve = "observe" // 缺失代次放行并观察（迁移期默认）
	EpochEnforcementEnforce = "enforce" // 缺失代次按 STALE_EPOCH 拒绝
	DefaultLeaseTTL         = 30 * time.Second
	MaxLeaseTTL             = 5 * time.Minute
)

// ErrEpochEvidenceUnavailable 表示当前无法取得 PG 晋升/时间线证据（不分配代次）。
var ErrEpochEvidenceUnavailable = errors.New("EPOCH_EVIDENCE_UNAVAILABLE")

// ErrLeaseHeld 表示站点生产租约被其他启动实例持有。
var ErrLeaseHeld = errors.New("PRODUCTION_LEASE_HELD")

// ErrLeaseLost 表示本实例已不持有有效租约（被接管、过期或释放）。
var ErrLeaseLost = errors.New("PRODUCTION_LEASE_LOST")

// EpochEvidence 是代次分配依据：由 PG 系统标识、时间线号与可选晋升标识组成。
// InRecovery 为 true（备库）时不分配代次，由接管流程在晋升后再调用。
type EpochEvidence struct {
	SystemIdentifier string
	TimelineID       uint64
	PromotionKey     string
	InRecovery       bool
}

// EpochAllocation 是幂等分配结果：Allocated 表示本次是否真正推进了代次。
type EpochAllocation struct {
	SiteID           string
	Epoch            uint64
	Allocated        bool
	TimelineID       uint64
	SystemIdentifier string
	PromotionKey     string
}

// ProductionLease 是站点生产租约当前持有信息。
type ProductionLease struct {
	SiteID        string
	BootID        string
	NodeID        string
	LeaseToken    string
	DispatchEpoch uint64
	AcquiredAt    time.Time
	RenewedAt     time.Time
	ExpiresAt     time.Time
	ReleasedAt    *time.Time
}

// Active 判断租约在给定时点是否仍由持有者有效使用（未释放且未到期）。
func (l *ProductionLease) Active(now time.Time) bool {
	if l == nil || l.ReleasedAt != nil {
		return false
	}
	return l.ExpiresAt.After(now)
}

// ReadPGEpochEvidence 读取当前 PG 实例的代次证据：系统标识、时间线号与恢复状态。
// 系统标识/时间线读取受权限限制时按可用信息降级；全部不可用时返回
// ErrEpochEvidenceUnavailable，调用方不得推进代次。
func (s *Store) ReadPGEpochEvidence(ctx context.Context, promotionKey string) (EpochEvidence, error) {
	ev := EpochEvidence{PromotionKey: strings.TrimSpace(promotionKey)}

	// 系统标识：pg_control_system 需要 pg_monitor 或超级用户，失败时降级为空。
	var systemID string
	if err := s.db.QueryRow(ctx, `SELECT system_identifier::text FROM pg_control_system()`).
		Scan(&systemID); err != nil {
		systemID = ""
	}
	ev.SystemIdentifier = strings.TrimSpace(systemID)

	// 时间线：优先 pg_control_checkpoint；无权限时从当前 WAL 文件名解析。
	var timelineText string
	if err := s.db.QueryRow(ctx, `SELECT timeline_id::text FROM pg_control_checkpoint()`).
		Scan(&timelineText); err == nil {
		if v, perr := strconv.ParseUint(strings.TrimSpace(timelineText), 10, 64); perr == nil {
			ev.TimelineID = v
		}
	} else if walName, werr := s.currentWALFileName(ctx); werr == nil {
		ev.TimelineID = timelineFromWALName(walName)
	}

	var inRecovery bool
	if err := s.db.QueryRow(ctx, `SELECT pg_is_in_recovery()`).Scan(&inRecovery); err != nil {
		return EpochEvidence{}, fmt.Errorf("读取 PG 恢复状态失败: %w", err)
	}
	ev.InRecovery = inRecovery

	if ev.SystemIdentifier == "" && ev.TimelineID == 0 && ev.PromotionKey == "" {
		return EpochEvidence{}, ErrEpochEvidenceUnavailable
	}
	return ev, nil
}

// currentWALFileName 返回当前 WAL 文件名（时间线号编码在文件名前 8 位十六进制）。
func (s *Store) currentWALFileName(ctx context.Context) (string, error) {
	var name string
	if err := s.db.QueryRow(ctx, `SELECT pg_walfile_name(pg_current_wal_lsn())`).Scan(&name); err != nil {
		return "", err
	}
	return strings.TrimSpace(name), nil
}

// timelineFromWALName 从 WAL 文件名解析时间线号；格式非法返回 0。
func timelineFromWALName(name string) uint64 {
	if len(name) < 8 {
		return 0
	}
	v, err := strconv.ParseUint(name[:8], 16, 64)
	if err != nil {
		return 0
	}
	return v
}

// EnsureSiteEpoch 幂等分配站点代次：
//   - 无记录时初始化为 1；
//   - 相同系统标识 + 时间线 + 晋升标识重复调用返回当前代次，普通重启不推进；
//   - 晋升或时间线变化产生新分配记录并推进代次；
//   - 备库（InRecovery）不分配，返回当前代次（无记录时返回 1 且 Allocated=false）。
//
// 事务内按站点 advisory lock 串行化，并发/重试分配只生效一次。
func (s *Store) EnsureSiteEpoch(ctx context.Context, siteID string, ev EpochEvidence) (EpochAllocation, error) {
	if siteID == "" {
		return EpochAllocation{}, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点")
	}
	promotionKey := strings.TrimSpace(ev.PromotionKey)
	if ev.InRecovery {
		// 备库不得推进代次：返回当前可见代次供状态展示，是否待命由调用方判定。
		current, has, err := s.CurrentSiteEpoch(ctx, siteID)
		if err != nil {
			return EpochAllocation{}, err
		}
		if !has {
			current = 1
		}
		return EpochAllocation{SiteID: siteID, Epoch: current,
			TimelineID: ev.TimelineID, SystemIdentifier: ev.SystemIdentifier,
			PromotionKey: promotionKey}, nil
	}
	if ev.SystemIdentifier == "" && ev.TimelineID == 0 && promotionKey == "" {
		return EpochAllocation{}, ErrEpochEvidenceUnavailable
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return EpochAllocation{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 站点级稳定锁：并发晋升/重启只允许一个事务计算下一 代次。
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('rcs-site-epoch:'||$1))`, siteID); err != nil {
		return EpochAllocation{}, err
	}

	var current int64
	hasRow := true
	err = tx.QueryRow(ctx,
		`SELECT dispatch_epoch FROM rcs_core.site_epochs WHERE site_id=$1 FOR UPDATE`,
		siteID).Scan(&current)
	if err == store.ErrNoRows {
		hasRow = false
		current = 0
	} else if err != nil {
		return EpochAllocation{}, err
	}

	// 幂等命中：同一证据已分配过，直接返回当前代次（普通重启走这里）。
	var allocatedEpoch int64
	err = tx.QueryRow(ctx,
		`SELECT dispatch_epoch FROM rcs_core.site_epoch_allocations
		 WHERE site_id=$1 AND cluster_system_identifier=$2 AND timeline_id=$3 AND promotion_key=$4`,
		siteID, ev.SystemIdentifier, int64(ev.TimelineID), promotionKey).Scan(&allocatedEpoch)
	if err == nil {
		epoch := uint64(current)
		if epoch == 0 {
			epoch = uint64(allocatedEpoch)
		}
		if err := tx.Commit(ctx); err != nil {
			return EpochAllocation{}, err
		}
		return EpochAllocation{SiteID: siteID, Epoch: epoch, Allocated: false,
			TimelineID: ev.TimelineID, SystemIdentifier: ev.SystemIdentifier,
			PromotionKey: promotionKey}, nil
	}
	if err != store.ErrNoRows {
		return EpochAllocation{}, err
	}

	// 新证据：初始 1，之后在当前代次上推进 1。
	next := uint64(1)
	if hasRow && current > 0 {
		next = uint64(current) + 1
	}
	evidenceJSON, _ := json.Marshal(map[string]any{
		"systemIdentifier": ev.SystemIdentifier,
		"timelineId":       ev.TimelineID,
		"promotionKey":     promotionKey,
		"inRecovery":       ev.InRecovery,
	})
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.site_epochs
		 (site_id, dispatch_epoch, cluster_system_identifier, timeline_id, promotion_key,
		  evidence, allocated_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,now(),now())
		 ON CONFLICT (site_id) DO UPDATE
		 SET dispatch_epoch=$2, cluster_system_identifier=$3, timeline_id=$4,
		     promotion_key=$5, evidence=$6, allocated_at=now(), updated_at=now()`,
		siteID, next, ev.SystemIdentifier, int64(ev.TimelineID), promotionKey,
		evidenceJSON); err != nil {
		return EpochAllocation{}, err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.site_epoch_allocations
		 (site_id, cluster_system_identifier, timeline_id, promotion_key,
		  dispatch_epoch, evidence, allocated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,now())
		 ON CONFLICT (site_id, cluster_system_identifier, timeline_id, promotion_key) DO NOTHING`,
		siteID, ev.SystemIdentifier, int64(ev.TimelineID), promotionKey, next,
		evidenceJSON); err != nil {
		return EpochAllocation{}, err
	}
	// 代次推进是接管关键事实：门禁事件与审计同事务落库（可按代次追查）。
	if err := recordGateEventTx(ctx, tx, &GateEventInput{
		SiteID: siteID, Gate: "site-epoch", Operation: "epoch.allocate",
		Decision: "transition", Reason: fmt.Sprintf("站点代次 %d → %d", current, next),
		Epoch: &next,
		Detail: map[string]any{
			"previousEpoch": current, "systemIdentifier": ev.SystemIdentifier,
			"timelineId": ev.TimelineID, "promotionKey": promotionKey,
		},
	}); err != nil {
		return EpochAllocation{}, err
	}
	if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
		PrincipalId: "rcs-core", Action: "ha.epoch.allocate",
		ObjectKey: fmt.Sprintf("site:%s/epoch:%d", siteID, next), Result: auditResultOK,
		Detail: string(evidenceJSON),
	}); err != nil {
		return EpochAllocation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return EpochAllocation{}, err
	}
	return EpochAllocation{SiteID: siteID, Epoch: next, Allocated: true,
		TimelineID: ev.TimelineID, SystemIdentifier: ev.SystemIdentifier,
		PromotionKey: promotionKey}, nil
}

// CurrentSiteEpoch 返回站点当前代次；has=false 表示尚未分配（按初始代次 1 处理）。
func (s *Store) CurrentSiteEpoch(ctx context.Context, siteID string) (uint64, bool, error) {
	var epoch int64
	err := s.db.QueryRow(ctx,
		`SELECT dispatch_epoch FROM rcs_core.site_epochs WHERE site_id=$1`, siteID).Scan(&epoch)
	if err == store.ErrNoRows {
		return 1, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return uint64(epoch), true, nil
}

// epochSnapshot 是代次校验所需的最小快照（一次查询）：当前代次、是否已分配、
// 强制策略与时间线号。
type epochSnapshot struct {
	Epoch       uint64
	HasEpoch    bool
	Enforcement string
	TimelineID  uint64
}

// loadEpochSnapshot 读取站点代次策略快照（无记录时返回初始代次 1 与 observe）。
func (s *Store) loadEpochSnapshot(ctx context.Context, q store.Querier, siteID string) (epochSnapshot, error) {
	snap := epochSnapshot{Epoch: 1, Enforcement: EpochEnforcementObserve}
	var epoch, timeline int64
	var epochSite, policySite *string
	err := q.QueryRow(ctx,
		`SELECT COALESCE(e.dispatch_epoch,1), e.site_id, COALESCE(e.timeline_id,0),
		        COALESCE(p.enforcement,'observe'), p.site_id
		 FROM (SELECT $1::text AS site_id) b
		 LEFT JOIN rcs_core.site_epochs e ON e.site_id=b.site_id
		 LEFT JOIN rcs_core.site_epoch_policies p ON p.site_id=b.site_id`,
		siteID).Scan(&epoch, &epochSite, &timeline, &snap.Enforcement, &policySite)
	if err != nil {
		return epochSnapshot{}, err
	}
	if epochSite != nil {
		snap.Epoch = uint64(epoch)
		snap.HasEpoch = true
		snap.TimelineID = uint64(timeline)
	}
	if snap.Enforcement == "" {
		snap.Enforcement = EpochEnforcementObserve
	}
	return snap, nil
}

// SetEpochEnforcement 切换站点代次强制策略（observe/enforce）。回退开关本身
// 必须可审计：策略更新、审计与门禁事件同事务落库。
func (s *Store) SetEpochEnforcement(ctx context.Context, siteID, enforcement, actor, reason string) error {
	enforcement = strings.TrimSpace(enforcement)
	if enforcement != EpochEnforcementObserve && enforcement != EpochEnforcementEnforce {
		return status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: 代次策略 %q 仅支持 observe/enforce", enforcement)
	}
	if siteID == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('rcs-epoch-policy:'||$1))`, siteID); err != nil {
		return err
	}
	var previous string
	err = tx.QueryRow(ctx,
		`SELECT enforcement FROM rcs_core.site_epoch_policies WHERE site_id=$1`, siteID).
		Scan(&previous)
	if err == store.ErrNoRows {
		previous = EpochEnforcementObserve
	} else if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.site_epoch_policies (site_id, enforcement, updated_by, updated_at)
		 VALUES ($1,$2,$3,now())
		 ON CONFLICT (site_id) DO UPDATE
		 SET enforcement=$2, updated_by=$3, updated_at=now()`,
		siteID, enforcement, nullableString(actor)); err != nil {
		return err
	}
	if err := recordGateEventTx(ctx, tx, &GateEventInput{
		SiteID: siteID, Gate: "epoch-policy", Operation: "epoch.policy",
		Decision: "transition", Reason: reason, Actor: actor,
		Detail: map[string]any{"previous": previous, "current": enforcement},
	}); err != nil {
		return err
	}
	if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
		PrincipalId: actor, Action: "ha.epoch.policy",
		ObjectKey: "site:" + siteID, Result: auditResultOK,
		Detail: fmt.Sprintf(`{"previous":%q,"current":%q,"reason":%q}`,
			previous, enforcement, reason),
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// EpochEnforcement 返回站点当前代次策略（缺省 observe）。
func (s *Store) EpochEnforcement(ctx context.Context, siteID string) (string, error) {
	snap, err := s.loadEpochSnapshot(ctx, s.db, siteID)
	if err != nil {
		return "", err
	}
	return snap.Enforcement, nil
}

// AcquireProductionLease 取得站点生产租约：同一 boot_id 可重新取得并换发令牌，
// 其他未释放且未到期的 boot_id 返回 ErrLeaseHeld；租约到期或被释放后可接管。
func (s *Store) AcquireProductionLease(ctx context.Context, in LeaseAcquireInput) (*ProductionLease, error) {
	if in.SiteID == "" || in.BootID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点或 boot_id")
	}
	ttl := normalizeLeaseTTL(in.TTL)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('rcs-production-lease:'||$1))`, in.SiteID); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	lease, exists, err := queryLease(ctx, tx, in.SiteID)
	if err != nil {
		return nil, err
	}
	if exists && lease.Active(now) && lease.BootID != in.BootID {
		return nil, fmt.Errorf("%w: 由 boot_id %s 持有至 %s", ErrLeaseHeld,
			lease.BootID, lease.ExpiresAt.Format(time.RFC3339))
	}
	snap, err := s.loadEpochSnapshot(ctx, tx, in.SiteID)
	if err != nil {
		return nil, err
	}
	token := in.Token
	if token == "" {
		token = newID()
	}
	acquiredAt := now
	if exists && lease.BootID == in.BootID {
		acquiredAt = lease.AcquiredAt
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.production_leases
		 (site_id, boot_id, node_id, lease_token, dispatch_epoch,
		  acquired_at, renewed_at, expires_at, released_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$6,$7,NULL)
		 ON CONFLICT (site_id) DO UPDATE
		 SET boot_id=$2, node_id=$3, lease_token=$4, dispatch_epoch=$5,
		     acquired_at=$6, renewed_at=$6, expires_at=$7, released_at=NULL`,
		in.SiteID, in.BootID, nullableString(in.NodeID), token, snap.Epoch,
		acquiredAt, now.Add(ttl)); err != nil {
		return nil, err
	}
	if err := recordGateEventTx(ctx, tx, &GateEventInput{
		SiteID: in.SiteID, Gate: "production-lease", Operation: "lease.acquire",
		Decision: "transition", Reason: "取得站点生产租约", BootID: in.BootID,
		LeaseToken: token, Epoch: &snap.Epoch,
		Detail: map[string]any{"ttlSeconds": int(ttl.Seconds()), "nodeId": in.NodeID},
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &ProductionLease{
		SiteID: in.SiteID, BootID: in.BootID, NodeID: in.NodeID, LeaseToken: token,
		DispatchEpoch: snap.Epoch, AcquiredAt: acquiredAt, RenewedAt: now,
		ExpiresAt: now.Add(ttl),
	}, nil
}

// LeaseAcquireInput 是取得生产租约的输入；TTL 缺省 30s，上限 5 分钟。
type LeaseAcquireInput struct {
	SiteID string
	BootID string
	NodeID string
	Token  string
	TTL    time.Duration
}

// RenewProductionLease 续租：令牌与 boot_id 必须匹配且租约未过期，否则
// ErrLeaseLost（旧主复电或已被接管后不得继续写入/派发）。
func (s *Store) RenewProductionLease(ctx context.Context, siteID, bootID, token string,
	ttl time.Duration) (*ProductionLease, error) {
	if siteID == "" || bootID == "" || token == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点、boot_id 或租约令牌")
	}
	ttl = normalizeLeaseTTL(ttl)
	now := time.Now().UTC()
	tag, err := s.db.Exec(ctx,
		`UPDATE rcs_core.production_leases
		 SET renewed_at=$4, expires_at=$5
		 WHERE site_id=$1 AND boot_id=$2 AND lease_token=$3
		   AND released_at IS NULL AND expires_at > $4`,
		siteID, bootID, token, now, now.Add(ttl))
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrLeaseLost
	}
	lease, exists, err := s.GetProductionLease(ctx, siteID)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrLeaseLost
	}
	return lease, nil
}

// ReleaseProductionLease 主动释放租约（计划切换或优雅停机），令牌不符不报错。
func (s *Store) ReleaseProductionLease(ctx context.Context, siteID, token, reason string) error {
	if siteID == "" || token == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点或租约令牌")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx,
		`UPDATE rcs_core.production_leases
		 SET released_at=now(), expires_at=now()
		 WHERE site_id=$1 AND lease_token=$2 AND released_at IS NULL`,
		siteID, token)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		if err := recordGateEventTx(ctx, tx, &GateEventInput{
			SiteID: siteID, Gate: "production-lease", Operation: "lease.release",
			Decision: "transition", Reason: reason, LeaseToken: token,
		}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// GetProductionLease 返回站点当前生产租约（含已释放/过期行，供状态展示）。
func (s *Store) GetProductionLease(ctx context.Context, siteID string) (*ProductionLease, bool, error) {
	return queryLease(ctx, s.db, siteID)
}

// queryLease 在给定查询器内读取租约行。
func queryLease(ctx context.Context, q store.Querier, siteID string) (*ProductionLease, bool, error) {
	var l ProductionLease
	var released *time.Time
	err := q.QueryRow(ctx,
		`SELECT site_id, boot_id, node_id, lease_token, dispatch_epoch,
		        acquired_at, renewed_at, expires_at, released_at
		 FROM rcs_core.production_leases WHERE site_id=$1`, siteID).
		Scan(&l.SiteID, &l.BootID, &l.NodeID, &l.LeaseToken, &l.DispatchEpoch,
			&l.AcquiredAt, &l.RenewedAt, &l.ExpiresAt, &released)
	if err == store.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	l.ReleasedAt = released
	return &l, true, nil
}

// normalizeLeaseTTL 归一化租约时长：缺省 30s，上限 5 分钟。
func normalizeLeaseTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return DefaultLeaseTTL
	}
	if ttl > MaxLeaseTTL {
		return MaxLeaseTTL
	}
	return ttl
}

// GateEventInput 是一条 HA 门禁台账输入。
type GateEventInput struct {
	SiteID     string
	Gate       string
	Operation  string
	Decision   string // allow / deny / observe / transition
	Reason     string
	BootID     string
	Epoch      *uint64
	LeaseToken string
	Actor      string
	Detail     map[string]any
}

// 门禁事件判定取值。
const (
	gateDecisionAllow      = "allow"
	gateDecisionDeny       = "deny"
	gateDecisionObserve    = "observe"
	gateDecisionTransition = "transition"
)

// RecordGateEvent 追加一条 HA 门禁台账（尽力而为，不影响业务结果）。
func (s *Store) RecordGateEvent(ctx context.Context, in *GateEventInput) error {
	if in == nil || in.SiteID == "" || in.Gate == "" || in.Decision == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 门禁事件缺少站点/门禁/判定")
	}
	return recordGateEventQ(ctx, s.db, in)
}

// recordGateEventTx 在业务事务内写门禁事件（状态迁移与关键判定要求同事务）。
func recordGateEventTx(ctx context.Context, tx store.Tx, in *GateEventInput) error {
	return recordGateEventQ(ctx, tx, in)
}

// recordGateEventQ 是门禁事件写入实现（事务与连接池共用）。
func recordGateEventQ(ctx context.Context, q store.Querier, in *GateEventInput) error {
	detail := []byte("{}")
	if len(in.Detail) > 0 {
		if raw, err := json.Marshal(in.Detail); err == nil {
			detail = raw
		}
	}
	var epoch any
	if in.Epoch != nil {
		epoch = *in.Epoch
	}
	_, err := q.Exec(ctx,
		`INSERT INTO rcs_core.ha_gate_events
		 (site_id, gate, operation, decision, reason, boot_id, dispatch_epoch,
		  lease_token, actor, detail, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,now())`,
		in.SiteID, in.Gate, in.Operation, in.Decision, in.Reason,
		nullableString(in.BootID), epoch, nullableString(in.LeaseToken),
		nullableString(in.Actor), detail)
	return err
}
