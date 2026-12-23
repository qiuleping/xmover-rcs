// Package ha 提供双机接管（D18）的纯逻辑：生产模式、四阶段子状态、数据保护
// 档位、降级授权范围判定，以及 HA 门禁文件读取与 boot_id 运行时复核。本包
// 不访问数据库、不持有进程状态，供 rcs-core 与接入进程共用，便于单元测试。
//
// 设计依据：rcs-architecture/20双机接管设计.md v2.0 §4.1（四阶段与五状态）、
// §4.3（本地门禁）、§6.1（四档保护）、§7.1（降级授权）、§14.3（门禁文件）。
package ha

import (
	"fmt"
	"strings"
)

// 运行时生产状态（20 §4.1）：五状态与 04 的四阶段是映射关系，
// RECONCILING 拆 data/ingress 两个子阶段，WRITE_PAUSED 是门禁关闭状态而非操作阶段。
const (
	ModeStandby        = "STANDBY"         // 待命：无租约/非主库，不写入、不派发
	ModeReconciling    = "RECONCILING"     // 对账：数据恢复或接入对账子阶段
	ModeActiveSync     = "ACTIVE_SYNC"     // 生产：档位为 SYNC_CRITICAL 或 ASYNC_WAL
	ModeWritePaused    = "WRITE_PAUSED"    // 停写：只保留查询、观测与已提交结果投递
	ModeActiveDegraded = "ACTIVE_DEGRADED" // 降级生产：仅授权范围与有效期内放行
)

// RECONCILING 子阶段（20 §4.1：拆 data/ingress，便于 RTO 分段取证）。
const (
	ReconcilePhaseData    = "data"    // 数据恢复：PG/Redis/WAL/备份校验
	ReconcilePhaseIngress = "ingress" // 接入对账：VIP/MQTT、只读回执、任务资源对账
)

// 四档数据保护（20 §6.1）：与生产状态正交，落在租约与生产状态行上。
const (
	ProtectionSyncCritical = "SYNC_CRITICAL" // 关键事务同步备库确认，RPO=0
	ProtectionAsyncWAL     = "ASYNC_WAL"     // 常态：异步流复制 + 5 分钟 WAL，RPO≤5 分钟
	ProtectionDegraded     = "DEGRADED"      // 双签授权单机，RPO 实测≤5 分钟
	ProtectionPaused       = "PAUSED"        // 同步丢失且无授权：停写
)

// 受控操作类别：核心在服务入口与存储入口按操作类别判定门禁。
const (
	OpQuery           = "query"            // 只读查询
	OpObservation     = "device.observe"   // 现场观测：状态快照、可靠控制事件
	OpSessionRegister = "device.session"   // 设备会话登记（建立观测基线）
	OpIngressAccept   = "ingress.accept"   // 新业务受理与控制写（任务、取消、改优先级）
	OpDispatch        = "dispatch.command" // 新发令：资源授权、调度提交、命令外发许可
	OpOutboxClaim     = "outbox.claim"     // Outbox 领取（已提交结果投递）
	OpOutboxConfirm   = "outbox.confirm"   // Outbox 投递确认
	OpActivate        = "release.activate" // 发布激活
	// 控制台处置（22 契约 Q9–Q12）：读、重投、导出与复核分别判定，
	// 避免把写能力混入只读查询，也避免停写期误放行复核。
	OpConsoleRead       = "console.read"       // 证据/回传只读查询
	OpConsoleResend     = "console.resend"     // 回传单条重投（已提交结果的投递）
	OpConsoleExport     = "console.export"     // 证据导出（数据外带）
	OpConsoleReevaluate = "console.reevaluate" // 派发门禁人工复核
	// D18/L-01 降级授权授予与撤销：属于“恢复前的授权登记”而非业务写入，
	// 必须在 WRITE_PAUSED 与 ACTIVE_DEGRADED 下可用（否则无法用受控入口恢复）。
	OpDegradeGrant  = "ha.degrade.grant"  // 授予降级授权（双签 + 审计）
	OpDegradeRevoke = "ha.degrade.revoke" // 撤销降级授权（立即生效）
)

// 降级授权动作名（scope.allowedActions）：授权显式列出允许的关键动作。
const (
	ActionIngress  = "ingress.accept"
	ActionDispatch = "dispatch"
	ActionRelease  = "release.activate"
	ActionOutbox   = "outbox"
	ActionObserve  = "observe"
	ActionQuery    = "query"
)

// DegradedScope 是降级授权范围（20 §7.1：站点、域/设施组/区域、允许动作、
// 是否只保在途；禁止新任务类型/新区域/新设备组）。
// 默认（AllowedActions 为空）只放行在途派发与已提交 Outbox，受理与激活需显式授权。
type DegradedScope struct {
	Domains        []string `json:"domains,omitempty"`        // 允许的调度域白名单
	FacilityGroups []string `json:"facilityGroups,omitempty"` // 允许的设施组白名单
	Areas          []string `json:"areas,omitempty"`          // 允许的区域白名单
	InFlightOnly   bool     `json:"inFlightOnly"`             // 只保已受理/在途任务
	AllowedActions []string `json:"allowedActions,omitempty"` // 显式允许的关键动作
}

// Normalize 去空白、去重并保持输入顺序，便于持久化与审计比对。
func (s DegradedScope) Normalize() DegradedScope {
	return DegradedScope{
		Domains:        normalizeList(s.Domains),
		FacilityGroups: normalizeList(s.FacilityGroups),
		Areas:          normalizeList(s.Areas),
		InFlightOnly:   s.InFlightOnly,
		AllowedActions: normalizeList(s.AllowedActions),
	}
}

// Allows 判断授权范围是否覆盖指定操作。
// 未显式列出 allowedActions 时按 U5 默认：只放行在途派发、观测与已提交 Outbox，
// 新任务受理与发布激活默认拒绝（激活需“仅已批准范围”显式授权）。
func (s DegradedScope) Allows(op string) bool {
	action := actionForOp(op)
	if action == "" {
		return false
	}
	if len(s.AllowedActions) == 0 {
		switch action {
		case ActionDispatch, ActionOutbox, ActionObserve, ActionQuery:
			return true
		default:
			return false
		}
	}
	for _, v := range s.AllowedActions {
		if v == action {
			return true
		}
	}
	return false
}

// actionForOp 把受控操作映射为授权动作名。
func actionForOp(op string) string {
	switch op {
	case OpIngressAccept:
		return ActionIngress
	case OpDispatch:
		return ActionDispatch
	case OpActivate:
		return ActionRelease
	case OpOutboxClaim, OpOutboxConfirm:
		return ActionOutbox
	case OpObservation, OpSessionRegister:
		return ActionObserve
	case OpQuery, OpConsoleRead, OpConsoleExport:
		return ActionQuery
	case OpConsoleResend:
		return ActionOutbox
	case OpConsoleReevaluate:
		return ActionDispatch
	}
	return ""
}

// Decision 是一次门禁判定的输入快照：站点当前模式、RECONCILING 子阶段、
// 保护档、降级授权范围与有效性（有效期/代次/时间线由调用方核对）。
type Decision struct {
	Mode           string
	ReconcilePhase string
	Protection     string
	Scope          DegradedScope
	DegradedValid  bool
	DegradedReason string
	LeaseHeld      bool
}

// Denial 是门禁拒绝结果，携带稳定业务码与可审计原因。
type Denial struct {
	Code   string
	Detail string
}

// Error 实现 error；核心把它映射为 gRPC FailedPrecondition 与业务码前缀。
func (d *Denial) Error() string {
	if d.Detail == "" {
		return d.Code
	}
	return d.Code + ": " + d.Detail
}

// Deny 构造门禁拒绝。
func Deny(code, format string, args ...any) error {
	return &Denial{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// 门禁拒绝码：均为稳定业务码，调用方据码区分可重试与需人工处置。
const (
	CodeGateDenied        = "HA_GATE_DENIED"         // 模式/门禁不放行
	CodeWritePaused       = "WRITE_PAUSED"           // 停写期拒绝新的关键写入/派发
	CodeNotProducer       = "NOT_PRODUCER"           // 未持有生产租约或 boot_id 不符
	CodeDegradedRequired  = "DEGRADED_AUTH_REQUIRED" // 降级主用缺少覆盖该操作的授权
	CodeDegradedExpired   = "DEGRADED_AUTH_EXPIRED"  // 降级授权已过期（应转停写）
	CodeGateUnavailable   = "HA_GATE_UNAVAILABLE"    // 门禁文件不可读（按拒绝处理）
	CodeGateBootMismatch  = "HA_GATE_BOOT_MISMATCH"  // 门禁 boot_id 与当前启动不符
	CodeGateEpochMismatch = "HA_GATE_EPOCH_MISMATCH" // 门禁代次与站点当前代次不符
	CodeGateSiteMismatch  = "HA_GATE_SITE_MISMATCH"  // 门禁站点与当前站点不符
	CodeGateExpired       = "HA_GATE_EXPIRED"        // 门禁已过授权到期时间
	CodeGatePermission    = "HA_GATE_PERMISSION"     // 门禁文件权限过宽（应为 0600）
)

// ProtectionForMode 返回模式的默认保护档（ACTIVE_SYNC 默认常态 ASYNC_WAL）。
func ProtectionForMode(mode string) string {
	switch mode {
	case ModeActiveSync:
		return ProtectionAsyncWAL
	case ModeActiveDegraded:
		return ProtectionDegraded
	case ModeWritePaused, ModeReconciling, ModeStandby:
		return ProtectionPaused
	default:
		return ProtectionPaused
	}
}

// ValidProtectionTierForMode 校验模式与保护档组合（20 §4.1/§6.1）。
// ACTIVE_SYNC 允许 SYNC_CRITICAL/ASYNC_WAL；ACTIVE_DEGRADED 只允许 DEGRADED；
// 其余状态为 PAUSED。
func ValidProtectionTierForMode(mode, tier string) bool {
	switch mode {
	case ModeActiveSync:
		return tier == ProtectionSyncCritical || tier == ProtectionAsyncWAL
	case ModeActiveDegraded:
		return tier == ProtectionDegraded
	case ModeWritePaused, ModeReconciling, ModeStandby:
		return tier == ProtectionPaused
	}
	return false
}

// ValidOp 判断是否为已登记的受控操作类别。
func ValidOp(op string) bool {
	switch op {
	case OpQuery, OpObservation, OpSessionRegister, OpIngressAccept,
		OpDispatch, OpOutboxClaim, OpOutboxConfirm, OpActivate,
		OpConsoleRead, OpConsoleResend, OpConsoleExport, OpConsoleReevaluate,
		OpDegradeGrant, OpDegradeRevoke:
		return true
	}
	return false
}

// isDegradeAdminOp 判断是否为降级授权的授予/撤销（授权登记类操作）：
// 不受降级范围约束，且在 WRITE_PAUSED / ACTIVE_DEGRADED 下必须放行。
func isDegradeAdminOp(op string) bool {
	return op == OpDegradeGrant || op == OpDegradeRevoke
}

// ValidAction 判断是否为已登记的降级授权允许动作（scope.allowedActions）。
func ValidAction(action string) bool {
	switch action {
	case ActionIngress, ActionDispatch, ActionRelease, ActionOutbox, ActionObserve, ActionQuery:
		return true
	}
	return false
}

// ValidMode 判断是否为已登记的生产模式。
func ValidMode(mode string) bool {
	switch mode {
	case ModeStandby, ModeReconciling, ModeActiveSync, ModeWritePaused, ModeActiveDegraded:
		return true
	}
	return false
}

// ValidProtection 判断是否为四档保护之一。
func ValidProtection(level string) bool {
	switch level {
	case ProtectionSyncCritical, ProtectionAsyncWAL, ProtectionDegraded, ProtectionPaused:
		return true
	}
	return false
}

// ValidReconcilePhase 判断 RECONCILING 子阶段是否合法（data/ingress）。
func ValidReconcilePhase(phase string) bool {
	return phase == ReconcilePhaseData || phase == ReconcilePhaseIngress
}

// Allow 按当前模式、RECONCILING 子阶段、保护档与降级授权判定操作是否放行。
//
// 规则（20 §4.1、§8.2、§6.1）：
//   - 只读查询在所有模式放行；
//   - STANDBY 拒绝一切写入、观测、会话与投递；
//   - RECONCILING(data) 允许只读与设备只读接入；RECONCILING(ingress) 另放行
//     已提交 Outbox 的对账/续投；两者都禁止新受理、新派发与激活切换；
//   - ACTIVE_SYNC 全量放行（档位由调用方核对）；
//   - WRITE_PAUSED 只放行查询、观测、会话登记、已提交 Outbox 幂等投递与结果回传；
//   - ACTIVE_DEGRADED 只在授权有效且范围覆盖该操作时放行；授权过期返回
//     DEGRADED_AUTH_EXPIRED，由调用方落库转为 WRITE_PAUSED。
//
// 生产租约：除只读外的操作都要求持有有效租约（20 §4.2：无租约即 STANDBY）。
func Allow(d Decision, op string) error {
	if !ValidMode(d.Mode) {
		return Deny(CodeGateDenied, "站点生产模式 %q 未登记，按拒绝处理", d.Mode)
	}
	if !ValidOp(op) {
		return Deny(CodeGateDenied, "未知操作 %q，按拒绝处理", op)
	}
	if op == OpQuery {
		return nil
	}
	if d.Mode == ModeStandby {
		return Deny(CodeGateDenied, "站点处于 STANDBY，不接受 %s", op)
	}
	if RequiresLease(op) && !d.LeaseHeld {
		return Deny(CodeNotProducer, "本节点未持有站点生产租约，拒绝 %s", op)
	}

	switch d.Mode {
	case ModeReconciling:
		switch op {
		case OpObservation, OpSessionRegister:
			return nil
		case OpOutboxClaim, OpOutboxConfirm:
			// 接入对账包含 Outbox 续投；数据恢复子阶段尚不投递。
			if d.ReconcilePhase == ReconcilePhaseIngress {
				return nil
			}
			return Deny(CodeGateDenied, "RECONCILING(%s) 暂不投递已提交结果",
				phaseOrData(d.ReconcilePhase))
		default:
			return Deny(CodeGateDenied, "RECONCILING(%s) 拒绝 %s",
				phaseOrData(d.ReconcilePhase), op)
		}

	case ModeWritePaused:
		switch op {
		case OpObservation, OpSessionRegister, OpOutboxClaim, OpOutboxConfirm,
			OpConsoleRead, OpConsoleResend, OpConsoleExport:
			// 22 契约 §1.4：停写期证据查询、导出与单条重投仍可用（只读或已提交结果投递）。
			return nil
		case OpDegradeGrant, OpDegradeRevoke:
			// 20 §9.3：停写期必须能授予/撤销降级授权，否则恢复路径无受控入口
			// （L-01）。授予只登记授权，不改变生产模式；撤销立即生效。
			return nil
		default:
			return Deny(CodeWritePaused, "站点处于 WRITE_PAUSED，拒绝 %s", op)
		}

	case ModeActiveSync:
		return nil

	case ModeActiveDegraded:
		// 授权登记类操作不受降级范围约束：撤销必须始终可用（20 §7.1 规则 5），
		// 授予用于到期前的重新审批换证（规则 4）。
		if isDegradeAdminOp(op) {
			return nil
		}
		if !d.DegradedValid {
			return degradedDenial(d, op)
		}
		if !d.Scope.Allows(op) {
			return Deny(CodeDegradedRequired,
				"降级授权范围未覆盖 %s（allowedActions=%v）", op, d.Scope.AllowedActions)
		}
		return nil

	default:
		return Deny(CodeGateDenied, "站点处于 %s，拒绝 %s", d.Mode, op)
	}
}

// phaseOrData 返回可读的 RECONCILING 子阶段（缺省 data）。
func phaseOrData(phase string) string {
	if phase == "" {
		return ReconcilePhaseData
	}
	return phase
}

// degradedDenial 生成降级授权不可用的拒绝：过期单独成码，其余按缺少授权。
func degradedDenial(d Decision, op string) error {
	if strings.Contains(d.DegradedReason, "expired") {
		return Deny(CodeDegradedExpired, "降级授权已过期，拒绝 %s", op)
	}
	return Deny(CodeDegradedRequired, "降级授权不可用（%s），拒绝 %s", d.DegradedReason, op)
}

// RequiresLease 判断操作是否必须由持有有效生产租约的节点执行。
// 20 §4.2：无有效租约即 STANDBY，只读查询除外。
func RequiresLease(op string) bool {
	return op != OpQuery
}

// normalizeList 去空白、去重并保持输入顺序。
func normalizeList(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}
