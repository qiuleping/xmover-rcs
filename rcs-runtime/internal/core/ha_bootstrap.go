package core

// 双机接管启动与租约续约（D18）：启动时读取 PG 晋升/时间线证据幂等分配站点
// 代次，取得唯一生产租约，按门禁文件进入 ACTIVE_SYNC / WRITE_PAUSED / STANDBY；
// 运行期按租约周期续约，丢失租约立即退出生产状态（06 §2、07 §5）。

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
	LeaseToken     string
	DispatchGate   bool
	AllocatedEpoch bool
	Warning        string
}

// Bootstrap 执行启动接管：
//  1. 读取 PG 证据；备库不推进代次，进入 STANDBY；
//  2. 幂等分配站点代次（普通重启不推进）；
//  3. 取得生产租约（其他节点持有时进入 STANDBY）；
//  4. 复核 dispatch 门禁：通过进入 ACTIVE_SYNC，否则 WRITE_PAUSED（仍可投递已提交结果）。
//
// 返回错误仅供入口记录告警，不阻断进程启动：核心在没有生产授权时保持
// 只读/停写，由接管流程修正门禁或租约后重新判定。
func (g *HAGuard) Bootstrap(ctx context.Context, promotionKey string) (BootstrapResult, error) {
	result := BootstrapResult{Mode: ha.ModeStandby}
	if !g.Enabled() {
		return result, nil
	}
	if g.bootID == "" {
		result.Warning = "未取得 boot_id，门禁无法复核"
	}
	evidence, err := g.store.ReadPGEpochEvidence(ctx, promotionKey)
	if err != nil {
		result.Warning = err.Error()
		g.setState(ctx, ha.ModeWritePaused, ha.ProtectionWriteStop,
			"PG 代次证据不可用，关键写入暂停", "")
		return result, err
	}
	if evidence.InRecovery {
		// 备库不分配代次、不接受写入；晋升后由接管流程重新执行 Bootstrap。
		g.setState(ctx, ha.ModeStandby, ha.ProtectionWriteStop,
			"当前节点为 PG 备库，保持待命", "")
		return result, nil
	}
	alloc, err := g.store.EnsureSiteEpoch(ctx, g.cfg.SiteID, evidence)
	if err != nil {
		result.Warning = err.Error()
		g.setState(ctx, ha.ModeWritePaused, ha.ProtectionWriteStop,
			"站点代次分配失败，关键写入暂停", "")
		return result, err
	}
	result.Epoch = alloc.Epoch
	result.AllocatedEpoch = alloc.Allocated

	lease, err := g.store.AcquireProductionLease(ctx, LeaseAcquireInput{
		SiteID: g.cfg.SiteID, BootID: g.bootID, NodeID: g.cfg.NodeID,
		TTL: g.cfg.LeaseTTL,
	})
	if err != nil {
		result.Warning = err.Error()
		mode := ha.ModeStandby
		reason := "未取得生产租约，保持待命"
		if !errors.Is(err, ErrLeaseHeld) {
			mode = ha.ModeWritePaused
			reason = "生产租约取得失败，关键写入暂停"
		}
		g.setState(ctx, mode, ha.ProtectionWriteStop, reason, "")
		result.Mode = mode
		return result, err
	}
	result.LeaseToken = lease.LeaseToken

	// 门禁运行时复核：dispatch 未批准时进入 WRITE_PAUSED，保留已提交结果投递。
	if _, err := g.gates.Check(ha.GateDispatch, alloc.Epoch); err != nil {
		result.Warning = err.Error()
		g.setState(ctx, ha.ModeWritePaused, ha.ProtectionWriteStop,
			"dispatch 门禁未批准："+err.Error(), lease.LeaseToken)
		result.Mode = ha.ModeWritePaused
		return result, err
	}
	result.DispatchGate = true
	if _, err := g.store.SetProductionState(ctx, ProductionStateInput{
		SiteID: g.cfg.SiteID, Mode: ha.ModeActiveSync,
		ProtectionLevel: ha.ProtectionSyncCritical,
		Reason:          "启动接管通过：代次、租约与 dispatch 门禁一致",
		Actor:           "rcs-core", LeaseToken: lease.LeaseToken,
	}); err != nil {
		result.Mode = ha.ModeWritePaused
		result.Warning = err.Error()
		return result, err
	}
	result.Mode = ha.ModeActiveSync
	return result, nil
}

// setState 是启动路径的状态写入（失败仅记录，不阻断进程）。
func (g *HAGuard) setState(ctx context.Context, mode, protection, reason, leaseToken string) {
	if _, err := g.store.SetProductionState(ctx, ProductionStateInput{
		SiteID: g.cfg.SiteID, Mode: mode, ProtectionLevel: protection,
		Reason: reason, Actor: "rcs-core", LeaseToken: leaseToken,
	}); err != nil {
		g.logger.Warn("set production state failed", "mode", mode, "error", err)
	}
}

// RunLeaseRenewal 周期续约生产租约；丢失租约后写入 STANDBY 并退出循环，
// 防止旧主复电后继续写入或发令。
func (g *HAGuard) RunLeaseRenewal(ctx context.Context) {
	if !g.Enabled() || g.bootID == "" {
		return
	}
	interval := normalizeLeaseTTL(g.cfg.LeaseTTL) / 3
	if interval < time.Second {
		interval = time.Second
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
			g.setState(ctx, ha.ModeStandby, ha.ProtectionWriteStop,
				"生产租约已由其他节点持有，退出生产", "")
			return
		}
		if _, err := g.store.RenewProductionLease(ctx, g.cfg.SiteID, g.bootID,
			lease.LeaseToken, g.cfg.LeaseTTL); err != nil {
			g.logger.Warn("production lease renewal failed", "error", err)
			g.setState(ctx, ha.ModeStandby, ha.ProtectionWriteStop,
				"生产租约续约失败，退出生产", "")
			return
		}
	}
}

// DispatchApproved 汇总判断当前是否可启动调度/发令工作者（门禁 + 生产状态）。
func (g *HAGuard) DispatchApproved(ctx context.Context) bool {
	if !g.Enabled() {
		return true
	}
	return g.Authorize(ctx, ha.OpDispatch, "rcs-core") == nil
}
