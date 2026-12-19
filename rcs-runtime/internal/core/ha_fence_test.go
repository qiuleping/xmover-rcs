package core

// D18 加固纯逻辑单测（不需要数据库）：门禁运行时的权威代次读取与提交意图注入。

import (
	"log/slog"
	"testing"
	"time"

	"rcs.local/runtime/internal/ha"
)

// newFenceGuard 构造启用/停用 HA 的门禁运行时（不连接数据库，仅验证代次缓存）。
func newFenceGuard(enabled bool) *HAGuard {
	return NewHAGuard(nil, HAConfig{
		Enabled: enabled, Mode: "active", SiteID: "site-fence", BootID: "boot-fence",
	}, slog.New(slog.NewTextHandler(discardWriter{}, nil)))
}

// TestHAGuardCurrentEpoch D18-HARDEN-01：未启用 HA 或尚未确认代次时不可栅栏；
// Bootstrap 记录代次后可读（本次用 setEpoch 模拟启动分配结果）。
func TestHAGuardCurrentEpoch(t *testing.T) {
	if _, ok := (*HAGuard)(nil).CurrentEpoch(); ok {
		t.Fatal("nil 门禁运行时不应报告代次")
	}
	disabled := newFenceGuard(false)
	if _, ok := disabled.CurrentEpoch(); ok {
		t.Fatal("未启用 HA 不应报告代次（兼容部署不做栅栏）")
	}
	guard := newFenceGuard(true)
	if _, ok := guard.CurrentEpoch(); ok {
		t.Fatal("启用 HA 但尚未分配代次时不应报告代次")
	}
	guard.setEpoch(3)
	epoch, ok := guard.CurrentEpoch()
	if !ok || epoch != 3 {
		t.Fatalf("确认代次后应返回 3，实际 %d ok=%v", epoch, ok)
	}
	guard.setEpoch(0)
	if epoch, _ := guard.CurrentEpoch(); epoch != 3 {
		t.Fatalf("零值不得覆盖已确认代次，实际 %d", epoch)
	}
	// R2：代次只增不减，回退值一律忽略。
	guard.setEpoch(2)
	if epoch, _ := guard.CurrentEpoch(); epoch != 3 {
		t.Fatalf("回退代次不得覆盖已确认代次，实际 %d", epoch)
	}
	guard.setEpoch(5)
	if epoch, _ := guard.CurrentEpoch(); epoch != 5 {
		t.Fatalf("更大代次应更新，实际 %d", epoch)
	}
}

// TestAuthoritativeEpochInjection D18-HARDEN-02：协调器注入 guard 代次；
// HA 关闭或代次未确认时保持调用方原值（由事务内栅栏按 fail-closed 处理）。
func TestAuthoritativeEpochInjection(t *testing.T) {
	// HA 关闭：保持原值（含 nil）。
	disabledStore := &Store{ha: newFenceGuard(false)}
	if got := disabledStore.authoritativeEpoch(nil); got != nil {
		t.Fatalf("HA 关闭时 nil 应保持 nil，实际 %d", *got)
	}
	// HA 启用但未确认代次：保持原值（nil 交由栅栏 fail-closed）。
	unknownStore := &Store{ha: newFenceGuard(true)}
	if got := unknownStore.authoritativeEpoch(nil); got != nil {
		t.Fatalf("代次未确认时应保持 nil，实际 %d", *got)
	}
	// HA 启用且已确认：注入 guard 代次。
	guard := newFenceGuard(true)
	guard.setEpoch(7)
	store := &Store{ha: guard}
	got := store.authoritativeEpoch(nil)
	if got == nil || *got != 7 {
		t.Fatalf("应注入 guard 代次 7，实际 %v", got)
	}
	// 已携带旧代次时以 guard 为准（防止调用方用旧候选绕过栅栏）。
	stale := uint64(6)
	got = store.authoritativeEpoch(&stale)
	if got == nil || *got != 7 || stale != 6 {
		t.Fatalf("注入应返回 guard 代次且不修改调用方值，实际 %v stale=%d", got, stale)
	}
}

// TestFenceDenialDedup R6-③：同 (site, op, code) 在去重窗口内只落一条台账，
// 超窗或换原因码后重新放行。
func TestFenceDenialDedup(t *testing.T) {
	base := time.Unix(0, 0)
	oldNow := fenceDenialSeen.now
	fenceDenialSeen.now = func() time.Time { return base }
	defer func() { fenceDenialSeen.now = oldNow }()

	const site, op, code = "site-dedup-r6", "dispatch.commit", "STALE_EPOCH"
	if ok, _ := fenceDenialAllowed(site, op, code); !ok {
		t.Fatal("窗口内首次拒绝应落库")
	}
	if ok, _ := fenceDenialAllowed(site, op, code); ok {
		t.Fatal("窗口内同键重复拒绝应被去重")
	}
	if ok, _ := fenceDenialAllowed(site, op, "EPOCH_STATE_UNAVAILABLE"); !ok {
		t.Fatal("不同原因码应独立落库")
	}
	base = base.Add(fenceDenialDedupWindow + time.Second)
	if ok, _ := fenceDenialAllowed(site, op, code); !ok {
		t.Fatal("超过去重窗口应重新落库")
	}
}

// TestFenceGateForDispatchStillDelegates 确保删除 DispatchApproved 后，调度门禁
// 仍由 tick 内的 Authorize(OpDispatch) 承担（此处只校验映射仍存在）。
func TestFenceGateForDispatchStillDelegates(t *testing.T) {
	if got := gateForOp(ha.OpDispatch); got != ha.GateDispatch {
		t.Fatalf("发令操作应映射 dispatch 门禁，实际 %q", got)
	}
}
