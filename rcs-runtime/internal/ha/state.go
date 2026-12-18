// Package ha 提供双机接管（D18）的纯逻辑：生产模式与保护档判定、HA 门禁
// 文件读取与 boot_id 运行时复核。本包不访问数据库、不持有进程状态，供
// rcs-core 与接入进程（rcs-api / 设备适配器）共用，便于单元测试。
//
// 设计依据：06部署恢复监控与验收.md §2「派发门禁与在途恢复」、
// 07服务化架构与接口.md §5「部署与接管」、10软件开发方案.md §5「存储与运行角色」。
package ha

import (
	"fmt"
	"strings"
)

// 应用生产模式（06 §2）：入口状态、写入门禁、派发门禁与按设备/区域的业务冻结
// 独立呈现，本包只判定站点级模式与操作是否放行。
const (
	ModeStandby        = "STANDBY"         // 待命：不写入、不派发、不投递
	ModeReconciling    = "RECONCILING"     // 对账：只读与观测，不放行写入与派发
	ModeActiveSync     = "ACTIVE_SYNC"     // 同步主用：关键事务具备同步持久化证据
	ModeWritePaused    = "WRITE_PAUSED"    // 关键写入暂停：保留查询、观测与已提交回传
	ModeActiveDegraded = "ACTIVE_DEGRADED" // 受控降级主用：仅在授权范围与有效期内放行
)

// 四档数据保护级别（06 §2）：同步关键事务 / 异步 WAL / 降级单机 / 停写。
const (
	ProtectionSyncCritical = "SYNC_CRITICAL" // 同步副本确认关键事务后才应答、发令或回传
	ProtectionAsyncWAL     = "ASYNC_WAL"     // 异步 WAL 可用但无同步确认（需降级授权）
	ProtectionDegraded     = "DEGRADED"      // 降级单机生产（需授权、唯一生产者与现场对账）
	ProtectionWriteStop    = "WRITE_STOP"    // 停写：只读、观测与已提交结果投递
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
)

// 降级授权可用范围（scope 取值）：与受控操作对应，授权必须显式列出范围。
const (
	ScopeIngress  = "ingress"
	ScopeDispatch = "dispatch"
	ScopeRelease  = "release"
	ScopeOutbox   = "outbox"
	ScopeObserve  = "observe"
)

// Decision 是一次门禁判定的输入快照：站点当前模式、保护档、降级授权范围与
// 有效性（有效期、代次与时间线核对由调用方完成）。
type Decision struct {
	Mode           string   // 站点生产模式
	Protection     string   // 数据保护档
	Scope          []string // 有效降级授权的业务范围
	DegradedValid  bool     // 降级授权存在、未过期且代次/时间线匹配
	DegradedReason string   // 降级授权不可用原因（审计用）
	LeaseHeld      bool     // 本节点持有有效生产租约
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
)

// ProtectionForMode 返回模式对应的数据保护档（未知模式按停写处理）。
func ProtectionForMode(mode string) string {
	switch mode {
	case ModeActiveSync:
		return ProtectionSyncCritical
	case ModeActiveDegraded:
		return ProtectionDegraded
	case ModeWritePaused, ModeReconciling, ModeStandby:
		return ProtectionWriteStop
	default:
		return ProtectionWriteStop
	}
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
	case ProtectionSyncCritical, ProtectionAsyncWAL, ProtectionDegraded, ProtectionWriteStop:
		return true
	}
	return false
}

// HasScope 判断降级授权范围是否包含指定业务范围。
func HasScope(scope []string, want string) bool {
	for _, s := range scope {
		if strings.TrimSpace(s) == want {
			return true
		}
	}
	return false
}

// NormalizeScope 去空白、去重并保持输入顺序，便于持久化与审计比对。
func NormalizeScope(scope []string) []string {
	out := make([]string, 0, len(scope))
	seen := make(map[string]bool, len(scope))
	for _, s := range scope {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// Allow 按当前模式、保护档与降级授权判定操作是否放行。
//
// 规则（06 §2）：
//   - 只读查询在所有模式放行；
//   - 待命（STANDBY）不接受任何写入、观测、会话或投递；
//   - 对账（RECONCILING）允许只读与现场观测/会话登记，不放行写入、派发与投递；
//   - 同步主用（ACTIVE_SYNC）全量放行；
//   - 停写（WRITE_PAUSED）只放行查询、观测、会话登记，以及「已提交 Outbox 的
//     幂等投递与结果回传确认」（06 §2：暂停关键应答和新派发，继续查询、保存
//     现场观测并维持未决资源保护；已确认结果仍需回传）；
//   - 降级（ACTIVE_DEGRADED）只在降级授权有效且范围覆盖该操作时放行；授权
//     过期返回 DEGRADED_AUTH_EXPIRED，由调用方落库转为 WRITE_PAUSED。
//
// 生产租约要求：写入、派发与投递必须由持有有效租约的唯一生产者执行；
// 只读与现场观测不要求租约（观测用于恢复对账，可在租约尚未取得时保存）。
func Allow(d Decision, op string) error {
	if !ValidMode(d.Mode) {
		return Deny(CodeGateDenied, "站点生产模式 %q 未登记，按拒绝处理", d.Mode)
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

	switch op {
	case OpObservation, OpSessionRegister:
		// 待命已在上面拒绝；其余模式允许保存现场观测与会话基线。
		return nil

	case OpOutboxClaim, OpOutboxConfirm:
		switch d.Mode {
		case ModeActiveSync, ModeWritePaused:
			return nil
		case ModeActiveDegraded:
			if !d.DegradedValid {
				return degradedDenial(d, op)
			}
			// 已提交结果投递在降级期保持可用，不额外要求 outbox 范围：
			// 这些事件在业务事务中已提交，重投沿用原 eventId，副作用幂等。
			return nil
		default:
			return Deny(CodeGateDenied, "站点处于 %s，暂不投递已提交结果", d.Mode)
		}

	case OpIngressAccept, OpDispatch, OpActivate:
		if d.Mode == ModeActiveSync {
			return nil
		}
		if d.Mode == ModeActiveDegraded {
			if !d.DegradedValid {
				return degradedDenial(d, op)
			}
			scope := scopeForOp(op)
			if scope != "" && !HasScope(d.Scope, scope) {
				return Deny(CodeDegradedRequired,
					"降级授权范围 %v 未覆盖 %s（需要 %s）", d.Scope, op, scope)
			}
			return nil
		}
		if d.Mode == ModeWritePaused {
			return Deny(CodeWritePaused, "站点处于 WRITE_PAUSED，拒绝 %s", op)
		}
		return Deny(CodeGateDenied, "站点处于 %s，拒绝 %s", d.Mode, op)

	default:
		return Deny(CodeGateDenied, "未知操作 %q，按拒绝处理", op)
	}
}

// degradedDenial 生成降级授权不可用的拒绝：过期单独成码，其余按缺少授权。
func degradedDenial(d Decision, op string) error {
	if strings.Contains(d.DegradedReason, "expired") {
		return Deny(CodeDegradedExpired, "降级授权已过期，拒绝 %s", op)
	}
	return Deny(CodeDegradedRequired, "降级授权不可用（%s），拒绝 %s", d.DegradedReason, op)
}

// RequiresLease 判断操作是否必须由持有有效生产租约的节点执行：写入、派发与
// 已提交结果投递要求唯一生产者；只读、现场观测与会话登记不要求租约
// （观测用于接管对账，可在租约取得前保存）。
func RequiresLease(op string) bool {
	switch op {
	case OpIngressAccept, OpDispatch, OpOutboxClaim, OpOutboxConfirm, OpActivate:
		return true
	}
	return false
}

// scopeForOp 把受控操作映射为降级授权范围。
func scopeForOp(op string) string {
	switch op {
	case OpIngressAccept:
		return ScopeIngress
	case OpDispatch:
		return ScopeDispatch
	case OpActivate:
		return ScopeRelease
	case OpOutboxClaim, OpOutboxConfirm:
		return ScopeOutbox
	case OpObservation, OpSessionRegister:
		return ScopeObserve
	}
	return ""
}
