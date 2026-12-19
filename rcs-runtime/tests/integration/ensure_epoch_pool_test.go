package integration

// D18 代次分配连接池回归：EnsureSiteEpoch 在持有 advisory lock 的事务内不得再
// 向连接池申请第二条连接读当前代次。连接池仅 4 条时 8 路并发分配必须快速返回，
// 且代次唯一；同一时间线的并发幂等命中同样不得自锁。

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
)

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
// 不同时间线代次唯一；相同时间线幂等命中返回当前代次；两轮均应 100ms 内返回。
func TestEnsureSiteEpochNoPoolSelfLock(t *testing.T) {
	ctx := context.Background()
	const site, n = "site-epoch-pool", 8
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	poolURL := testURL
	if strings.Contains(poolURL, "?") {
		poolURL += "&pool_max_conns=4"
	} else {
		poolURL += "?pool_max_conns=4"
	}
	store, err := core.NewStore(context.Background(), poolURL)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(store.Close)

	submitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	// 第一轮：8 个不同时间线并发分配，代次必须唯一（1..8）。
	first, elapsed1 := runEpochAlloc(store, submitCtx, site, n, func(i int) uint64 { return uint64(i + 1) })
	if elapsed1 > 100*time.Millisecond {
		t.Fatalf("8 路并发分配耗时 %v，超过 100ms（疑似连接池自锁）", elapsed1)
	}
	seen := make(map[uint64]bool, n)
	var maxEpoch uint64
	for i, r := range first {
		if r.err != nil {
			t.Fatalf("第 %d 路分配失败: %v", i, r.err)
		}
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
	second, elapsed2 := runEpochAlloc(store, submitCtx, site, n, func(int) uint64 { return 1 })
	if elapsed2 > 100*time.Millisecond {
		t.Fatalf("8 路并发幂等命中耗时 %v，超过 100ms（疑似连接池自锁）", elapsed2)
	}
	for i, r := range second {
		if r.err != nil {
			t.Fatalf("幂等命中第 %d 路失败: %v", i, r.err)
		}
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
	t.Logf("D18 代次分配回归：首轮 %v、幂等轮 %v，pool_max_conns=4，%d 行唯一代次",
		elapsed1, elapsed2, rows)
}
