package integration

// D18 迁移顺序回归：存量库已应用 0018/0019/0021（master）后补 0020 时必须
// 只追加调度侧代次列，不重复执行、不影响降级授权的 0021 与既有数据。
// 新库路径由全量迁移用例覆盖（按文件名 0018 → 0019 → 0020 → 0021）。

import (
	"context"
	"testing"
)

// TestMigrateAdd0020ToExistingDatabase 模拟“已含 0021 的库补 0020”：
// 撤掉 0020 的列与记录后重跑迁移，验证只补 0020、0021 记录仍唯一、授权数据保留。
func TestMigrateAdd0020ToExistingDatabase(t *testing.T) {
	ctx := context.Background()
	testURL := newTestDB(t, testPGURL(t))
	conn := pgxMustConn(t, testURL)
	applyRealMigrations(t, conn)

	// 写入一条降级授权，验证补 0020 不会影响 0021 引入的列与数据。
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.degradation_grants
		 (grant_id, site_id, epoch, timeline_id, scope, reason, approved_by,
		  granted_at, expires_at, state, evidence, protection_level)
		 VALUES ('grant-mig','site-mig',1,1,'{"allowedActions":["dispatch"]}'::jsonb,
		         '迁移回归', ARRAY['ops-lead','site-owner'], now(), now()+interval '10 minutes',
		         'active','{}'::jsonb,'DEGRADED')`); err != nil {
		t.Fatalf("写入降级授权失败: %v", err)
	}

	// 模拟存量库：去掉 0020 的成果（列 + 迁移记录），保留 0021。
	for _, stmt := range []string{
		`DELETE FROM rcs_meta.schema_migrations
		 WHERE domain='core' AND name='0020_site_epoch_scheduling_writes.sql'`,
		`ALTER TABLE rcs_core.vehicles DROP COLUMN site_epoch`,
		`ALTER TABLE rcs_core.resource_reservations DROP COLUMN site_epoch`,
	} {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			t.Fatalf("构造存量库状态失败: %v", err)
		}
	}

	// 重跑迁移：只应补 0020。
	applyRealMigrations(t, conn)

	var applied int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_meta.schema_migrations
		 WHERE domain='core' AND name='0020_site_epoch_scheduling_writes.sql'`).Scan(&applied); err != nil {
		t.Fatalf("查询 0020 迁移记录失败: %v", err)
	}
	if applied != 1 {
		t.Fatalf("0020 应恰好应用一次，实际记录 %d 条", applied)
	}
	var grants int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_meta.schema_migrations
		 WHERE domain='core' AND name='0021_degraded_grant_protection_level.sql'`).Scan(&grants); err != nil {
		t.Fatalf("查询 0021 迁移记录失败: %v", err)
	}
	if grants != 1 {
		t.Fatalf("0021 记录应保持 1 条，实际 %d 条", grants)
	}
	// 0020 的列已补回。
	var cols int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema='rcs_core' AND column_name='site_epoch'
		   AND table_name IN ('vehicles','resource_reservations')`).Scan(&cols); err != nil {
		t.Fatalf("查询列失败: %v", err)
	}
	if cols != 2 {
		t.Fatalf("0020 应补回 vehicles/resource_reservations 两列，实际 %d", cols)
	}
	// 0021 的列与数据未受影响。
	var level string
	if err := conn.QueryRow(ctx,
		`SELECT protection_level FROM rcs_core.degradation_grants WHERE grant_id='grant-mig'`).
		Scan(&level); err != nil {
		t.Fatalf("读取存量授权失败: %v", err)
	}
	if level != "DEGRADED" {
		t.Fatalf("存量授权保护档=%q，期望 DEGRADED", level)
	}
}
