package core

// 站点代次与生产租约（D18）：站点代次由 PG 新主库在晋升后按 timeline 唯一分配，
// 普通重启命中同一 timeline 时幂等返回，不推进代次；生产租约绑定 boot_id，
// 保证同一站点只有一个写入与派发者
// （20双机接管设计.md §3 站点代次、§4.2 生产租约、§14.1 迁移与表）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
)

// 代次强制模式与租约缺省值（20 §3.4、§11.2）。
const (
	EpochEnforcementObserve = "observe" // 缺失代次放行并观察（迁移期默认）
	EpochEnforcementEnforce = "enforce" // 缺失代次按 INVALID_ARGUMENT 拒绝
	DefaultLeaseTTL         = 6 * time.Second
	DefaultLeaseHeartbeat   = 2 * time.Second
	MaxLeaseTTL             = 5 * time.Minute
)

// 代次分配者（20 §11.2 RCS_HA_EPOCH_ALLOCATOR）：接管脚本优先，核心兜底。
const (
	EpochAllocatorScript = "script"
	EpochAllocatorCore   = "core"
)

// ErrEpochEvidenceUnavailable 表示当前无法取得 PG 晋升/时间线证据（不分配代次）。
var ErrEpochEvidenceUnavailable = errors.New("EPOCH_EVIDENCE_UNAVAILABLE")

// ErrLeaseHeld 表示站点生产租约被其他启动实例持有。
var ErrLeaseHeld = errors.New("PRODUCTION_LEASE_HELD")

// ErrLeaseLost 表示本实例已不持有有效租约（被接管或过期）。
var ErrLeaseLost = errors.New("PRODUCTION_LEASE_LOST")

// EpochEvidence 是代次分配依据：PG 时间线号为主键的一部分，系统标识与晋升
// 标识作为证据写入（20 §3.1：同一 site + timeline 幂等）。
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

// ProductionLease 是站点生产租约当前持有信息（20 §4.2）。
type ProductionLease struct {
	SiteID         string
	BootID         string // 对应 holder_instance
	NodeID         string
	LeaseToken     string
	Mode           string // ACTIVE/PAUSED/DEGRADED（与生产状态联动）
	ProtectionTier string
	GrantID        string
	Epoch          uint64
	HeartbeatAt    time.Time
	ExpiresAt      time.Time
}

// Active 判断租约在给定时点是否仍有效。
func (l *ProductionLease) Active(now time.Time) bool {
	return l != nil && l.ExpiresAt.After(now)
}

// ReadPGEpochEvidence 读取当前 PG 实例的代次证据：系统标识、时间线号与恢复状态。
// 系统标识受权限限制时降级为空；时间线优先 pg_control_checkpoint，无权限时从
// 当前 WAL 文件名解析。无法取得时间线时返回 ErrEpochEvidenceUnavailable。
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

	if ev.TimelineID == 0 {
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

// EnsureSiteEpoch 调用主库分配函数幂等分配站点代次（20 §3.1）：
//   - 同一 site + timeline 重复调用返回原代次，普通重启不推进；
//   - 晋升或灾难恢复产生新 timeline 时在最大代次上 +1；
//   - 备库（InRecovery）不分配，返回当前代次；
//   - 分配、门禁台账与审计同事务落库。
func (s *Store) EnsureSiteEpoch(ctx context.Context, siteID string, ev EpochEvidence) (EpochAllocation, error) {
	if siteID == "" {
		return EpochAllocation{}, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点")
	}
	promotionKey := strings.TrimSpace(ev.PromotionKey)
	if ev.InRecovery {
		// 备库不得推进代次：返回当前可见代次供状态展示，是否待命由调用方判定。
		current, _, err := s.CurrentSiteEpoch(ctx, siteID)
		if err != nil {
			return EpochAllocation{}, err
		}
		return EpochAllocation{SiteID: siteID, Epoch: current,
			TimelineID: ev.TimelineID, SystemIdentifier: ev.SystemIdentifier,
			PromotionKey: promotionKey}, nil
	}
	if ev.TimelineID == 0 {
		return EpochAllocation{}, ErrEpochEvidenceUnavailable
	}
	evidenceJSON, _ := json.Marshal(map[string]any{
		"systemIdentifier": ev.SystemIdentifier,
		"timelineId":       ev.TimelineID,
		"promotionKey":     promotionKey,
		"allocatedBy":      "rcs-core",
	})

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return EpochAllocation{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var previous int64
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(epoch),0) FROM rcs_core.site_epoch WHERE site_id=$1`, siteID).
		Scan(&previous); err != nil {
		return EpochAllocation{}, err
	}
	var epoch, timeline int64
	var promotedAt time.Time
	// 分配函数内部使用 advisory lock，并对 (site, timeline) 幂等。
	if err := tx.QueryRow(ctx,
		`SELECT epoch, timeline_id, promoted_at
		 FROM rcs_core.allocate_site_epoch($1,$2,'rcs-core','promote',$3::jsonb)`,
		siteID, int64(ev.TimelineID), evidenceJSON).
		Scan(&epoch, &timeline, &promotedAt); err != nil {
		return EpochAllocation{}, err
	}
	_ = promotedAt
	allocated := uint64(epoch) > uint64(previous)
	current := uint64(epoch)
	if !allocated {
		// 同一 timeline 幂等命中：返回站点当前代次（可能是更高代次）。
		// 必须在同一事务内读取：此时事务已持有 allocate_site_epoch 的 advisory lock，
		// 再经连接池取第二条连接会在并发分配占满池时自锁（固定用 tx 复用连接）。
		if v, _, err := currentSiteEpochQ(ctx, tx, siteID); err == nil {
			current = v
		}
	}
	epochValue := current
	if err := recordGateEventTx(ctx, tx, &GateEventInput{
		SiteID: siteID, Gate: "site-epoch", Operation: "ha.epoch.allocate",
		Decision: gateDecisionTransition,
		Reason:   fmt.Sprintf("站点代次 %d（timeline %d）", epochValue, ev.TimelineID),
		Epoch:    &epochValue,
		Detail: map[string]any{
			"previousEpoch": previous, "epoch": epochValue,
			"timelineId": ev.TimelineID, "systemIdentifier": ev.SystemIdentifier,
			"promotionKey": promotionKey, "allocated": allocated,
		},
	}); err != nil {
		return EpochAllocation{}, err
	}
	if allocated {
		if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
			PrincipalId: "rcs-core", Action: "ha.epoch.allocate",
			ObjectKey: fmt.Sprintf("site:%s/epoch:%d", siteID, epochValue),
			Result:    auditResultOK, Detail: string(evidenceJSON),
		}); err != nil {
			return EpochAllocation{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return EpochAllocation{}, err
	}
	return EpochAllocation{SiteID: siteID, Epoch: epochValue, Allocated: allocated,
		TimelineID: ev.TimelineID, SystemIdentifier: ev.SystemIdentifier,
		PromotionKey: promotionKey}, nil
}

// CurrentSiteEpoch 返回站点当前代次；has=false 表示尚未分配（按初始代次 1 处理）。
func (s *Store) CurrentSiteEpoch(ctx context.Context, siteID string) (uint64, bool, error) {
	return currentSiteEpochQ(ctx, s.db, siteID)
}

// CurrentSiteEpochInfo 同时返回当前代次与时间线，供启动阶段核对接管脚本是否
// 已按当前 timeline 分配（未分配时核心不得开放业务）。
func (s *Store) CurrentSiteEpochInfo(ctx context.Context, siteID string) (uint64, uint64, bool, error) {
	var epoch, timeline int64
	err := s.db.QueryRow(ctx,
		`SELECT epoch, timeline_id FROM rcs_core.current_site_epoch WHERE site_id=$1`, siteID).
		Scan(&epoch, &timeline)
	if err == store.ErrNoRows {
		return 1, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, err
	}
	return uint64(epoch), uint64(timeline), true, nil
}

// currentSiteEpochQ 在给定查询器内读取当前代次（只读视图 current_site_epoch）。
func currentSiteEpochQ(ctx context.Context, q store.Querier, siteID string) (uint64, bool, error) {
	var epoch int64
	err := q.QueryRow(ctx,
		`SELECT epoch FROM rcs_core.current_site_epoch WHERE site_id=$1`, siteID).Scan(&epoch)
	if err == store.ErrNoRows {
		return 1, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return uint64(epoch), true, nil
}

// EpochRollbackTTL 是回退 observe 的默认有效期：到期自动恢复 enforce（安全方向）。
const EpochRollbackTTL = 24 * time.Hour

// epochSnapshot 是代次校验所需的最小快照：当前代次、是否已分配、强制策略与时间线。
type epochSnapshot struct {
	Epoch       uint64
	HasEpoch    bool
	Enforcement string
	TimelineID  uint64
}

// loadEpochSnapshot 读取站点代次策略快照（无记录时按初始代次 1 与配置/observe）。
func (s *Store) loadEpochSnapshot(ctx context.Context, q store.Querier, siteID string) (epochSnapshot, error) {
	snap := epochSnapshot{Epoch: 1, Enforcement: EpochEnforcementObserve}
	var epoch, timeline int64
	var epochSite, policySite, policy *string
	var policyExpires *time.Time
	err := q.QueryRow(ctx,
		`SELECT COALESCE(e.epoch,1), e.site_id, COALESCE(e.timeline_id,0),
		        p.enforcement, p.site_id, p.expires_at
		 FROM (SELECT $1::text AS site_id) b
		 LEFT JOIN rcs_core.current_site_epoch e ON e.site_id=b.site_id
		 LEFT JOIN rcs_core.site_epoch_policies p ON p.site_id=b.site_id`,
		siteID).Scan(&epoch, &epochSite, &timeline, &policy, &policySite, &policyExpires)
	if err != nil {
		return epochSnapshot{}, err
	}
	if epochSite != nil {
		snap.Epoch = uint64(epoch)
		snap.HasEpoch = true
		snap.TimelineID = uint64(timeline)
	}
	// 数据库中的站点策略优先；缺行时回落到环境缺省（RCS_EPOCH_MODE 等）。
	if policySite != nil && policy != nil && strings.TrimSpace(*policy) != "" {
		snap.Enforcement = strings.TrimSpace(*policy)
		// 回退 observe 有到期时间：到期自动恢复 enforce，避免长期失去强制校验。
		if snap.Enforcement == EpochEnforcementObserve && policyExpires != nil &&
			!policyExpires.After(time.Now().UTC()) {
			snap.Enforcement = EpochEnforcementEnforce
		}
	} else {
		snap.Enforcement = s.defaultEpochEnforcement(siteID)
	}
	if snap.Enforcement == "" {
		snap.Enforcement = EpochEnforcementObserve
	}
	return snap, nil
}

// ConfigureEpochPolicy 配置站点代次的缺省强制策略（20 §11.2 RCS_EPOCH_MODE /
// RCS_EPOCH_ENFORCE_SITES）。数据库中的站点策略优先；本配置仅作缺省。
func (s *Store) ConfigureEpochPolicy(mode string, enforceSites []string) {
	mode = strings.TrimSpace(mode)
	if mode != EpochEnforcementObserve && mode != EpochEnforcementEnforce {
		mode = EpochEnforcementObserve
	}
	s.epochPolicyMode = mode
	s.epochEnforceSites = make(map[string]bool, len(enforceSites))
	for _, site := range enforceSites {
		if v := strings.TrimSpace(site); v != "" {
			s.epochEnforceSites[v] = true
		}
	}
}

// defaultEpochEnforcement 返回站点缺省强制策略：显式站点清单优先于全局模式。
func (s *Store) defaultEpochEnforcement(siteID string) string {
	if s.epochEnforceSites != nil && s.epochEnforceSites[siteID] {
		return EpochEnforcementEnforce
	}
	if s.epochPolicyMode != "" {
		return s.epochPolicyMode
	}
	return EpochEnforcementObserve
}

// SetEpochEnforcement 切换站点代次强制策略（observe/enforce）。回退开关本身
// 必须可审计：策略更新、回退工单、审计与门禁事件同事务落库（20 §3.4 第 6 条）。
func (s *Store) SetEpochEnforcement(ctx context.Context, siteID, enforcement, actor, reason, rollbackAck string) error {
	enforcement = strings.TrimSpace(enforcement)
	if enforcement != EpochEnforcementObserve && enforcement != EpochEnforcementEnforce {
		return status.Errorf(codes.InvalidArgument,
			"INVALID_REQUEST: 代次策略 %q 仅支持 observe/enforce", enforcement)
	}
	if siteID == "" {
		return status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点")
	}
	if enforcement == EpochEnforcementObserve && strings.TrimSpace(rollbackAck) == "" {
		return status.Error(codes.InvalidArgument,
			"INVALID_REQUEST: 回退 observe 必须提供审计工单号 RCS_EPOCH_ROLLBACK_ACK")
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
		`INSERT INTO rcs_core.site_epoch_policies
		 (site_id, enforcement, reason, rollback_ack, expires_at, updated_by, updated_at)
		 VALUES ($1,$2,$3,$4,
		         CASE WHEN $2='observe' THEN now() + $6::interval ELSE NULL END,$5,now())
		 ON CONFLICT (site_id) DO UPDATE
		 SET enforcement=$2, reason=$3, rollback_ack=$4,
		     expires_at=CASE WHEN $2='observe' THEN now() + $6::interval ELSE NULL END,
		     updated_by=$5, updated_at=now()`,
		siteID, enforcement, strings.TrimSpace(reason),
		nullableString(strings.TrimSpace(rollbackAck)), nullableString(actor),
		fmt.Sprintf("%d milliseconds", EpochRollbackTTL.Milliseconds())); err != nil {
		return err
	}
	if err := recordGateEventTx(ctx, tx, &GateEventInput{
		SiteID: siteID, Gate: "epoch-policy", Operation: "ha.epoch.policy",
		Decision: gateDecisionTransition, Reason: reason, Actor: actor,
		Ticket: rollbackAck,
		Detail: map[string]any{"previous": previous, "current": enforcement},
	}); err != nil {
		return err
	}
	if err := recordAuditTx(ctx, tx, siteID, &rcsv1.AuditRecord{
		PrincipalId: actor, Action: "ha.epoch.policy",
		ObjectKey: "site:" + siteID, Result: auditResultOK,
		Detail: fmt.Sprintf(`{"previous":%q,"current":%q,"reason":%q,"rollbackAck":%q}`,
			previous, enforcement, reason, rollbackAck),
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// EpochEnforcement 返回站点当前代次策略（数据库优先，其次环境缺省）。
func (s *Store) EpochEnforcement(ctx context.Context, siteID string) (string, error) {
	snap, err := s.loadEpochSnapshot(ctx, s.db, siteID)
	if err != nil {
		return "", err
	}
	return snap.Enforcement, nil
}

// LeaseAcquireInput 是取得生产租约的输入；TTL 缺省 6s，上限 5 分钟。
type LeaseAcquireInput struct {
	SiteID         string
	BootID         string
	NodeID         string
	Token          string
	TTL            time.Duration
	ProtectionTier string
}

// AcquireProductionLease 取得站点生产租约（20 §4.2）：当前租约已过期或同一
// holder_instance 时可取得，其他未过期持有者返回 ErrLeaseHeld。每次取得换发
// 新令牌，旧令牌立即失效。
func (s *Store) AcquireProductionLease(ctx context.Context, in LeaseAcquireInput) (*ProductionLease, error) {
	if in.SiteID == "" || in.BootID == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点或 boot_id")
	}
	ttl := normalizeLeaseTTL(in.TTL)
	tier := strings.TrimSpace(in.ProtectionTier)
	if tier == "" {
		// 常态基线是异步流复制 + WAL 归档（20 §6.1）；同步关键事务由状态迁移显式设置。
		tier = "ASYNC_WAL"
	}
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
	epoch, _, err := currentSiteEpochQ(ctx, tx, in.SiteID)
	if err != nil {
		return nil, err
	}
	token := in.Token
	if token == "" {
		token = newID()
	}
	expiresAt := now.Add(ttl)
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_core.site_production_lease
		 (site_id, epoch, holder_node, holder_instance, lease_token, mode,
		  protection_tier, grant_id, heartbeat_at, expires_at)
		 VALUES ($1,$2,$3,$4,$5,'ACTIVE',$6,NULL,$7,$8)
		 ON CONFLICT (site_id) DO UPDATE
		 SET epoch=$2, holder_node=$3, holder_instance=$4, lease_token=$5,
		     mode='ACTIVE', protection_tier=$6, grant_id=NULL,
		     heartbeat_at=$7, expires_at=$8`,
		in.SiteID, epoch, nullableString(in.NodeID), in.BootID, token, tier,
		now, expiresAt); err != nil {
		return nil, err
	}
	if err := recordGateEventTx(ctx, tx, &GateEventInput{
		SiteID: in.SiteID, Gate: "production-lease", Operation: "ha.lease.acquire",
		Decision: gateDecisionTransition, Reason: "取得站点生产租约", BootID: in.BootID,
		LeaseToken: token, Epoch: &epoch,
		Detail: map[string]any{"ttlSeconds": int(ttl.Seconds()), "nodeId": in.NodeID},
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &ProductionLease{
		SiteID: in.SiteID, BootID: in.BootID, NodeID: in.NodeID, LeaseToken: token,
		Mode: "ACTIVE", ProtectionTier: tier, Epoch: epoch,
		HeartbeatAt: now, ExpiresAt: expiresAt,
	}, nil
}

// RenewProductionLease 续租：令牌、boot_id 必须匹配，租约未过期且代次仍为
// 当前站点代次，否则 ErrLeaseLost（旧主复电或已被接管后不得继续写入/派发）。
func (s *Store) RenewProductionLease(ctx context.Context, siteID, bootID, token string,
	ttl time.Duration) (*ProductionLease, error) {
	if siteID == "" || bootID == "" || token == "" {
		return nil, status.Error(codes.InvalidArgument, "INVALID_REQUEST: 缺少站点、boot_id 或租约令牌")
	}
	ttl = normalizeLeaseTTL(ttl)
	now := time.Now().UTC()
	tag, err := s.db.Exec(ctx,
		`UPDATE rcs_core.site_production_lease
		 SET heartbeat_at=$4, expires_at=$5
		 WHERE site_id=$1 AND holder_instance=$2 AND lease_token=$3
		   AND expires_at > $4
		   AND epoch = COALESCE((SELECT epoch FROM rcs_core.current_site_epoch WHERE site_id=$1),1)`,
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
		`UPDATE rcs_core.site_production_lease
		 SET mode='PAUSED', expires_at=now(), heartbeat_at=now()
		 WHERE site_id=$1 AND lease_token=$2 AND expires_at > now()`,
		siteID, token)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		if err := recordGateEventTx(ctx, tx, &GateEventInput{
			SiteID: siteID, Gate: "production-lease", Operation: "ha.lease.release",
			Decision: gateDecisionTransition, Reason: reason, LeaseToken: token,
		}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// GetProductionLease 返回站点当前生产租约（含已过期行，供状态展示）。
func (s *Store) GetProductionLease(ctx context.Context, siteID string) (*ProductionLease, bool, error) {
	return queryLease(ctx, s.db, siteID)
}

// queryLease 在给定查询器内读取租约行。
func queryLease(ctx context.Context, q store.Querier, siteID string) (*ProductionLease, bool, error) {
	var l ProductionLease
	var grantID *string
	err := q.QueryRow(ctx,
		`SELECT site_id, holder_instance, COALESCE(holder_node,''), lease_token, mode,
		        protection_tier, grant_id, epoch, heartbeat_at, expires_at
		 FROM rcs_core.site_production_lease WHERE site_id=$1`, siteID).
		Scan(&l.SiteID, &l.BootID, &l.NodeID, &l.LeaseToken, &l.Mode,
			&l.ProtectionTier, &grantID, &l.Epoch, &l.HeartbeatAt, &l.ExpiresAt)
	if err == store.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if grantID != nil {
		l.GrantID = *grantID
	}
	return &l, true, nil
}

// normalizeLeaseTTL 归一化租约时长：缺省 6s，上限 5 分钟。
func normalizeLeaseTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return DefaultLeaseTTL
	}
	if ttl > MaxLeaseTTL {
		return MaxLeaseTTL
	}
	return ttl
}

// GateEventInput 是一条 HA 门禁台账输入（20 §14.1 M5）。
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
	Approver   string
	Ticket     string
	ExpiresAt  *time.Time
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
	var expires any
	if in.ExpiresAt != nil {
		expires = *in.ExpiresAt
	}
	_, err := q.Exec(ctx,
		`INSERT INTO rcs_core.ha_gate_events
		 (site_id, gate, operation, decision, reason, boot_id, site_epoch,
		  lease_token, actor, approver, ticket, expires_at, detail, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,now())`,
		in.SiteID, in.Gate, in.Operation, in.Decision, in.Reason,
		nullableString(in.BootID), epoch, nullableString(in.LeaseToken),
		nullableString(in.Actor), nullableString(in.Approver), nullableString(in.Ticket),
		expires, detail)
	return err
}

// requestEpochKey 是请求代次在 context 中的键：服务入口解析一次，写入事务内
// 再次复核（20 §3.4 第 1 条：不能只信入口值）。
type requestEpochKey struct{}

// WithRequestEpoch 把请求携带的站点代次放入 context（供事务内复核）。
func WithRequestEpoch(ctx context.Context, epoch *uint64) context.Context {
	if epoch == nil {
		return context.WithValue(ctx, requestEpochKey{}, (*uint64)(nil))
	}
	v := *epoch
	return context.WithValue(ctx, requestEpochKey{}, &v)
}

// requestEpochFrom 取出请求代次；第二个返回值表示调用方是否显式设置过。
func requestEpochFrom(ctx context.Context) (*uint64, bool) {
	v, ok := ctx.Value(requestEpochKey{}).(*uint64)
	return v, ok
}

// recheckEpochTx 在写入事务内复核站点代次与代次策略（20 §3.4 第 1 条）。
// 未显式携带代次时按站点策略判定（observe 放行、enforce 拒绝）。
func (s *Store) recheckEpochTx(ctx context.Context, tx store.Tx, siteID string) error {
	reqEpoch, _ := requestEpochFrom(ctx)
	snap, err := s.loadEpochSnapshot(ctx, tx, siteID)
	if err != nil {
		return status.Errorf(codes.Unavailable, "EPOCH_STATE_UNAVAILABLE: 读取站点代次失败: %v", err)
	}
	if reqEpoch != nil {
		if *reqEpoch == snap.Epoch {
			return nil
		}
		return staleEpochError("请求代次 %d 与当前站点代次 %d（timeline %d）不一致",
			*reqEpoch, snap.Epoch, snap.TimelineID)
	}
	if snap.Enforcement == EpochEnforcementEnforce {
		return status.Errorf(codes.InvalidArgument,
			"INVALID_ARGUMENT: 缺少 dispatchEpoch，站点 %s 已启用强制校验", siteID)
	}
	return nil
}

// requireLeaseTx 在关键写入事务内复核生产租约（20 §4.2 规则 2）：
// 未启用 HA 的兼容部署直接放行；启用后必须由当前 boot_id 持有未过期租约。
func (s *Store) requireLeaseTx(ctx context.Context, tx store.Tx, siteID string) error {
	if s.ha == nil || !s.ha.Enabled() {
		return nil
	}
	lease, found, err := queryLease(ctx, tx, siteID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if !found || !lease.Active(now) {
		return status.Error(codes.FailedPrecondition,
			"LEASE_EXPIRED: 站点生产租约不可用，拒绝关键写入")
	}
	if s.ha.BootID() != "" && lease.BootID != s.ha.BootID() {
		return status.Error(codes.FailedPrecondition,
			"NOT_PRODUCER: 生产租约由其他启动实例持有")
	}
	return nil
}

// authoritativeEpoch 返回提交意图应携带的权威站点代次：HA 启用时取门禁运行时
// 在启动接管中确认的代次（D18 加固）；HA 关闭或代次未确认时保持调用方原值。
func (s *Store) authoritativeEpoch(current *uint64) *uint64 {
	if s.ha == nil || !s.ha.Enabled() {
		return current
	}
	epoch, ok := s.ha.CurrentEpoch()
	if !ok {
		return current
	}
	v := epoch
	return &v
}

// 提交栅栏使用的门禁台账操作标签（ha_gate_events.operation，20 §14.3）。
const (
	commitOpDispatch = "dispatch.commit"
	commitOpCharging = "charging.commit"
	// commitOpTerminal 是任务终态提交（R08：终态写入同事务复核租约与代次）。
	commitOpTerminal = "task.terminal"
	// commitOpTaskRunning 是任务执行态推进（R08：旧代次零业务写）。
	commitOpTaskRunning = "task.running"
	// commitOpIntentResult 是命令意图结果落库（R08：旧代次零业务写）。
	commitOpIntentResult = "intent.result"
)

// epochFenceDenial 是一次栅栏拒绝待补写的台账信息（R6：不在事务内申请连接）。
type epochFenceDenial struct {
	SiteID string
	Op     string
	Code   string
	Reason string
	Epoch  *uint64
}

// resolveEpochFenceTx 是提交事务内的站点代次栅栏（D18 加固，20 §3.4），返回
// 事务写值应使用的已校验站点代次；被拒绝时另返回待补写的台账信息（由调用方在
// 事务回滚后写入，避免事务持连接时再向连接池申请第二条连接造成自锁）。
//
// 与 recheckEpochTx 的关键区别：recheckEpochTx 读的是本进程所连的库并依赖请求
// 上下文，脑裂时旧主本地库仍是自己的代次，无法发现新主已在共享库晋升；因此这里
// 必须用 HAGuard 持有的权威代次与库内 current_site_epoch 比对，并把已校验的
// guard 代次作为写值返回（S1：写入不再二次重读视图）。
// 判定：
//   - 未启用 HA：不做栅栏，返回库内当前代次作为写值（兼容部署）；
//   - 启用 HA 但代次未确认：fail-closed（EPOCH_STATE_UNAVAILABLE，UNAVAILABLE/503）；
//   - 意图代次与本进程代次不一致：STALE_EPOCH（候选由旧代次构造）；
//   - 库内当前代次与本进程代次不一致：STALE_EPOCH（新主已晋升，旧主必须停写）。
//
// 栅栏只读视图、不加行锁，位于任何业务行锁之前，不改变既有事务锁序。
func (s *Store) resolveEpochFenceTx(ctx context.Context, tx store.Tx, siteID string,
	declared *uint64, op string) (uint64, *epochFenceDenial, error) {
	if s.ha == nil || !s.ha.Enabled() {
		current, _, err := currentSiteEpochQ(ctx, tx, siteID)
		if err != nil {
			return 0, nil, status.Errorf(codes.Unavailable,
				"EPOCH_STATE_UNAVAILABLE: 读取站点代次失败: %v", err)
		}
		return current, nil, nil
	}
	guardEpoch, ok := s.ha.CurrentEpoch()
	if !ok {
		reason := fmt.Sprintf("EPOCH_STATE_UNAVAILABLE: 本进程站点代次尚未确认，拒绝%s", op)
		return 0, &epochFenceDenial{
				SiteID: siteID, Op: op, Code: "EPOCH_STATE_UNAVAILABLE", Reason: reason,
			}, status.Error(codes.Unavailable,
				"EPOCH_STATE_UNAVAILABLE: 本进程站点代次尚未确认，拒绝关键写入")
	}
	current, _, err := currentSiteEpochQ(ctx, tx, siteID)
	if err != nil {
		reason := fmt.Sprintf("EPOCH_STATE_UNAVAILABLE: 读取站点代次失败: %v", err)
		return 0, &epochFenceDenial{
			SiteID: siteID, Op: op, Code: "EPOCH_STATE_UNAVAILABLE", Reason: reason,
			Epoch: &guardEpoch,
		}, status.Error(codes.Unavailable, reason)
	}
	if declared != nil && *declared != guardEpoch {
		err := staleEpochError("提交意图代次 %d 与本进程生产代次 %d 不一致",
			*declared, guardEpoch)
		return 0, &epochFenceDenial{
			SiteID: siteID, Op: op, Code: "STALE_EPOCH", Reason: err.Error(),
			Epoch: &guardEpoch,
		}, err
	}
	if current != guardEpoch {
		err := staleEpochError("本进程生产代次 %d 与当前站点代次 %d 不一致",
			guardEpoch, current)
		return 0, &epochFenceDenial{
			SiteID: siteID, Op: op, Code: "STALE_EPOCH", Reason: err.Error(),
			Epoch: &guardEpoch,
		}, err
	}
	return guardEpoch, nil, nil
}

// failCommitFence 先回滚事务释放连接，再尽力补写拒绝台账，最后返回原错误（R6）：
// 台账写入必须在回滚之后，否则事务持连接的并发提交会与台账写入争抢连接池。
func (s *Store) failCommitFence(ctx context.Context, tx store.Tx, denial *epochFenceDenial,
	err error) error {
	_ = tx.Rollback(ctx)
	s.recordCommitFenceDenial(ctx, denial)
	return err
}

// fenceDenialDedupWindow 是同一 (站点, 操作, 原因码) 拒绝台账的进程内去重窗口：
// HA 配置异常时每次 tick 都会拒绝，按窗口限频避免台账被放大（R6 ③）。
const fenceDenialDedupWindow = 30 * time.Second

// fenceDenialSeen 记录最近一次落库的拒绝键（进程内、容量有界）。
var fenceDenialSeen = struct {
	mu  sync.Mutex
	at  map[string]time.Time
	now func() time.Time
}{at: make(map[string]time.Time), now: time.Now}

// fenceDenialAllowed 判断本次拒绝是否应落库（窗口内同键只落一条）。
func fenceDenialAllowed(siteID, op, code string) (bool, time.Time) {
	now := fenceDenialSeen.now()
	key := siteID + "|" + op + "|" + code
	fenceDenialSeen.mu.Lock()
	defer fenceDenialSeen.mu.Unlock()
	if last, ok := fenceDenialSeen.at[key]; ok && now.Sub(last) < fenceDenialDedupWindow {
		return false, now
	}
	if len(fenceDenialSeen.at) >= 1024 {
		for k, v := range fenceDenialSeen.at {
			if now.Sub(v) >= fenceDenialDedupWindow {
				delete(fenceDenialSeen.at, k)
			}
		}
		if len(fenceDenialSeen.at) >= 1024 {
			fenceDenialSeen.at = make(map[string]time.Time)
		}
	}
	fenceDenialSeen.at[key] = now
	return true, now
}

// recordCommitFenceDenial 在事务回滚后尽力补写提交栅栏拒绝台账：
// 按 (site, op, code) 去重限频，写入使用去取消且 2s 超时的独立上下文，
// 失败仅告警，绝不影响调用方的业务错误。
func (s *Store) recordCommitFenceDenial(ctx context.Context, denial *epochFenceDenial) {
	if denial == nil {
		return
	}
	if ok, _ := fenceDenialAllowed(denial.SiteID, denial.Op, denial.Code); !ok {
		if s.ha != nil {
			s.ha.logger.Debug("commit fence denial suppressed (dedup)",
				"operation", denial.Op, "code", denial.Code)
		}
		return
	}
	detail := map[string]any{"code": denial.Code}
	if denial.Epoch != nil {
		detail["guardEpoch"] = *denial.Epoch
	}
	if s.ha != nil {
		detail["bootId"] = s.ha.BootID()
	}
	// R6 ②：脱离调用方取消/超时，单独 2s 预算，避免拖住调度主循环。
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := s.RecordGateEvent(writeCtx, &GateEventInput{
		SiteID: denial.SiteID, Gate: "site-epoch", Operation: denial.Op,
		Decision: gateDecisionDeny, Reason: denial.Code + ": " + denial.Reason,
		BootID: s.bootIDForEvent(), Epoch: denial.Epoch, Actor: "rcs-core", Detail: detail,
	}); err != nil && s.ha != nil {
		s.ha.logger.Warn("commit fence denial event write failed",
			"operation", denial.Op, "error", err)
	}
}

// missingEpochObserved 保证 observe 期缺失代次只记录一次审计，避免每请求放大。
var missingEpochObserved atomic.Bool
