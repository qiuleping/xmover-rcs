// D03-1 数据库适配层集成测试：真 PostgreSQL 验证适配器接入业务入口的行为与
// 原有实现一致（回归样本对照），以及错误类别按可移植语义转换。
package integration

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/store"
	"rcs.local/runtime/internal/store/postgres"
)

// TestDBAdapterCoreRegression 验证适配器接入核心业务入口的行为与既有实现一致：
// 受理/幂等/异参冲突/Outbox 领取顺序（D03-1 回归样本，对照 D05/D06 语义）。
func TestDBAdapterCoreRegression(t *testing.T) {
	ctx := context.Background()
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))

	// 经适配层配置驱动创建核心存储（RCS_DB_DRIVER/RCS_DB_DSN 路径）。
	adapter, err := postgres.Open(ctx, testURL)
	if err != nil {
		t.Fatalf("适配器打开失败: %v", err)
	}
	defer adapter.Close()
	st := core.NewStoreWithDB(adapter)
	defer st.Close()

	svc := core.NewService(st, "site-a")
	// 受理任务：幂等 + 同键异参拒绝。
	rep1, err := svc.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R1"),
		Task:    taskSpec("T-ADP-1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil || rep1.GetDisposition() != rcsv1.SubmissionDisposition_SUBMISSION_CREATED {
		t.Fatalf("受理失败: %v %v", err, rep1)
	}
	rep2, err := svc.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R2"),
		Task:    taskSpec("T-ADP-1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	})
	if err != nil || rep2.GetDisposition() != rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED {
		t.Fatalf("同参重试应 REPLAYED: %v %v", err, rep2)
	}
	if _, err := svc.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R3"),
		Task:    taskSpec("T-ADP-1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_UNLOAD, "D-01")),
	}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("同键异参应 ALREADY_EXISTS，实际 %v", err)
	}

	// Outbox 领取：受理事件可按序领取（D06 语义，经适配层事务）。
	claimed, err := svc.ClaimEvents(ctx, &rcsv1.ClaimEventsRequest{
		Context: ctxSite("site-a", "R4"), WorkerId: "w", DestinationId: "site-a", Limit: 10,
	})
	if err != nil || len(claimed.GetEvents()) == 0 {
		t.Fatalf("Outbox 领取失败: %v %+v", err, claimed)
	}
	if claimed.GetEvents()[0].GetEvent().GetExternalTaskId() != "T-ADP-1" {
		t.Errorf("领取事件外部任务键不符: %+v", claimed.GetEvents()[0])
	}
}

// TestDBAdapterErrorClass 验证真实 PostgreSQL 错误转换为适配层类别。
func TestDBAdapterErrorClass(t *testing.T) {
	ctx := context.Background()
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	adapter, err := postgres.Open(ctx, testURL)
	if err != nil {
		t.Fatalf("适配器打开失败: %v", err)
	}
	defer adapter.Close()

	// 唯一冲突（业务键重复插入）。
	_, err = adapter.Exec(ctx,
		`INSERT INTO rcs_core.external_tasks (site_id, source_id, external_task_id, status)
		 VALUES ('site-a','wms-01','E-1','accepted')`)
	if err != nil {
		t.Fatalf("首次插入失败: %v", err)
	}
	_, err = adapter.Exec(ctx,
		`INSERT INTO rcs_core.external_tasks (site_id, source_id, external_task_id, status)
		 VALUES ('site-a','wms-01','E-1','accepted')`)
	if store.Classify(err) != store.ErrClassUnique {
		t.Errorf("重复键应 ErrClassUnique，实际 %v（%v）", store.Classify(err), err)
	}

	// 未找到（查询缺失行）。
	var id string
	err = adapter.QueryRow(ctx,
		`SELECT external_task_id FROM rcs_core.external_tasks WHERE external_task_id='E-missing'`).Scan(&id)
	if store.Classify(err) != store.ErrClassNotFound {
		t.Errorf("缺失行应 ErrClassNotFound，实际 %v（%v）", store.Classify(err), err)
	}
}
