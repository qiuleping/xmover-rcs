package integration

// D18 代次分配连接池回归：EnsureSiteEpoch 在持有 advisory lock 的事务内不得再
// 向连接池申请第二条连接读当前代次。连接池仅 4 条时 8 路并发分配必须全部完成、
// 且代次唯一；同一时间线的并发幂等命中同样不得自锁。
//
// 判据不按固定墙钟数字：自锁的失败签名是「调用一直阻塞到上下文取消」，因此以
// 每轮独立存活上限内是否出现 deadline 错误为主判据，再用与同环境串行基线的
// 比值兜底，避免慢机型把正常排队误杀（见 epochAlloc* 常量说明）。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
)

// 连接池并发判据参数（依据见 TestEnsureSiteEpochNoPoolSelfLock 注释）：
//   - epochAllocRoundTimeout 是单轮存活上限。自锁时 8 路调用只会阻塞到上下文
//     取消：用修复前的两步取连接模式复现，501ms 上下文下 8/8 路返回 deadline
//     错误、耗时 501ms；正常排队在本机 38 次采样（30 次进程内热跑 + 8 次新进程
//     冷跑）冷轮中位 15.1ms、P95 17.0ms、最大 18.4ms，幂等轮中位 6.5ms、P95
//     7.3ms、最大 9.6ms，CI 慢机最慢观测 165.8ms。2s 对慢机最慢样本仍有 12 倍
//     余量，同时把自锁的暴露时间从原来的 5s 缩短到 2s。
//   - 并发耗时预算 = max(同环境串行基线 × 4, 1s)。站点级 advisory lock 会把 8 路
//     分配串行化，正常并发不应明显慢于「8 路顺序分配」的总耗时（实测比值中位
//     0.79、最大 0.92），4 倍系数留出 4 倍以上余量；1s 下限覆盖与机器快慢无关的
//     调度抖动——CI 慢机最慢一次 165.8ms，1s 仍有 6 倍余量。预算只抓「能完成但
//     严重排队」，自锁由上面的存活上限抓，两者分工明确。
const (
	epochPoolMaxConns      = 4
	epochAllocRoundTimeout = 2 * time.Second
	epochAllocBudgetFactor = 4
	epochAllocBudgetFloor  = time.Second
)

// epochAllocBudget 返回同环境并发耗时预算：串行基线与固定下限取大者。
func epochAllocBudget(serialBaseline time.Duration) time.Duration {
	if budget := epochAllocBudgetFactor * serialBaseline; budget > epochAllocBudgetFloor {
		return budget
	}
	return epochAllocBudgetFloor
}

// measureSerialEpochBaseline 在同池同库上顺序执行 n 路分配，返回总耗时。
// 它代表「完全串行时」的固有成本，用作与机器速度无关的参照基线。
func measureSerialEpochBaseline(store *core.Store, ctx context.Context, site string,
	n int) (time.Duration, error) {
	start := time.Now()
	for i := 0; i < n; i++ {
		if _, err := store.EnsureSiteEpoch(ctx, site, core.EpochEvidence{
			SystemIdentifier: "sys-epoch-pool", TimelineID: uint64(i + 1),
		}); err != nil {
			return time.Since(start), err
		}
	}
	return time.Since(start), nil
}

// epochRoundDeadlineError 判断错误是否属于「等到存活上限仍未返回」的自锁签名：
// 自锁时调用只能阻塞到上下文取消，驱动可能原样返回 ctx 错误，也可能包装成
// 「timeout: context deadline exceeded」，两种都算命中。
func epochRoundDeadlineError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(strings.ToLower(err.Error()), "deadline exceeded")
}

// assertEpochRoundAlive 断言一轮并发分配未发生连接池自锁、且在环境预算内完成。
// 自锁的失败签名是调用阻塞到上下文取消（deadline 错误），与耗时长短无关；
// 因此先按错误判定自锁，再用同环境预算兜底严重排队。
func assertEpochRoundAlive(t *testing.T, round string, results []epochAllocResult,
	elapsed, budget, serialBaseline time.Duration) {
	t.Helper()
	for i, r := range results {
		if r.err == nil {
			continue
		}
		if epochRoundDeadlineError(r.err) {
			t.Fatalf("%s第 %d 路在 %v 内未返回（%v）：疑似连接池自锁"+
				"（事务持连接后再次向池申请连接）", round, i, epochAllocRoundTimeout, r.err)
		}
		t.Fatalf("%s第 %d 路失败: %v", round, i, r.err)
	}
	if elapsed > budget {
		t.Fatalf("%s耗时 %v 超过同环境预算 %v（串行基线 %v × %d 与下限 %v 取大者）："+
			"疑似严重排队", round, elapsed, budget, serialBaseline,
			epochAllocBudgetFactor, epochAllocBudgetFloor)
	}
}

// epochAllocResult 是单路分配结果。
type epochAllocResult struct {
	alloc core.EpochAllocation
	err   error
}

// runEpochAlloc 并发执行 n 路分配（每路独立 goroutine），返回耗时。
func runEpochAlloc(store *core.Store, ctx context.Context, site string, n int,
	timelineOf func(i int) uint64) ([]epochAllocResult, time.Duration) {
	results := make([]epochAllocResult, n)
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i].alloc, results[i].err = store.EnsureSiteEpoch(ctx, site, core.EpochEvidence{
				SystemIdentifier: "sys-epoch-pool", TimelineID: timelineOf(i),
			})
		}(i)
	}
	wg.Wait()
	return results, time.Since(start)
}

// TestEnsureSiteEpochNoPoolSelfLock 连接池 4 条、8 路并发分配：
// 不同时间线代次唯一；相同时间线幂等命中返回当前代次；两轮均须在存活上限内
// 全部完成，且耗时不超过同环境串行基线的预算倍数（判定依据见 epochAlloc* 常量）。
func TestEnsureSiteEpochNoPoolSelfLock(t *testing.T) {
	ctx := context.Background()
	const site, n = "site-epoch-pool", 8
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	poolURL := testURL
	if strings.Contains(poolURL, "?") {
		poolURL += fmt.Sprintf("&pool_max_conns=%d", epochPoolMaxConns)
	} else {
		poolURL += fmt.Sprintf("?pool_max_conns=%d", epochPoolMaxConns)
	}
	store, err := core.NewStore(context.Background(), poolURL)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)

	// 同环境串行基线：与并发轮共用同一连接池与库，8 路顺序分配的总耗时不随
	// 机器快慢缩放，用作并发耗时的参照分母。
	baselineCtx, baselineCancel := context.WithTimeout(ctx, epochAllocRoundTimeout)
	serialBaseline, err := measureSerialEpochBaseline(store, baselineCtx,
		"site-epoch-pool-baseline", n)
	baselineCancel()
	if err != nil {
		t.Fatalf("串行基线分配失败: %v", err)
	}
	budget := epochAllocBudget(serialBaseline)

	// 第一轮：8 个不同时间线并发分配，代次必须唯一（1..8）。
	firstCtx, firstCancel := context.WithTimeout(ctx, epochAllocRoundTimeout)
	first, elapsed1 := runEpochAlloc(store, firstCtx, site, n, func(i int) uint64 { return uint64(i + 1) })
	firstCancel()
	assertEpochRoundAlive(t, "8 路并发分配", first, elapsed1, budget, serialBaseline)
	seen := make(map[uint64]bool, n)
	var maxEpoch uint64
	for i, r := range first {
		if !r.alloc.Allocated {
			t.Fatalf("第 %d 路应为新分配: %+v", i, r.alloc)
		}
		if seen[r.alloc.Epoch] {
			t.Fatalf("代次 %d 重复分配", r.alloc.Epoch)
		}
		seen[r.alloc.Epoch] = true
		if r.alloc.Epoch > maxEpoch {
			maxEpoch = r.alloc.Epoch
		}
	}
	if len(seen) != n {
		t.Fatalf("应有 %d 个唯一代次，实际 %d", n, len(seen))
	}
	var rows int
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.site_epoch WHERE site_id=$1`, site).Scan(&rows); err != nil {
		t.Fatalf("统计代次行失败: %v", err)
	}
	if rows != n {
		t.Fatalf("新时间线应各写一行，实际 %d 行", rows)
	}

	// 第二轮：同一时间线（timeline=1）8 路并发幂等命中——原实现在此分支用连接池
	// 读当前代次，池满时自锁；修复后应复用同一事务并返回当前代次（最大值）。
	secondCtx, secondCancel := context.WithTimeout(ctx, epochAllocRoundTimeout)
	second, elapsed2 := runEpochAlloc(store, secondCtx, site, n, func(int) uint64 { return 1 })
	secondCancel()
	assertEpochRoundAlive(t, "8 路并发幂等命中", second, elapsed2, budget, serialBaseline)
	for _, r := range second {
		if r.alloc.Allocated {
			t.Fatalf("同时间线不应重复分配: %+v", r.alloc)
		}
		if r.alloc.Epoch != maxEpoch {
			t.Fatalf("幂等命中应返回当前代次 %d，实际 %d", maxEpoch, r.alloc.Epoch)
		}
	}
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.site_epoch WHERE site_id=$1`, site).Scan(&rows); err != nil {
		t.Fatalf("复统计代次行失败: %v", err)
	}
	if rows != n {
		t.Fatalf("幂等命中不得新增行，实际 %d 行", rows)
	}
	t.Logf("D18 代次分配回归：首轮 %v、幂等轮 %v，串行基线 %v、预算 %v，"+
		"pool_max_conns=%d，%d 行唯一代次",
		elapsed1, elapsed2, serialBaseline, budget, epochPoolMaxConns, rows)
}
