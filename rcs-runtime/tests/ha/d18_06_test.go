package hatest

// D18-06（A10）同一 timeline 重复分配代次：分配幂等，不产生第二个代次。
// 判定证据：site_epoch 行数与 (site_id, timeline_id) 唯一约束；普通重启不推进，
// 新 timeline 在最大代次上 +1（20 §3.1、§3.2）。

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"rcs.local/runtime/internal/core"
)

// TestD18_06EpochIdempotentAllocation 验证并发与重启下同 timeline 只产生一个代次。
func TestD18_06EpochIdempotentAllocation(t *testing.T) {
	h := newHarness(t, "site-d18-06", "boot-a")
	ctx := context.Background()
	ev := core.EpochEvidence{SystemIdentifier: "sys-d18", TimelineID: 1}

	// 注入动作：同一 timeline 并发 8 次分配（模拟接管脚本与核心启动兜底同时调用）。
	const workers = 8
	type result struct {
		alloc core.EpochAllocation
		err   error
	}
	ch := make(chan result, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			alloc, err := h.store.EnsureSiteEpoch(ctx, h.siteID, ev)
			ch <- result{alloc: alloc, err: err}
		}()
	}
	wg.Wait()
	close(ch)
	for r := range ch {
		if r.err != nil {
			t.Fatalf("并发分配失败: %v", r.err)
		}
		if r.alloc.Epoch != 1 {
			t.Fatalf("同 timeline 并发分配应恒为代次 1，实际 %+v", r.alloc)
		}
	}

	// 期望行为：同站点同 timeline 至多一行代次记录。
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.site_epoch WHERE site_id=$1 AND timeline_id=1`,
		h.siteID); n != 1 {
		t.Fatalf("同 timeline 应只有 1 行 site_epoch，实际 %d", n)
	}
	if n := h.scalarInt(t,
		`SELECT count(DISTINCT epoch) FROM rcs_core.site_epoch WHERE site_id=$1`, h.siteID); n != 1 {
		t.Fatalf("同 timeline 应只有 1 个代次，实际 %d", n)
	}
	// 唯一约束（site_id, timeline_id）必须真实生效：手工插入第二行被拒。
	_, err := h.conn.Exec(ctx,
		`INSERT INTO rcs_core.site_epoch (site_id, epoch, timeline_id, promoted_by, reason)
		 VALUES ($1, 99, 1, 'test', 'duplicate')`, h.siteID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("重复 timeline 插入应触发唯一约束 23505，实际 %v", err)
	}

	// 普通重启（同 timeline 再次分配）：幂等返回原代次且不标记新分配。
	replay, err := h.store.EnsureSiteEpoch(ctx, h.siteID, ev)
	if err != nil {
		t.Fatalf("重启后分配失败: %v", err)
	}
	if replay.Epoch != 1 || replay.Allocated {
		t.Fatalf("普通重启应幂等返回 1 且不推进，实际 %+v", replay)
	}

	// 新 timeline（晋升/灾难恢复）：在最大代次上 +1。
	changed, err := h.store.EnsureSiteEpoch(ctx, h.siteID,
		core.EpochEvidence{SystemIdentifier: "sys-d18", TimelineID: 2})
	if err != nil {
		t.Fatalf("新 timeline 分配失败: %v", err)
	}
	if changed.Epoch != 2 || !changed.Allocated {
		t.Fatalf("新 timeline 应推进到 2，实际 %+v", changed)
	}
	again, err := h.store.EnsureSiteEpoch(ctx, h.siteID,
		core.EpochEvidence{SystemIdentifier: "sys-d18", TimelineID: 2})
	if err != nil || again.Epoch != 2 || again.Allocated {
		t.Fatalf("同 timeline 重试不应再推进，实际 %+v err=%v", again, err)
	}
	// 当前代次视图与行数：两条 timeline 各一行，无重复代次。
	if cur, has, err := h.store.CurrentSiteEpoch(ctx, h.siteID); err != nil || !has || cur != 2 {
		t.Fatalf("当前代次应为 2，实际 %d has=%v err=%v", cur, has, err)
	}
	if n := h.scalarInt(t,
		`SELECT count(*) FROM rcs_core.site_epoch WHERE site_id=$1`, h.siteID); n != 2 {
		t.Fatalf("两条 timeline 应各一行代次记录，实际 %d", n)
	}
}
