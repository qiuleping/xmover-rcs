package core

// 双机接管启动与租约续约（D18）：启动时读取 PG 晋升/时间线证据幂等分配站点
// 代次，取得唯一生产租约，按门禁文件进入 RECONCILING(data/ingress)、STANDBY
// 或 WRITE_PAUSED；生产开放由运维在对账与探针通过后显式调用
// （20双机接管设计.md §4.1 状态机、§9.1 计划切换、§11.1 启动顺序）。

import (
	"context"
	"errors"
	"time"

	"rcs.local/runtime/internal/ha"
)

// BootstrapResult 是启动接管结果（供入口日志与状态展示）。
type BootstrapResult struct {
	Epoch          uint64
	Mode           string
	ReconcilePhase string
	LeaseToken     string
	IngressGate    bool
	DispatchGate   bool
	AllocatedEpoch bool
	Warning        string
}

// Bootstrap 执行启动接管：
//  1. RCS_HA_MODE=standby 或 PG 备库：保持 STANDBY，不分配代次、不取租约；
//  2. 分配（script 模式仅读取）站点代次，普通重启命中同一 timeline 不推进；
//  3. 取得生产租约（其他节点持有时保持 STANDBY）；
//  4. 进入 RECONCILING(data)；ingress 门禁通过后进入 RECONCILING(ingress)；
//     仅当显式开启 AutoActivate（开发/演练）才直接进入 ACTIVE_SYNC。
//
// 返回错误仅供入口记录告警，不阻断进程启动：核心在没有生产授权时保持
// 只读/停写，由接管流程修正门禁或租约后重新判定。
func (g *HAGuard) Bootstrap(ctx context.Context, promotionKey string) (BootstrapResult, error) {
	result := BootstrapResult{Mode: ha.ModeStandby}
	if !g.Enabled() {
		return result, nil
	}
	if g.cfg.Mode == "standby" {
		result.Warning = "RCS_HA_MODE=standby，本节点保持待命"
		g.setState(ctx, ha.ModeStandby, "", ha.ProtectionPaused,
			"待命节点不取得生产租约", "")
		return result, nil
	}
	if g.bootID == "" {
		result.Warning = "未取得 boot_id，门禁无法复核"
	}
	evidence, err := g.store.ReadPGEpochEvidence(ctx, promotionKey)
	if err != nil {
		result.Warning = err.Error()
		g.setState(ctx, ha.ModeWritePaused, "", ha.ProtectionPaused,
			"PG 代次证据不可用，关键写入暂停", "")
		result.Mode = ha.ModeWritePaused
		return result, err
	}
	if evidence.InRecovery {
		// 备库不分配代次、不接受写入；晋升后由接管流程重新执行 Bootstrap。
		g.setState(ctx, ha.ModeStandby, "", ha.ProtectionPaused,
			"当前节点为 PG 备库，保持待命", "")
		return result, nil
	}

	// 站点代次：接管脚本优先（script 只读），核心兜底分配（core）。
	if g.cfg.Allocator == EpochAllocatorCore {
		alloc, aerr := g.store.EnsureSiteEpoch(ctx, g.cfg.SiteID, evidence)
		if aerr != nil {
			result.Warning = aerr.Error()
			g.setState(ctx, ha.ModeWritePaused, "", ha.ProtectionPaused,
				"站点代次分配失败，关键写入暂停", "")
			result.Mode = ha.ModeWritePaused
			return result, aerr
		}
		result.Epoch = alloc.Epoch
		result.AllocatedEpoch = alloc.Allocated
	} else {
		current, currentTimeline, has, cerr := g.store.CurrentSiteEpochInfo(ctx, g.cfg.SiteID)
		if cerr != nil {
			result.Warning = cerr.Error()
			g.setState(ctx, ha.ModeWritePaused, "", ha.ProtectionPaused,
				"读取站点代次失败，关键写入暂停", "")
			result.Mode = ha.ModeWritePaused
			return result, cerr
		}
		if !has {
			// 20 §3.2：接管脚本尚未分配代次时不得开放业务。
			result.Warning = "接管脚本尚未分配站点代次，保持 WRITE_PAUSED"
			g.setState(ctx, ha.ModeWritePaused, "", ha.ProtectionPaused,
				"等待接管脚本分配站点代次", "")
			result.Mode = ha.ModeWritePaused
			return result, nil
		}
		if currentTimeline != evidence.TimelineID {
			// 晋升后 timeline 已变化但脚本未分配新代次：核心不得沿用旧代次开放。
			result.Warning = "接管脚本未按当前 timeline 分配站点代次，保持 WRITE_PAUSED"
			g.setState(ctx, ha.ModeWritePaused, "", ha.ProtectionPaused,
				"站点代次与当前 PG 时间线不一致", "")
			result.Mode = ha.ModeWritePaused
			return result, nil
		}
		result.Epoch = current
	}
	// 记录本进程权威代次：后续关键写入事务内以该代次与库内当前代次比对。
	g.setEpoch(result.Epoch)

	lease, err := g.store.AcquireProductionLease(ctx, LeaseAcquireInput{
		SiteID: g.cfg.SiteID, BootID: g.bootID, NodeID: g.cfg.NodeID,
		TTL: g.cfg.LeaseTTL, ProtectionTier: ha.ProtectionAsyncWAL,
	})
	if err != nil {
		result.Warning = err.Error()
		mode := ha.ModeStandby
		reason := "未取得生产租约，保持待命"
		if !errors.Is(err, ErrLeaseHeld) {
			mode = ha.ModeWritePaused
			reason = "生产租约取得失败，关键写入暂停"
		}
		g.setState(ctx, mode, "", ha.ProtectionPaused, reason, "")
		result.Mode = mode
		return result, err
	}
	result.LeaseToken = lease.LeaseToken

	// 数据恢复子阶段：租约与代次就绪，但尚未接入对账。
	g.setState(ctx, ha.ModeReconciling, ha.ReconcilePhaseData, ha.ProtectionPaused,
		"取得租约与站点代次，等待数据恢复与接入对账", lease.LeaseToken)
	result.Mode = ha.ModeReconciling
	result.ReconcilePhase = ha.ReconcilePhaseData

	// 门禁文件可读性：解析失败属于异常，直接停写；文件缺失只是尚未批准。
	for _, name := range []string{ha.GateIngress, ha.GateDispatch} {
		if reading := g.gates.Read(name); reading.Err != nil {
			result.Warning = reading.Err.Error()
			g.setState(ctx, ha.ModeWritePaused, "", ha.ProtectionPaused,
				"门禁文件异常，关键写入暂停："+reading.Err.Error(), lease.LeaseToken)
			result.Mode = ha.ModeWritePaused
			return result, reading.Err
		}
	}

	ingressOK := g.gates.CheckOK(ha.GateIngress, g.cfg.SiteID, &result.Epoch)
	dispatchOK := g.gates.CheckOK(ha.GateDispatch, g.cfg.SiteID, &result.Epoch)
	result.IngressGate = ingressOK
	result.DispatchGate = dispatchOK
	switch {
	case ingressOK:
		// 入口授权已建：进入接入对账子阶段（仍禁止新任务与新派发）。
		g.setState(ctx, ha.ModeReconciling, ha.ReconcilePhaseIngress, ha.ProtectionPaused,
			"入口授权通过，进入接入对账", lease.LeaseToken)
		result.Mode = ha.ModeReconciling
		result.ReconcilePhase = ha.ReconcilePhaseIngress
		if dispatchOK && g.cfg.AutoActivate {
			if aerr := g.ActivateProduction(ctx, "rcs-core", ha.ProtectionAsyncWAL); aerr != nil {
				result.Warning = aerr.Error()
				return result, aerr
			}
			result.Mode = ha.ModeActiveSync
			result.ReconcilePhase = ""
		}
	case dispatchOK:
		// 门禁状态不一致（有派发无入口）：按门禁撤销处理，进入停写。
		result.Warning = "dispatch 门禁存在但 ingress 门禁缺失，进入 WRITE_PAUSED"
		g.setState(ctx, ha.ModeWritePaused, "", ha.ProtectionPaused,
			result.Warning, lease.LeaseToken)
		result.Mode = ha.ModeWritePaused
		result.ReconcilePhase = ""
	default:
		// 双门禁均未建：停留在数据恢复子阶段。
		g.setState(ctx, ha.ModeReconciling, ha.ReconcilePhaseData, ha.ProtectionPaused,
			"门禁尚未批准，等待数据恢复", lease.LeaseToken)
	}
	return result, nil
}

// setState 是启动/续约路径的状态写入（失败仅记录，不阻断进程）。
// 携带本节点 boot_id：租约已由其他节点持有时写入被拒绝，失权节点只保留节点
// 本地待命判定，不得把站点状态覆盖成 STANDBY（D19-BUG-02）。
func (g *HAGuard) setState(ctx context.Context, mode, phase, protection, reason, leaseToken string) {
	_, err := g.store.SetProductionState(ctx, ProductionStateInput{
		SiteID: g.cfg.SiteID, Mode: mode, ReconcilePhase: phase,
		ProtectionLevel: protection, Reason: reason,
		Actor: "rcs-core", LeaseToken: leaseToken, HolderBootID: g.bootID,
	})
	switch {
	case err == nil:
	case errors.Is(err, ErrProductionStateHeld):
		// 站点状态由在线节点维护：本节点不写库，仅按本地无租约事实进入待命。
		g.logger.Warn("site production state held by online node, keep node-local standby",
			"bootId", g.bootID, "mode", mode, "error", err)
	default:
		g.logger.Warn("set production state failed", "mode", mode, "error", err)
	}
}

// RunLeaseRenewal 周期续约生产租约（缺省 2s/6s）；丢失租约后写入 STANDBY
// 并退出循环，防止旧主复电后继续写入或发令。
func (g *HAGuard) RunLeaseRenewal(ctx context.Context) {
	if !g.Enabled() || g.bootID == "" || g.cfg.Mode == "standby" {
		return
	}
	interval := g.cfg.Heartbeat
	if interval <= 0 {
		interval = DefaultLeaseHeartbeat
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		lease, found, err := g.store.GetProductionLease(ctx, g.cfg.SiteID)
		if err != nil {
			g.logger.Warn("read production lease failed", "error", err)
			continue
		}
		if !found || lease.BootID != g.bootID {
			g.logger.Warn("production lease held by other boot", "bootId", g.bootID)
			g.setState(ctx, ha.ModeStandby, "", ha.ProtectionPaused,
				"生产租约已由其他节点持有，退出生产", "")
			return
		}
		if _, err := g.store.RenewProductionLease(ctx, g.cfg.SiteID, g.bootID,
			lease.LeaseToken, g.cfg.LeaseTTL); err != nil {
			g.logger.Warn("production lease renewal failed", "error", err)
			g.setState(ctx, ha.ModeStandby, "", ha.ProtectionPaused,
				"生产租约续约失败，退出生产", "")
			return
		}
	}
}
