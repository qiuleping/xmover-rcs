package integration

// Q06 激活制品查验/首发竞争/签名授权 与 Q07 并发首次受理集成测试（真 PG）：
// - Q07：并发同键受理（同参重放/异参冲突）只落一份任务/批次与初始事件；
// - Q06：激活前制品内容查验（缺失/内容不符拒绝）、空站点首次并行激活经站点锁
//   串行化无覆盖、制品读取授权签名绑定（错误主体/过期/伪签名拒绝）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/maps"
)

// ---------- Q07：并发首次受理 ----------

// runConcurrent 并发执行两个调用并返回各自结果与错误。
func runConcurrent(f1, f2 func() (*rcsv1.SubmitTaskReply, error)) (*rcsv1.SubmitTaskReply, error,
	*rcsv1.SubmitTaskReply, error) {
	var wg sync.WaitGroup
	type result struct {
		val *rcsv1.SubmitTaskReply
		err error
	}
	ch := make(chan result, 2)
	for _, fn := range []func() (*rcsv1.SubmitTaskReply, error){f1, f2} {
		wg.Add(1)
		go func(f func() (*rcsv1.SubmitTaskReply, error)) {
			defer wg.Done()
			v, e := f()
			ch <- result{v, e}
		}(fn)
	}
	wg.Wait()
	close(ch)
	var out []result
	for r := range ch {
		out = append(out, r)
	}
	return out[0].val, out[0].err, out[1].val, out[1].err
}

// TestQ07ConcurrentFirstSubmitSameParams 并发同键同参首次受理：一份任务、一份
// 初始 Outbox 事件、一份受理审计；结果恰为 CREATED + REPLAYED（顺序无关）。
func TestQ07ConcurrentFirstSubmitSameParams(t *testing.T) {
	store, _, testURL := startScheduler(t, "site-a")
	ctx := context.Background()
	task := taskSpec("EXT-CONC-1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
		actionSpec(rcsv1.TaskAction_LOAD, "P-01"))

	r1, e1, r2, e2 := runConcurrent(
		func() (*rcsv1.SubmitTaskReply, error) {
			return store.SubmitTask(ctx, "site-a", "wms-1", "R-C1", task)
		},
		func() (*rcsv1.SubmitTaskReply, error) {
			return store.SubmitTask(ctx, "site-a", "wms-1", "R-C1", task)
		})
	if e1 != nil || e2 != nil {
		t.Fatalf("并发受理应成功: %v / %v", e1, e2)
	}
	got := map[rcsv1.SubmissionDisposition]bool{
		r1.GetDisposition(): true, r2.GetDisposition(): true,
	}
	if !got[rcsv1.SubmissionDisposition_SUBMISSION_CREATED] ||
		!got[rcsv1.SubmissionDisposition_SUBMISSION_REPLAYED] {
		t.Fatalf("并发同参受理结果 %s/%s，期望 CREATED+REPLAYED",
			r1.GetDisposition(), r2.GetDisposition())
	}
	// 断言只有一份任务、初始事件与受理审计。
	var tasks int
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.tasks WHERE site_id='site-a'`).Scan(&tasks); err != nil {
		t.Fatalf("查询任务失败: %v", err)
	}
	if tasks != 1 {
		t.Errorf("并发同键同参受理任务数 %d，期望 1", tasks)
	}
	var events int
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.outbox WHERE site_id='site-a' AND task_id=$1`,
		r1.GetTask().GetTaskId()).Scan(&events); err != nil {
		t.Fatalf("查询事件失败: %v", err)
	}
	if events != 1 {
		t.Errorf("并发同键同参初始事件数 %d，期望 1", events)
	}
	var audits int
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='task.submit' AND object_key='EXT-CONC-1'`).Scan(&audits); err != nil {
		t.Fatalf("查询审计失败: %v", err)
	}
	if audits != 1 {
		t.Errorf("并发同键同参受理审计数 %d，期望 1", audits)
	}
}

// TestQ07ConcurrentFirstSubmitConflictParams 并发同键异参首次受理：一份任务，
// 结果恰为 CREATED + IDEMPOTENCY_CONFLICT（不再暴露裸数据库错误）。
func TestQ07ConcurrentFirstSubmitConflictParams(t *testing.T) {
	store, _, testURL := startScheduler(t, "site-a")
	ctx := context.Background()

	r1, e1, _, e2 := runConcurrent(
		func() (*rcsv1.SubmitTaskReply, error) {
			return store.SubmitTask(ctx, "site-a", "wms-1", "R-C2",
				taskSpec("EXT-CONC-2", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
					actionSpec(rcsv1.TaskAction_LOAD, "P-01")))
		},
		func() (*rcsv1.SubmitTaskReply, error) {
			return store.SubmitTask(ctx, "site-a", "wms-1", "R-C2",
				taskSpec("EXT-CONC-2", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
					actionSpec(rcsv1.TaskAction_LOAD, "P-02")))
		})
	if e1 != nil {
		t.Fatalf("首次受理应成功: %v", e1)
	}
	if r1.GetDisposition() != rcsv1.SubmissionDisposition_SUBMISSION_CREATED {
		t.Fatalf("首次受理 disposition=%s，期望 CREATED", r1.GetDisposition())
	}
	if e2 == nil || status.Code(e2) != codes.AlreadyExists ||
		!strings.Contains(e2.Error(), "IDEMPOTENCY_CONFLICT") {
		t.Fatalf("异参并发受理应返回幂等冲突，实际 %v", e2)
	}
	var tasks int
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.tasks WHERE site_id='site-a'`).Scan(&tasks); err != nil {
		t.Fatalf("查询任务失败: %v", err)
	}
	if tasks != 1 {
		t.Errorf("并发同键异参受理任务数 %d，期望 1", tasks)
	}
}

// TestQ07ConcurrentFirstBatch 并发同批次键首次受理：一份批次、组内任务各一份。
func TestQ07ConcurrentFirstBatch(t *testing.T) {
	store, _, testURL := startScheduler(t, "site-a")
	ctx := context.Background()
	batch := []*rcsv1.TaskSpec{
		taskSpec("B1-T1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
		taskSpec("B1-T2", rcsv1.TaskPriorityClass_TASK_PRIORITY_LOW, actionSpec(rcsv1.TaskAction_UNLOAD, "P-01")),
	}
	r1, e1, _, e2 := runConcurrent(
		func() (*rcsv1.SubmitTaskReply, error) {
			_, err := store.SubmitBatch(ctx, "site-a", "wms-1", "EXT-BATCH-C1", "R-C3", batch)
			return &rcsv1.SubmitTaskReply{}, err
		},
		func() (*rcsv1.SubmitTaskReply, error) {
			_, err := store.SubmitBatch(ctx, "site-a", "wms-1", "EXT-BATCH-C1", "R-C3", batch)
			return &rcsv1.SubmitTaskReply{}, err
		})
	_ = r1
	if e1 != nil {
		t.Fatalf("批次首次受理应成功: %v", e1)
	}
	// 两个并发批次受理：一个创建，另一个重放或幂等冲突（不允许裸错误与重复落库）。
	if e2 == nil {
		// 重放分支（第二个事务读到已提交批次）：无错误返回。
	} else if status.Code(e2) != codes.AlreadyExists {
		t.Fatalf("并发同批次受理应重放或幂等冲突，实际 %v", e2)
	}
	var batches int
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.batches WHERE site_id='site-a'`).Scan(&batches); err != nil {
		t.Fatalf("查询批次失败: %v", err)
	}
	if batches != 1 {
		t.Errorf("并发同批次受理批次数 %d，期望 1", batches)
	}
	var tasks int
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.tasks
		 WHERE site_id='site-a' AND external_task_id IN ('B1-T1','B1-T2')`).Scan(&tasks); err != nil {
		t.Fatalf("查询任务失败: %v", err)
	}
	if tasks != 2 {
		t.Errorf("并发同批次受理任务数 %d，期望 2", tasks)
	}
}

// ---------- Q06：激活制品查验、首发竞争与签名授权 ----------

// seedDraftWithDoc 建草稿并放入一个文档（修订 1 → 2），供 FreezeRelease 使用。
func seedDraftWithDoc(t *testing.T, store *maps.Store, ctx context.Context, draftID string) {
	t.Helper()
	if _, err := store.CreateDraft(ctx, draftID, ""); err != nil {
		t.Fatalf("创建草稿失败: %v", err)
	}
	if _, err := store.UpdateDraftDocument(ctx, draftID, 1, maps.DraftChange{
		Put: &maps.DraftDocument{DocumentId: "map-1", Content: []byte(`{"mapId":"map-1"}`)},
	}); err != nil {
		t.Fatalf("写入文档失败: %v", err)
	}
}

// TestQ06VerifyArtifactsRejectsMissingAndMismatch 激活前制品内容查验：缺失制品
// 与内容不符（摘要字段合法但实际内容变化）均拒绝。
func TestQ06VerifyArtifactsRejectsMissingAndMismatch(t *testing.T) {
	ctx := context.Background()
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	store, err := maps.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建地图存储失败: %v", err)
	}
	t.Cleanup(store.Close)

	seedDraftWithDoc(t, store, ctx, "draft-1")
	frozen, err := store.FreezeRelease(ctx, "draft-1", 2, "op-1", "operator", "")
	if err != nil {
		t.Fatalf("冻结发布失败: %v", err)
	}
	if err := store.VerifyReleaseArtifacts(ctx, frozen.ReleaseId, frozen.ManifestRef); err != nil {
		t.Fatalf("正常制品查验应通过: %v", err)
	}
	// 缺失制品：删除清单制品行。
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`DELETE FROM rcs_map.release_artifacts
		 WHERE release_id=$1 AND artifact_id='manifest'`, frozen.ReleaseId); err != nil {
		t.Fatalf("删除制品失败: %v", err)
	}
	if err := store.VerifyReleaseArtifacts(ctx, frozen.ReleaseId, frozen.ManifestRef); err == nil ||
		!strings.Contains(err.Error(), "ARTIFACT_NOT_FOUND") {
		t.Fatalf("缺失制品应拒绝（ARTIFACT_NOT_FOUND），实际 %v", err)
	}

	// 内容与清单不符：保持长度但替换内容（摘要字段合法、长度相同、实际内容变化）。
	seedDraftWithDoc(t, store, ctx, "draft-2")
	frozen2, err := store.FreezeRelease(ctx, "draft-2", 2, "op-2", "operator", "")
	if err != nil {
		t.Fatalf("冻结发布失败: %v", err)
	}
	_, _, original, err := store.GetArtifact(ctx, frozen2.ReleaseId, "manifest")
	if err != nil {
		t.Fatalf("读取制品失败: %v", err)
	}
	tampered := append([]byte{}, original...)
	for i := range tampered {
		if i%7 == 0 {
			if tampered[i] == 'a' {
				tampered[i] = 'b'
			} else {
				tampered[i] = 'a'
			}
		}
	}
	sum := sha256.Sum256(tampered)
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`UPDATE rcs_map.release_artifacts SET content=$2, sha256=$3
		 WHERE release_id=$1 AND artifact_id='manifest'`,
		frozen2.ReleaseId, tampered, hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("篡改制品失败: %v", err)
	}
	if err := store.VerifyReleaseArtifacts(ctx, frozen2.ReleaseId, frozen2.ManifestRef); err == nil ||
		!strings.Contains(err.Error(), "ARTIFACT_DIGEST_MISMATCH") {
		t.Fatalf("内容不符应拒绝（ARTIFACT_DIGEST_MISMATCH），实际 %v", err)
	}
}

// TestQ06FirstActivationConcurrent 空站点首次并行激活：站点级锁串行化切换，
// 最终生效指针唯一且无覆盖丢失、无 pending 残留。
func TestQ06FirstActivationConcurrent(t *testing.T) {
	ctx := context.Background()
	_, _, coreRel, testURL := startCoreRelease(t, "site-a")

	// 制品先播种：D09-1 起激活会核验制品并物化执行域。
	conn := pgxMustConn(t, testURL)
	manifests := map[string]*rcsv1.ArtifactRef{
		"rel-A": seedReleaseArtifacts(t, conn, "rel-A"),
		"rel-B": seedReleaseArtifacts(t, conn, "rel-B"),
	}
	mk := func(id, rel string) func() (*rcsv1.ReleaseView, error) {
		return func() (*rcsv1.ReleaseView, error) {
			return coreRel.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
				Context:      &rcsv1.RequestContext{SiteId: "site-a"},
				ActivationId: id, ReleaseId: rel,
				Manifest:    manifests[rel],
				RequestedBy: &rcsv1.BusinessActor{PrincipalId: "op-1"},
			})
		}
	}
	var wg sync.WaitGroup
	type vr struct {
		view *rcsv1.ReleaseView
		err  error
	}
	ch := make(chan vr, 2)
	for _, fn := range []func() (*rcsv1.ReleaseView, error){mk("act-A", "rel-A"), mk("act-B", "rel-B")} {
		wg.Add(1)
		go func(f func() (*rcsv1.ReleaseView, error)) {
			defer wg.Done()
			v, e := f()
			ch <- vr{v, e}
		}(fn)
	}
	wg.Wait()
	close(ch)
	var errs []error
	for r := range ch {
		if r.err != nil {
			errs = append(errs, r.err)
		}
	}
	if len(errs) == 2 {
		t.Fatalf("首次并行激活应至少一个成功: %v", errs)
	}
	// 最终生效指针唯一且非空（站点锁保证无覆盖）。
	var activeID string
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT activation_id FROM rcs_core.active_activation WHERE site_id='site-a'`).
		Scan(&activeID); err != nil {
		t.Fatalf("查询生效指针失败: %v", err)
	}
	if activeID != "act-A" && activeID != "act-B" {
		t.Fatalf("生效指针 %s 非本次提交之一", activeID)
	}
	var pending int
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.activations
		 WHERE site_id='site-a' AND state IN ('pending','waiting_drain')`).Scan(&pending); err != nil {
		t.Fatalf("查询激活记录失败: %v", err)
	}
	if pending != 0 {
		t.Errorf("并行激活残留非终态记录 %d 条", pending)
	}
}

// TestQ06SignedGrantDeviceAndExpiry 制品读取授权签名绑定：错误授权主体、
// 过期授权与伪签名均拒绝，合法授权通过。
func TestQ06SignedGrantDeviceAndExpiry(t *testing.T) {
	ctx := context.Background()
	_, _, coreRel, testURL := startCoreRelease(t, "site-a")
	mapClient := startMapRelease(t, coreRel, testURL, "site-a")
	reqCtx := &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R-grant"}
	putDraftDoc(t, mapClient, ctx, reqCtx, "draft-grant")
	view := publishDraft(t, mapClient, ctx, reqCtx, "draft-grant", "")
	sha := artifactSha(t, pgxMustConn(t, testURL), view.GetReleaseId(), "map-1")
	shaHex := hex.EncodeToString(sha)

	valid := maps.MakeReadGrant("test-grant-secret", "site-a", "sim-agv",
		view.GetReleaseId(), "map-1", shaHex, time.Minute)
	if got := fetchArtifact(t, mapClient, ctx, reqCtx, view.GetReleaseId(), "map-1", sha, valid); len(got) == 0 {
		t.Fatalf("合法授权读取制品为空")
	}

	// 错误授权主体：授权绑定 other-dev 但请求声明 sim-agv。
	wrongSubject := maps.MakeReadGrant("test-grant-secret", "site-a", "other-dev",
		view.GetReleaseId(), "map-1", shaHex, time.Minute)
	if err := fetchArtifactErr(t, mapClient, ctx, reqCtx, view.GetReleaseId(), "map-1", sha,
		wrongSubject, "READ_GRANT_MISMATCH"); err != nil {
		t.Fatalf("错误授权主体断言失败: %v", err)
	}

	// 过期授权。
	expired := maps.MakeReadGrant("test-grant-secret", "site-a", "sim-agv",
		view.GetReleaseId(), "map-1", shaHex, -time.Minute)
	if err := fetchArtifactErr(t, mapClient, ctx, reqCtx, view.GetReleaseId(), "map-1", sha,
		expired, "READ_GRANT_EXPIRED"); err != nil {
		t.Fatalf("过期授权断言失败: %v", err)
	}

	// 伪签名（字段合法但签名伪造）。
	parts := strings.Split(valid, "|")
	forged := strings.Join(parts[:6], "|") + "|deadbeef"
	if err := fetchArtifactErr(t, mapClient, ctx, reqCtx, view.GetReleaseId(), "map-1", sha,
		forged, "READ_GRANT_INVALID"); err != nil {
		t.Fatalf("伪签名断言失败: %v", err)
	}
}

// fetchArtifactErr 断言制品读取被拒绝且错误包含指定业务码。
func fetchArtifactErr(t *testing.T, mapClient rcsv1.MapReleaseClient, ctx context.Context,
	reqCtx *rcsv1.RequestContext, releaseID, artifactID string, sha []byte, grant, wantCode string) error {
	t.Helper()
	stream, err := mapClient.FetchReleaseArtifact(ctx, &rcsv1.FetchReleaseArtifactRequest{
		Context: reqCtx, ReleaseId: releaseID, ArtifactId: artifactID,
		ExpectedSha256: sha, DeviceId: "sim-agv", ArtifactReadGrant: []byte(grant),
	})
	if err == nil {
		_, err = stream.Recv()
	}
	if err == nil {
		return status.Errorf(codes.PermissionDenied, "期望拒绝但读取成功")
	}
	if !strings.Contains(err.Error(), wantCode) {
		return status.Errorf(codes.PermissionDenied, "错误信息缺 %s，实际 %v", wantCode, err)
	}
	return nil
}
