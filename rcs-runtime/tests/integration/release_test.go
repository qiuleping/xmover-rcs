// D09 版本发布、激活和回退集成测试：真 PostgreSQL 验证 rcs-map 冻结草稿生成发布与制品、
// 提交核心激活（比较切换、排空等待、回退、任务版本绑定），以及制品流式读取的
// 摘要与短期授权校验。覆盖坏摘要、重复和异参激活、并发发布、配置服务停机、跨站点拒绝。
package integration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/jackc/pgx/v5"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/maps"
)

// startCoreRelease 启动真核心（含 ReleaseActivation）并返回三个客户端与测试库连接串。
func startCoreRelease(t *testing.T, siteID string) (rcsv1.TaskControlClient, rcsv1.CallbackOutboxClient,
	rcsv1.ReleaseActivationClient, string) {
	t.Helper()
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	ctx := context.Background()
	store, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建核心存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	svc := core.NewService(store, siteID)
	rcsv1.RegisterTaskControlServer(gs, svc)
	rcsv1.RegisterCallbackOutboxServer(gs, svc)
	rcsv1.RegisterReleaseActivationServer(gs, svc)
	rcsv1.RegisterOpsStatusServer(gs, svc)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接核心失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return rcsv1.NewTaskControlClient(conn), rcsv1.NewCallbackOutboxClient(conn),
		rcsv1.NewReleaseActivationClient(conn), testURL
}

// startMapRelease 启动 rcs-map（连接真核心）并返回 MapRelease 客户端。
func startMapRelease(t *testing.T, coreRelease rcsv1.ReleaseActivationClient,
	testURL, siteID string) rcsv1.MapReleaseClient {
	t.Helper()
	store, err := maps.NewStore(context.Background(), testURL)
	if err != nil {
		t.Fatalf("创建地图存储失败: %v", err)
	}
	t.Cleanup(store.Close)
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	rcsv1.RegisterMapReleaseServer(gs, maps.NewService(store, siteID, coreRelease, "test-grant-secret"))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接 rcs-map 失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return rcsv1.NewMapReleaseClient(conn)
}

// putDraftDoc 建草稿并放入一个文档（修订 1 → 2）。
func putDraftDoc(t *testing.T, mapClient rcsv1.MapReleaseClient, ctx context.Context,
	reqCtx *rcsv1.RequestContext, draftID string) {
	t.Helper()
	if _, err := mapClient.CreateDraft(ctx, &rcsv1.CreateDraftRequest{
		Context: reqCtx, OperationId: draftID,
	}); err != nil {
		t.Fatalf("创建草稿失败: %v", err)
	}
	// 含一条可调度边的合法地图：D09-1 起激活会物化执行域并拒绝空执行图的发布。
	doc := &rcsv1.DraftDocument{
		DocumentId: "map-1",
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: "map-1", DomainId: "D1",
			Nodes: []*rcsv1.MapNode{
				{NodeId: "N1", WaitingCapacity: 1},
				{NodeId: "N2", WaitingCapacity: 1},
			},
			Edges: []*rcsv1.MapEdge{
				{EdgeId: "E1", FromNodeId: "N1", ToNodeId: "N2", NominalTravelMs: 1000},
			},
		}},
	}
	if _, err := mapClient.UpdateDraftDocument(ctx, &rcsv1.UpdateDraftDocumentRequest{
		Context: reqCtx, OperationId: "op-put", DraftId: draftID,
		ExpectedDraftRevision: 1,
		Change:                &rcsv1.UpdateDraftDocumentRequest_PutDocument{PutDocument: doc},
	}); err != nil {
		t.Fatalf("更新文档失败: %v", err)
	}
}

// publishDraft 发布草稿并提交核心激活，返回视图。
func publishDraft(t *testing.T, mapClient rcsv1.MapReleaseClient, ctx context.Context,
	reqCtx *rcsv1.RequestContext, draftID string, expectedActive string) *rcsv1.ReleaseView {
	t.Helper()
	view, err := mapClient.RequestRelease(ctx, &rcsv1.RequestReleaseRequest{
		Context: reqCtx, OperationId: "op-" + draftID,
		Actor:                      &rcsv1.BusinessActor{PrincipalId: "test-operator"},
		ExpectedActiveActivationId: ptrStr(expectedActive),
		Target: &rcsv1.RequestReleaseRequest_Draft{
			Draft: &rcsv1.DraftRevision{DraftId: draftID, DraftRevision: 2},
		},
	})
	if err != nil {
		t.Fatalf("发布 %s 失败: %v", draftID, err)
	}
	return view
}

// ptrStr 构造 optional string 指针。
func ptrStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// hasIssue 判断 Issue 列表是否包含指定 code 的条目；subject 非空时还需匹配对象。
func hasIssue(issues []*rcsv1.Issue, code, subject string) bool {
	for _, issue := range issues {
		if issue.GetCode() == code && (subject == "" || issue.GetSubject() == subject) {
			return true
		}
	}
	return false
}

// artifactSha 读取制品存储摘要（hex → bytes）。
func artifactSha(t *testing.T, conn *pgx.Conn, releaseID, artifactID string) []byte {
	t.Helper()
	var shaHex string
	if err := conn.QueryRow(context.Background(),
		`SELECT sha256 FROM rcs_map.release_artifacts WHERE release_id=$1 AND artifact_id=$2`,
		releaseID, artifactID).Scan(&shaHex); err != nil {
		t.Fatalf("查询制品摘要失败: %v", err)
	}
	raw, _ := hex.DecodeString(shaHex)
	return raw
}

// readGrant 构造绑定制品摘要的短期读取授权。
func readGrant(siteID, releaseID, artifactID string, sha []byte) string {
	return maps.MakeReadGrant("test-grant-secret", siteID, "sim-agv", releaseID, artifactID, hex.EncodeToString(sha), time.Minute)
}

// fetchArtifact 流式读取制品并返回全部字节。
func fetchArtifact(t *testing.T, mapClient rcsv1.MapReleaseClient, ctx context.Context,
	reqCtx *rcsv1.RequestContext, releaseID, artifactID string, sha []byte, grant string) []byte {
	t.Helper()
	stream, err := mapClient.FetchReleaseArtifact(ctx, &rcsv1.FetchReleaseArtifactRequest{
		Context: reqCtx, ReleaseId: releaseID, ArtifactId: artifactID,
		ExpectedSha256: sha, DeviceId: "sim-agv", ArtifactReadGrant: []byte(grant),
	})
	if err != nil {
		t.Fatalf("读取制品失败: %v", err)
	}
	var out []byte
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("制品流中断: %v", err)
		}
		out = append(out, chunk.GetData()...)
	}
	return out
}

// activate 直接提交核心激活（配置服务停机/并发/幂等场景用）：先按 releaseId 写入
// 制品域的清单与最小可调度地图文档，再以真实清单引用提交，确保走 D09-1 的制品核验
// 与执行域投影路径，而不是绕过制品直接切换指针。
func activate(t *testing.T, coreRel rcsv1.ReleaseActivationClient, ctx context.Context,
	siteID, testURL, activationID, releaseID, expected string) (*rcsv1.ReleaseView, error) {
	t.Helper()
	manifest := seedReleaseArtifacts(t, pgxMustConn(t, testURL), releaseID)
	return coreRel.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
		Context:                    &rcsv1.RequestContext{SiteId: siteID},
		ActivationId:               activationID,
		ReleaseId:                  releaseID,
		Manifest:                   manifest,
		ExpectedActiveActivationId: ptrStr(expected),
		RequestedBy:                &rcsv1.BusinessActor{PrincipalId: "test-operator"},
	})
}

// manifestRef 构造合法清单引用（仅用于在核验前即被拒绝的负向用例）。
func manifestRef() *rcsv1.ArtifactRef {
	return &rcsv1.ArtifactRef{ArtifactId: "manifest", Sha256: make([]byte, 32), SizeBytes: 10}
}

// seedReleaseArtifacts 在制品域写入一份最小可调度地图文档与清单，返回清单引用。
func seedReleaseArtifacts(t *testing.T, conn *pgx.Conn, releaseID string) *rcsv1.ArtifactRef {
	t.Helper()
	doc := &rcsv1.DraftDocument{
		DocumentId: "map-1",
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: "map-1", DomainId: "D1",
			Nodes: []*rcsv1.MapNode{
				{NodeId: "N1", WaitingCapacity: 1},
				{NodeId: "N2", WaitingCapacity: 1},
			},
			Edges: []*rcsv1.MapEdge{
				{EdgeId: "E1", FromNodeId: "N1", ToNodeId: "N2", NominalTravelMs: 1000},
			},
		}},
	}
	content, err := protojson.Marshal(doc)
	if err != nil {
		t.Fatalf("编码地图文档失败: %v", err)
	}
	return seedReleaseDocuments(t, conn, releaseID, map[string][]byte{"map-1": content})
}

// seedReleaseDocuments 写入发布制品（文档 + 清单）并返回清单引用；已存在时覆盖
// 内容与摘要，保证同一 releaseId 重复播种幂等。
func seedReleaseDocuments(t *testing.T, conn *pgx.Conn, releaseID string,
	docs map[string][]byte) *rcsv1.ArtifactRef {
	t.Helper()
	ctx := context.Background()
	write := func(artifactID string, content []byte) *rcsv1.ArtifactRef {
		sum := sha256.Sum256(content)
		if _, err := conn.Exec(ctx,
			`INSERT INTO rcs_map.release_artifacts
			 (release_id, artifact_id, content_type, size_bytes, sha256, content)
			 VALUES ($1,$2,'application/json',$3,$4,$5)
			 ON CONFLICT (release_id, artifact_id) DO UPDATE
			 SET size_bytes=EXCLUDED.size_bytes, sha256=EXCLUDED.sha256, content=EXCLUDED.content`,
			releaseID, artifactID, len(content), hex.EncodeToString(sum[:]), content); err != nil {
			t.Fatalf("写入制品 %s 失败: %v", artifactID, err)
		}
		return &rcsv1.ArtifactRef{
			ArtifactId: artifactID, Sha256: sum[:], SizeBytes: uint64(len(content)),
			ContentType: "application/json",
		}
	}
	ids := make([]string, 0, len(docs))
	for id := range docs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	refs := make([]*rcsv1.ArtifactRef, 0, len(ids))
	for _, id := range ids {
		refs = append(refs, write(id, docs[id]))
	}
	manifestJSON, err := protojson.Marshal(&rcsv1.ReleaseManifest{Artifacts: refs})
	if err != nil {
		t.Fatalf("编码发布清单失败: %v", err)
	}
	return write("manifest", manifestJSON)
}

// TestReleaseActivateAndFetch 验证发布闭环：草稿冻结 → 核心激活 → 任务版本绑定 → 制品流式读取。
func TestReleaseActivateAndFetch(t *testing.T) {
	ctx := context.Background()
	taskClient, _, coreRel, testURL := startCoreRelease(t, "site-a")
	mapClient := startMapRelease(t, coreRel, testURL, "site-a")
	reqCtx := &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R1"}
	conn := pgxMustConn(t, testURL)

	putDraftDoc(t, mapClient, ctx, reqCtx, "draft-rel")
	view := publishDraft(t, mapClient, ctx, reqCtx, "draft-rel", "")
	if view.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("发布状态 %s，期望 ACTIVE", view.GetState())
	}

	// 核心状态一致（配置服务对账）。
	statusView, err := coreRel.GetActivationStatus(ctx, &rcsv1.GetActivationStatusRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-a"}, ActivationId: view.GetActivationId(),
	})
	if err != nil || statusView.GetState() != rcsv1.ReleaseView_ACTIVE ||
		statusView.GetActiveActivationId() != view.GetActivationId() {
		t.Fatalf("核心激活状态不符: %v %v", err, statusView)
	}

	// 受理任务绑定当前激活版本。
	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R2"),
		Task:    taskSpec("T-REL-1", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}
	var bound string
	_ = conn.QueryRow(ctx,
		`SELECT COALESCE(activation_id,'') FROM rcs_core.tasks WHERE external_task_id='T-REL-1'`).Scan(&bound)
	if bound != view.GetActivationId() {
		t.Errorf("任务激活绑定 %s，期望 %s", bound, view.GetActivationId())
	}

	// 制品读取：清单制品含文档引用，文档制品内容一致。
	manifestContent := fetchArtifact(t, mapClient, ctx, reqCtx, view.GetReleaseId(), "manifest",
		artifactSha(t, conn, view.GetReleaseId(), "manifest"),
		readGrant("site-a", view.GetReleaseId(), "manifest", artifactSha(t, conn, view.GetReleaseId(), "manifest")))
	if !strings.Contains(string(manifestContent), "map-1") {
		t.Errorf("清单制品未包含文档制品引用: %s", manifestContent)
	}
	docContent := fetchArtifact(t, mapClient, ctx, reqCtx, view.GetReleaseId(), "map-1",
		artifactSha(t, conn, view.GetReleaseId(), "map-1"),
		readGrant("site-a", view.GetReleaseId(), "map-1", artifactSha(t, conn, view.GetReleaseId(), "map-1")))
	if !strings.Contains(string(docContent), "map-1") {
		t.Errorf("文档制品内容不符: %s", docContent)
	}
}

// fetchErr 调用流式读取并返回首次 Recv 的错误（流式错误在 Recv 阶段返回）。
func fetchErr(t *testing.T, mapClient rcsv1.MapReleaseClient, ctx context.Context,
	reqCtx *rcsv1.RequestContext, releaseID, artifactID string, sha []byte, grant string) error {
	t.Helper()
	stream, err := mapClient.FetchReleaseArtifact(ctx, &rcsv1.FetchReleaseArtifactRequest{
		Context: reqCtx, ReleaseId: releaseID, ArtifactId: artifactID,
		ExpectedSha256: sha, DeviceId: "sim-agv", ArtifactReadGrant: []byte(grant),
	})
	if err != nil {
		return err
	}
	_, err = stream.Recv()
	if err == io.EOF {
		return nil
	}
	return err
}

// TestReleaseBadDigestAndGrant 验证坏摘要与授权校验失败。
func TestReleaseBadDigestAndGrant(t *testing.T) {
	ctx := context.Background()
	_, _, coreRel, testURL := startCoreRelease(t, "site-a")
	mapClient := startMapRelease(t, coreRel, testURL, "site-a")
	reqCtx := &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R1"}
	conn := pgxMustConn(t, testURL)

	putDraftDoc(t, mapClient, ctx, reqCtx, "draft-bad")
	view := publishDraft(t, mapClient, ctx, reqCtx, "draft-bad", "")
	docSha := artifactSha(t, conn, view.GetReleaseId(), "map-1")

	// 摘要不符 → 拒绝。
	err := fetchErr(t, mapClient, ctx, reqCtx, view.GetReleaseId(), "map-1", make([]byte, 32),
		readGrant("site-a", view.GetReleaseId(), "map-1", docSha))
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("坏摘要应 INVALID_ARGUMENT，实际 %v", err)
	}

	// 缺少授权 → 拒绝。
	err = fetchErr(t, mapClient, ctx, reqCtx, view.GetReleaseId(), "map-1", docSha, "")
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("缺授权应 PERMISSION_DENIED，实际 %v", err)
	}

	// 过期授权 → 拒绝。
	expired := maps.MakeReadGrant("test-grant-secret", "site-a", "sim-agv", view.GetReleaseId(), "map-1",
		hex.EncodeToString(docSha), -time.Minute)
	err = fetchErr(t, mapClient, ctx, reqCtx, view.GetReleaseId(), "map-1", docSha, expired)
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("过期授权应 PERMISSION_DENIED，实际 %v", err)
	}

	// 核心坏摘要：清单引用 sha256 长度非法 → 拒绝。
	_, err = coreRel.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
		Context:      &rcsv1.RequestContext{SiteId: "site-a"},
		ActivationId: "act-bad", ReleaseId: "rel-bad",
		Manifest: &rcsv1.ArtifactRef{ArtifactId: "manifest", Sha256: []byte("short"), SizeBytes: 10},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("坏摘要激活应 INVALID_ARGUMENT，实际 %v", err)
	}
}

// TestReleaseDuplicateAndConflicting 验证重复激活原参幂等、异参冲突。
func TestReleaseDuplicateAndConflicting(t *testing.T) {
	ctx := context.Background()
	_, _, coreRel, testURL := startCoreRelease(t, "site-a")

	first, err := activate(t, coreRel, ctx, "site-a", testURL, "act-dup", "rel-1", "")
	if err != nil || first.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("首次激活失败: %v %v", err, first)
	}
	// 原参幂等：同 activationId 同参返回已有结果。
	again, err := activate(t, coreRel, ctx, "site-a", testURL, "act-dup", "rel-1", "")
	if err != nil || again.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("原参重复激活应幂等成功: %v %v", err, again)
	}
	// 异参冲突：同 activationId 不同 releaseId。
	_, err = activate(t, coreRel, ctx, "site-a", testURL, "act-dup", "rel-other", "")
	if status.Code(err) != codes.AlreadyExists {
		t.Errorf("异参激活应 ALREADY_EXISTS，实际 %v", err)
	}
}

// TestReleaseConcurrentPublish 验证并发发布仅一个成功（生效指针比较切换串行化）。
func TestReleaseConcurrentPublish(t *testing.T) {
	ctx := context.Background()
	_, _, coreRel, testURL := startCoreRelease(t, "site-a")
	// 先建立生效指针 v1。
	if _, err := activate(t, coreRel, ctx, "site-a", testURL, "act-v1", "rel-v1", ""); err != nil {
		t.Fatalf("建立 v1 失败: %v", err)
	}
	// 并发两个激活（均预期 v1）→ 仅一个成功。制品在并发前播种，避免在
	// 子协程内创建测试连接与注册清理。
	conn := pgxMustConn(t, testURL)
	manifests := map[string]*rcsv1.ArtifactRef{
		"act-c1": seedReleaseArtifacts(t, conn, "rel-act-c1"),
		"act-c2": seedReleaseArtifacts(t, conn, "rel-act-c2"),
	}
	start := make(chan struct{})
	results := map[string]error{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range []string{"act-c1", "act-c2"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			<-start
			_, err := coreRel.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
				Context:                    &rcsv1.RequestContext{SiteId: "site-a"},
				ActivationId:               id,
				ReleaseId:                  "rel-" + id,
				Manifest:                   manifests[id],
				ExpectedActiveActivationId: ptrStr("act-v1"),
				RequestedBy:                &rcsv1.BusinessActor{PrincipalId: "test-operator"},
			})
			mu.Lock()
			results[id] = err
			mu.Unlock()
		}(id)
	}
	close(start)
	wg.Wait()
	var success, conflict int
	for id, err := range results {
		switch {
		case err == nil:
			success++
		case status.Code(err) == codes.FailedPrecondition:
			conflict++
		default:
			t.Errorf("并发发布 %s 异常错误: %v", id, err)
		}
	}
	if success != 1 || conflict != 1 {
		t.Errorf("并发发布应 1 成功 1 冲突，实际 成功=%d 冲突=%d", success, conflict)
	}
}

// TestReleaseWaitingDrainAndRollback 验证排空等待、切换与回退、旧任务版本绑定。
func TestReleaseWaitingDrainAndRollback(t *testing.T) {
	ctx := context.Background()
	taskClient, _, coreRel, testURL := startCoreRelease(t, "site-a")
	mapClient := startMapRelease(t, coreRel, testURL, "site-a")
	reqCtx := &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R1"}
	conn := pgxMustConn(t, testURL)

	// 发布并激活 v1，受理活跃任务绑定 v1。
	putDraftDoc(t, mapClient, ctx, reqCtx, "draft-v1")
	v1 := publishDraft(t, mapClient, ctx, reqCtx, "draft-v1", "")
	if _, err := taskClient.SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: ctxSite("site-a", "R2"),
		Task:    taskSpec("T-DRAIN", rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL, actionSpec(rcsv1.TaskAction_LOAD, "P-01")),
	}); err != nil {
		t.Fatalf("受理任务失败: %v", err)
	}

	// 发布 v2：存在绑定 v1 的活跃任务 → WAITING_DRAIN 且指针仍 v1。
	putDraftDoc(t, mapClient, ctx, reqCtx, "draft-v2")
	v2 := publishDraft(t, mapClient, ctx, reqCtx, "draft-v2", v1.GetActivationId())
	if v2.GetState() != rcsv1.ReleaseView_WAITING_DRAIN {
		t.Fatalf("v2 应 WAITING_DRAIN，实际 %s", v2.GetState())
	}
	// WAITING_DRAIN 必须返回可读原因：受影响调度域 + 仍绑定旧激活的在途任务。
	if !hasIssue(v2.GetIssues(), "WAITING_DRAIN", "D1") {
		t.Errorf("WAITING_DRAIN 应返回受影响调度域 D1: %+v", v2.GetIssues())
	}
	if !hasIssue(v2.GetIssues(), "DRAIN_TASK_ACTIVE", "") {
		t.Errorf("WAITING_DRAIN 应返回在途任务明细: %+v", v2.GetIssues())
	}
	// 排空原因与状态同事务持久化：按激活 ID 重新查询仍可读到。
	drainStatus, err := coreRel.GetActivationStatus(ctx, &rcsv1.GetActivationStatusRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-a"}, ActivationId: v2.GetActivationId(),
	})
	if err != nil || drainStatus.GetState() != rcsv1.ReleaseView_WAITING_DRAIN ||
		!hasIssue(drainStatus.GetIssues(), "WAITING_DRAIN", "D1") ||
		!hasIssue(drainStatus.GetIssues(), "DRAIN_TASK_ACTIVE", "") {
		t.Fatalf("排空原因未持久化: view=%+v err=%v", drainStatus, err)
	}
	var pointer string
	_ = conn.QueryRow(ctx,
		`SELECT activation_id FROM rcs_core.active_activation WHERE site_id='site-a'`).Scan(&pointer)
	if pointer != v1.GetActivationId() {
		t.Errorf("排空期间指针应保持 v1，实际 %s", pointer)
	}

	// 完成任务（终态）→ v2 切换成功（按原激活 ID 续激活）。
	if _, err := conn.Exec(ctx,
		`UPDATE rcs_core.tasks SET state=9, wms_state='finished', updated_at=now()
		 WHERE external_task_id='T-DRAIN'`); err != nil {
		t.Fatalf("置任务终态失败: %v", err)
	}
	v2b, err := coreRel.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
		Context:                    &rcsv1.RequestContext{SiteId: "site-a"},
		ActivationId:               v2.GetActivationId(),
		ReleaseId:                  v2.GetReleaseId(),
		Manifest:                   releaseManifestRef(t, conn, v2.GetReleaseId()),
		ExpectedActiveActivationId: ptrStr(v1.GetActivationId()),
		RequestedBy:                &rcsv1.BusinessActor{PrincipalId: "op"},
	})
	if err != nil || v2b.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("排空后 v2 切换失败: %v %v", err, v2b)
	}

	// 回退到 v1：引用已发布版本重新激活。
	rollback, err := mapClient.RequestRelease(ctx, &rcsv1.RequestReleaseRequest{
		Context: reqCtx, OperationId: "op-rollback", Actor: &rcsv1.BusinessActor{PrincipalId: "op"},
		ExpectedActiveActivationId: ptrStr(v2.GetActivationId()),
		Target:                     &rcsv1.RequestReleaseRequest_RollbackReleaseId{RollbackReleaseId: v1.GetReleaseId()},
	})
	if err != nil || rollback.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("回退失败: %v %v", err, rollback)
	}
	_ = conn.QueryRow(ctx,
		`SELECT activation_id FROM rcs_core.active_activation WHERE site_id='site-a'`).Scan(&pointer)
	if pointer != rollback.GetActivationId() {
		t.Errorf("回退后指针应指向新激活，实际 %s", pointer)
	}
}

// releaseManifestRef 读取发布记录的清单引用（回退/续激活用）。
func releaseManifestRef(t *testing.T, conn *pgx.Conn, releaseID string) *rcsv1.ArtifactRef {
	t.Helper()
	var manifestJSON []byte
	if err := conn.QueryRow(context.Background(),
		`SELECT manifest FROM rcs_map.release_requests WHERE release_id=$1`, releaseID).Scan(&manifestJSON); err != nil {
		t.Fatalf("读取发布清单失败: %v", err)
	}
	var ref rcsv1.ArtifactRef
	if err := protojson.Unmarshal(manifestJSON, &ref); err != nil {
		t.Fatalf("解析发布清单失败: %v", err)
	}
	return &ref
}

// TestReleaseConfigServiceDown 验证配置服务停机：核心仍持久登记激活并返回唯一状态。
func TestReleaseConfigServiceDown(t *testing.T) {
	ctx := context.Background()
	_, _, coreRel, testURL := startCoreRelease(t, "site-a")
	view, err := activate(t, coreRel, ctx, "site-a", testURL, "act-standalone", "rel-standalone", "")
	if err != nil || view.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("核心独立激活失败: %v %v", err, view)
	}
	// 按原激活 ID 查唯一状态（配置服务重启后对账）。
	queried, err := coreRel.GetActivationStatus(ctx, &rcsv1.GetActivationStatusRequest{
		Context: &rcsv1.RequestContext{SiteId: "site-a"}, ActivationId: "act-standalone",
	})
	if err != nil || queried.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("按原激活 ID 查询失败: %v %v", err, queried)
	}
}

// TestReleaseCrossSiteDenied 验证跨站点激活与制品读取被拒。
func TestReleaseCrossSiteDenied(t *testing.T) {
	ctx := context.Background()
	_, _, coreRel, testURL := startCoreRelease(t, "site-a")
	mapClient := startMapRelease(t, coreRel, testURL, "site-a")
	reqCtx := &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R1"}

	putDraftDoc(t, mapClient, ctx, reqCtx, "draft-xs")
	view := publishDraft(t, mapClient, ctx, reqCtx, "draft-xs", "")

	// 跨站点激活被拒。
	_, err := coreRel.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
		Context:      &rcsv1.RequestContext{SiteId: "site-b"},
		ActivationId: "act-xs", ReleaseId: view.GetReleaseId(),
		Manifest: manifestRef(),
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("跨站点激活应 PERMISSION_DENIED，实际 %v", err)
	}
	// 跨站点制品读取被拒。
	conn := pgxMustConn(t, testURL)
	docSha := artifactSha(t, conn, view.GetReleaseId(), "map-1")
	err = fetchErr(t, mapClient, ctx, &rcsv1.RequestContext{SiteId: "site-b", RequestId: "R9"},
		view.GetReleaseId(), "map-1", docSha,
		readGrant("site-a", view.GetReleaseId(), "map-1", docSha))
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("跨站点读取应 PERMISSION_DENIED，实际 %v", err)
	}
}

// insertReleaseArtifact 向制品域写入一条发布制品并返回清单引用（摘要按原始字节计算）。
func insertReleaseArtifact(t *testing.T, testURL, releaseID, artifactID string,
	content []byte) *rcsv1.ArtifactRef {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testURL)
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer conn.Close(ctx)
	sum := sha256.Sum256(content)
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_map.release_artifacts
		 (release_id, artifact_id, content_type, size_bytes, sha256, content)
		 VALUES ($1,$2,'application/json',$3,$4,$5)`,
		releaseID, artifactID, len(content), hex.EncodeToString(sum[:]), content); err != nil {
		t.Fatalf("写入制品 %s/%s 失败: %v", releaseID, artifactID, err)
	}
	return &rcsv1.ArtifactRef{
		ArtifactId: artifactID, Sha256: sum[:], SizeBytes: uint64(len(content)),
		ContentType: "application/json",
	}
}

// activationFixture 写入一份可投影的最小地图文档与清单，返回清单引用。
// versions 为 nil 时模拟 v1 清单（不写版本四项）。
func activationFixture(t *testing.T, testURL, releaseID string,
	versions *rcsv1.VersionSet) *rcsv1.ArtifactRef {
	t.Helper()
	doc := &rcsv1.DraftDocument{
		DocumentId: "map-1",
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: "map-1", DomainId: "D1",
			Nodes: []*rcsv1.MapNode{
				{NodeId: "N1", WaitingCapacity: 1},
				{NodeId: "N2", WaitingCapacity: 1},
			},
			Edges: []*rcsv1.MapEdge{
				{EdgeId: "E1", FromNodeId: "N1", ToNodeId: "N2", NominalTravelMs: 1000},
			},
		}},
	}
	content, err := protojson.Marshal(doc)
	if err != nil {
		t.Fatalf("编码地图文档失败: %v", err)
	}
	docRef := insertReleaseArtifact(t, testURL, releaseID, "map-1", content)
	manifest := &rcsv1.ReleaseManifest{
		Artifacts: []*rcsv1.ArtifactRef{docRef}, Versions: versions,
	}
	if versions != nil {
		manifest.FormatVersion = "v2"
	}
	manifestJSON, err := protojson.Marshal(manifest)
	if err != nil {
		t.Fatalf("编码发布清单失败: %v", err)
	}
	return insertReleaseArtifact(t, testURL, releaseID, "manifest", manifestJSON)
}

// TestActivationCapabilitiesAndManifestFormat 验证能力探测（A6/N5）与激活格式校验
// （A1/A3/R13）：空值按 v1 放行且不读清单、v2 缺版本拒绝、不支持格式 REJECTED。
func TestActivationCapabilitiesAndManifestFormat(t *testing.T) {
	ctx := context.Background()
	_, _, coreRelease, testURL := startCoreRelease(t, "site-a")
	reqCtx := &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R-format"}

	// 能力探测：manifestFormats 含 v1/v2，文档 schema 上限 v2。
	caps, err := coreRelease.GetActivationCapabilities(ctx,
		&rcsv1.GetActivationCapabilitiesRequest{Context: reqCtx})
	if err != nil {
		t.Fatalf("GetActivationCapabilities 失败: %v", err)
	}
	if len(caps.GetManifestFormats()) != 2 || caps.GetManifestFormats()[0] != "v1" ||
		caps.GetManifestFormats()[1] != "v2" || caps.GetMaxDocumentSchemaVersion() != "v2" {
		t.Fatalf("能力探测结果错误: %+v", caps)
	}

	// 不支持格式：OK + state=REJECTED + UNSUPPORTED_MANIFEST_FORMAT，不切换指针。
	badRef := &rcsv1.ArtifactRef{
		ArtifactId: "manifest", Sha256: sha256Sum("bad"), SizeBytes: 3,
	}
	rejected, err := coreRelease.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
		Context: reqCtx, ActivationId: "act-unsupported", ReleaseId: "rel-unsupported",
		Manifest: badRef, FormatVersion: "v3",
		RequestedBy: &rcsv1.BusinessActor{PrincipalId: "test-operator"},
	})
	if err != nil {
		t.Fatalf("不支持格式不应返回 gRPC 错误: %v", err)
	}
	if rejected.GetState() != rcsv1.ReleaseView_REJECTED ||
		rejected.GetIssues()[0].GetCode() != "UNSUPPORTED_MANIFEST_FORMAT" ||
		rejected.GetActiveActivationId() != "" {
		t.Fatalf("不支持格式拒绝结果错误: %+v", rejected)
	}
	statusView, err := coreRelease.GetActivationStatus(ctx, &rcsv1.GetActivationStatusRequest{
		Context: reqCtx, ActivationId: "act-unsupported",
	})
	if err != nil || statusView.GetState() != rcsv1.ReleaseView_REJECTED {
		t.Fatalf("拒绝终态未持久化: view=%+v err=%v", statusView, err)
	}
	// 拒绝原因必须随状态持久化，GetActivationStatus 可回读（前端展示具体原因）。
	if !hasIssue(statusView.GetIssues(), "UNSUPPORTED_MANIFEST_FORMAT", "") {
		t.Fatalf("拒绝原因未持久化: %+v", statusView.GetIssues())
	}

	// v2 缺版本四项：REJECTED + MANIFEST_VERSIONS_MISSING。
	v2Manifest := activationFixture(t, testURL, "rel-v2-missing", nil)
	missing, err := coreRelease.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
		Context: reqCtx, ActivationId: "act-v2-missing", ReleaseId: "rel-v2-missing",
		Manifest: v2Manifest, FormatVersion: "v2",
		RequestedBy: &rcsv1.BusinessActor{PrincipalId: "test-operator"},
	})
	if err != nil {
		t.Fatalf("v2 缺版本不应返回 gRPC 错误: %v", err)
	}
	if missing.GetState() != rcsv1.ReleaseView_REJECTED ||
		missing.GetIssues()[0].GetCode() != "MANIFEST_VERSIONS_MISSING" {
		t.Fatalf("v2 缺版本拒绝结果错误: %+v", missing)
	}

	// v2 版本齐备：激活生效。mapRevision 必须是 16 位小写十六进制内容哈希
	// （23Q0 §11.5：内容指纹，不是序号/可读标签）。
	versions := &rcsv1.VersionSet{
		ReleaseId: "rel-v2-ok", MapRevision: "a1b2c3d4e5f60718", DomainRevision: "d1",
		DeviceProfileRevision: "p1",
	}
	okManifest := activationFixture(t, testURL, "rel-v2-ok", versions)
	active, err := coreRelease.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
		Context: reqCtx, ActivationId: "act-v2-ok", ReleaseId: "rel-v2-ok",
		Manifest: okManifest, FormatVersion: "v2",
		RequestedBy: &rcsv1.BusinessActor{PrincipalId: "test-operator"},
	})
	if err != nil || active.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("v2 齐备应激活: view=%+v err=%v", active, err)
	}

	// v2 mapRevision 非 16 位十六进制：REJECTED + MANIFEST_MAP_REVISION_INVALID，
	// 且不得投影（map_node_poses 无新增行）。
	badVersions := &rcsv1.VersionSet{
		ReleaseId: "rel-v2-badrev", MapRevision: "m1", DomainRevision: "d1",
		DeviceProfileRevision: "p1",
	}
	badManifest := activationFixture(t, testURL, "rel-v2-badrev", badVersions)
	var posesBefore int
	_ = pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.map_node_poses WHERE site_id=$1`, "site-rel",
	).Scan(&posesBefore)
	badRev, err := coreRelease.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
		Context: reqCtx, ActivationId: "act-v2-badrev", ReleaseId: "rel-v2-badrev",
		Manifest: badManifest, FormatVersion: "v2",
		RequestedBy: &rcsv1.BusinessActor{PrincipalId: "test-operator"},
	})
	if err != nil {
		t.Fatalf("非法 mapRevision 不应返回 gRPC 错误: %v", err)
	}
	if badRev.GetState() != rcsv1.ReleaseView_REJECTED ||
		!hasIssue(badRev.GetIssues(), "MANIFEST_MAP_REVISION_INVALID", "") {
		t.Fatalf("非法 mapRevision 应拒绝激活: %+v", badRev)
	}
	var posesAfter int
	_ = pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.map_node_poses WHERE site_id=$1`, "site-rel",
	).Scan(&posesAfter)
	if posesAfter != posesBefore {
		t.Errorf("拒绝激活不得投影：map_node_poses %d→%d", posesBefore, posesAfter)
	}

	// 空格式：按 v1 放行且不读取清单（清单无版本四项仍应激活），附 Issue。
	legacyManifest := activationFixture(t, testURL, "rel-empty", nil)
	assumed, err := coreRelease.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
		Context: reqCtx, ActivationId: "act-empty", ReleaseId: "rel-empty",
		Manifest:    legacyManifest,
		RequestedBy: &rcsv1.BusinessActor{PrincipalId: "test-operator"},
	})
	if err != nil || assumed.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("空格式应按 v1 激活: view=%+v err=%v", assumed, err)
	}
	found := false
	for _, issue := range assumed.GetIssues() {
		if issue.GetCode() == "MANIFEST_FORMAT_ASSUMED_V1" {
			found = true
		}
	}
	if !found {
		t.Errorf("空格式应记录 MANIFEST_FORMAT_ASSUMED_V1: %+v", assumed.GetIssues())
	}
}

// sha256Sum 返回字符串内容的 32 字节摘要。
func sha256Sum(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}
