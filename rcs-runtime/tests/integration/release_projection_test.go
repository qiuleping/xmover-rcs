// D09-1 地图落域与执行域投影集成测试：真 PostgreSQL 验证激活后执行表内容正确、
// 回退恢复上一版本、重复激活幂等。未设置 RCS_TEST_PG_URL 时按 D03 约定跳过。
package integration

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// projectionDraftDoc 构造草稿文档（编辑器保存的 DraftDocument 包装）。
func projectionDraftDoc(documentID string, content *rcsv1.DraftDocument) *rcsv1.DraftDocument {
	content.DocumentId = documentID
	return content
}

// createDraftWithDocs 创建草稿并依次写入文档，返回最终草稿修订。
func createDraftWithDocs(t *testing.T, mapClient rcsv1.MapReleaseClient, ctx context.Context,
	reqCtx *rcsv1.RequestContext, draftID string, docs ...*rcsv1.DraftDocument) uint64 {
	t.Helper()
	if _, err := mapClient.CreateDraft(ctx, &rcsv1.CreateDraftRequest{
		Context: reqCtx, OperationId: draftID,
	}); err != nil {
		t.Fatalf("创建草稿 %s 失败: %v", draftID, err)
	}
	revision := uint64(1)
	for _, doc := range docs {
		if _, err := mapClient.UpdateDraftDocument(ctx, &rcsv1.UpdateDraftDocumentRequest{
			Context: reqCtx, OperationId: draftID + "-put-" + doc.GetDocumentId(),
			DraftId: draftID, ExpectedDraftRevision: revision,
			Change: &rcsv1.UpdateDraftDocumentRequest_PutDocument{PutDocument: doc},
		}); err != nil {
			t.Fatalf("写入草稿 %s 文档 %s 失败: %v", draftID, doc.GetDocumentId(), err)
		}
		revision++
	}
	// 草稿初始修订为 1，每写入一个文档递增一次，循环结束时 revision 即当前修订。
	return revision
}

// releaseDraft 按指定修订发布草稿并返回激活视图。
func releaseDraft(t *testing.T, mapClient rcsv1.MapReleaseClient, ctx context.Context,
	reqCtx *rcsv1.RequestContext, operationID, draftID string, revision uint64,
	expectedActive string) *rcsv1.ReleaseView {
	t.Helper()
	view, err := mapClient.RequestRelease(ctx, &rcsv1.RequestReleaseRequest{
		Context: reqCtx, OperationId: operationID, Actor: &rcsv1.BusinessActor{PrincipalId: "op-map"},
		ExpectedActiveActivationId: ptrStr(expectedActive),
		Target: &rcsv1.RequestReleaseRequest_Draft{
			Draft: &rcsv1.DraftRevision{DraftId: draftID, DraftRevision: revision},
		},
	})
	if err != nil {
		t.Fatalf("发布草稿 %s 失败: %v", draftID, err)
	}
	return view
}

// projectionGraphRow 是调度图行的断言视图。
type projectionGraphRow struct {
	EdgeID          string
	StartNode       string
	EndNode         string
	CostSeconds     float64
	ResourceID      string
	ConflictGroupID string
	WaitPointID     string
	WaitCapacity    int32
	MachineType     string
	GraphVersion    string
}

// loadProjectionGraph 读取站点执行图（按边 ID 稳定排序）。
func loadProjectionGraph(t *testing.T, conn *pgx.Conn, siteID string) map[string]projectionGraphRow {
	t.Helper()
	rows, err := conn.Query(context.Background(),
		`SELECT edge_id, start_node, end_node, cost_seconds, resource_id, conflict_group_id,
		        wait_point_id, wait_capacity, COALESCE(machine_type,''), graph_version
		 FROM rcs_core.scheduling_graph WHERE site_id=$1 ORDER BY edge_id`, siteID)
	if err != nil {
		t.Fatalf("查询调度图失败: %v", err)
	}
	defer rows.Close()
	out := make(map[string]projectionGraphRow)
	for rows.Next() {
		var r projectionGraphRow
		if err := rows.Scan(&r.EdgeID, &r.StartNode, &r.EndNode, &r.CostSeconds, &r.ResourceID,
			&r.ConflictGroupID, &r.WaitPointID, &r.WaitCapacity, &r.MachineType,
			&r.GraphVersion); err != nil {
			t.Fatalf("读取调度图行失败: %v", err)
		}
		out[r.EdgeID] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历调度图失败: %v", err)
	}
	return out
}

// projectionResourceRow 是资源授权父行的断言视图。
type projectionResourceRow struct {
	Capacity             int64
	OwnerDomainID        string
	ConflictGroupID      string
	State                string
	AuthorizationVersion int64
}

// loadProjectionResource 读取单个资源授权父行。
func loadProjectionResource(t *testing.T, conn *pgx.Conn, siteID, resourceID string) projectionResourceRow {
	t.Helper()
	var r projectionResourceRow
	if err := conn.QueryRow(context.Background(),
		`SELECT capacity_unit, COALESCE(owner_domain_id,''), COALESCE(conflict_group_id,''),
		        state, authorization_version
		 FROM rcs_core.resource_authorizations
		 WHERE site_id=$1 AND physical_resource_id=$2`, siteID, resourceID).
		Scan(&r.Capacity, &r.OwnerDomainID, &r.ConflictGroupID, &r.State, &r.AuthorizationVersion); err != nil {
		t.Fatalf("读取资源授权 %s 失败: %v", resourceID, err)
	}
	return r
}

// countProjections 统计站点投影记录数。
func countProjections(t *testing.T, conn *pgx.Conn, siteID string) int {
	t.Helper()
	var count int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.release_projections WHERE site_id=$1`, siteID).
		Scan(&count); err != nil {
		t.Fatalf("统计投影记录失败: %v", err)
	}
	return count
}

// TestReleaseProjectionMaterializesExecutionDomain 验证激活把发布制品物化为执行域：
// 调度域、调度图（边/资源/冲突组/等待点/车型/代价）、资源授权容量与车辆归属，
// 并记录投影规模，使“发布 → 激活 → 调度”闭环。
func TestReleaseProjectionMaterializesExecutionDomain(t *testing.T) {
	ctx := context.Background()
	_, _, coreRel, testURL := startCoreRelease(t, "site-a")
	mapClient := startMapRelease(t, coreRel, testURL, "site-a")
	reqCtx := &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R-PROJ-1"}
	conn := pgxMustConn(t, testURL)

	mapDoc := projectionDraftDoc("map-proj", &rcsv1.DraftDocument{
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: "MAP-1", FloorId: "F1", DomainId: "D1",
			Nodes: []*rcsv1.MapNode{
				{NodeId: "N1", WaitingCapacity: 1},
				{NodeId: "N2", WaitingCapacity: 2},
				{NodeId: "N3", WaitingCapacity: 1},
			},
			Edges: []*rcsv1.MapEdge{
				{EdgeId: "E1", FromNodeId: "N1", ToNodeId: "N2", NominalTravelMs: 2000,
					ConflictGroupIds: []string{"CG-NARROW"}, AllowedVehicleTypes: []string{"FORK"}},
				{EdgeId: "E2", FromNodeId: "N2", ToNodeId: "N3", LengthM: 3},
			},
			ConflictGroups: []*rcsv1.ConflictGroup{
				{ConflictGroupId: "CG-NARROW", PhysicalResourceId: "R-NARROW", OwnerDomainId: "D1", Capacity: 1},
			},
		}},
	})
	params, err := structpb.NewStruct(map[string]any{"machineType": "FORK", "domainId": "D1"})
	if err != nil {
		t.Fatalf("构造设备参数失败: %v", err)
	}
	deviceDoc := projectionDraftDoc("device-proj", &rcsv1.DraftDocument{
		Content: &rcsv1.DraftDocument_DeviceProfile{DeviceProfile: &rcsv1.DeviceProfileDocument{
			ProfileId: "XMOVER-EP", GatewayService: "rcs-vda5050", ProtocolVersion: "2.0.0",
			DeviceIds: []string{"AGV-1", "AGV-2"}, Parameters: params,
		}},
	})
	revision := createDraftWithDocs(t, mapClient, ctx, reqCtx, "draft-proj", mapDoc, deviceDoc)
	view := releaseDraft(t, mapClient, ctx, reqCtx, "op-proj", "draft-proj", revision, "")
	if view.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("发布状态 %s，期望 ACTIVE", view.GetState())
	}

	// 调度图：边 ID 以 mapId 前缀消歧，冲突组映射到物理资源，等待点与容量来自目标节点。
	graph := loadProjectionGraph(t, conn, "site-a")
	if len(graph) != 2 {
		t.Fatalf("调度图边数 %d，期望 2: %+v", len(graph), graph)
	}
	narrow := graph["MAP-1/E1"]
	if narrow.StartNode != "N1" || narrow.EndNode != "N2" || narrow.ResourceID != "R-NARROW" ||
		narrow.ConflictGroupID != "CG-NARROW" || narrow.WaitPointID != "N2" ||
		narrow.WaitCapacity != 2 || narrow.MachineType != "FORK" || narrow.CostSeconds != 2 ||
		narrow.GraphVersion != view.GetReleaseId() {
		t.Errorf("冲突组边投影不符: %+v", narrow)
	}
	plain := graph["MAP-1/E2"]
	if plain.ResourceID != "edge:MAP-1/E2" || plain.ConflictGroupID != "cg:MAP-1/E2" ||
		plain.WaitCapacity != 1 || plain.MachineType != "" || plain.CostSeconds != 3 {
		t.Errorf("未声明冲突组的边应派生容量 1 的稳定资源: %+v", plain)
	}

	// 调度域：地图与设备配置声明的域均已登记且为 active。
	var state string
	if err := conn.QueryRow(ctx,
		`SELECT state FROM rcs_core.scheduling_domains WHERE domain_id='D1' AND site_id='site-a'`).
		Scan(&state); err != nil {
		t.Fatalf("查询调度域失败: %v", err)
	}
	if state != "active" {
		t.Errorf("调度域状态 %s，期望 active", state)
	}

	// 资源授权父行：冲突组容量与归属，派生资源容量 1。
	narrowRes := loadProjectionResource(t, conn, "site-a", "R-NARROW")
	if narrowRes.Capacity != 1 || narrowRes.OwnerDomainID != "D1" || narrowRes.ConflictGroupID != "CG-NARROW" {
		t.Errorf("冲突组资源父行不符: %+v", narrowRes)
	}
	derivedRes := loadProjectionResource(t, conn, "site-a", "edge:MAP-1/E2")
	if derivedRes.Capacity != 1 || derivedRes.ConflictGroupID != "cg:MAP-1/E2" {
		t.Errorf("派生资源父行不符: %+v", derivedRes)
	}

	// 车辆归属：设备配置 deviceIds 是生产写入来源。
	var domainID, machineType string
	if err := conn.QueryRow(ctx,
		`SELECT current_domain_id, COALESCE(machine_type,'') FROM rcs_core.vehicles
		 WHERE vehicle_id='AGV-1' AND site_id='site-a'`).Scan(&domainID, &machineType); err != nil {
		t.Fatalf("查询车辆归属失败: %v", err)
	}
	if domainID != "D1" || machineType != "FORK" {
		t.Errorf("车辆归属不符: domain=%s machine=%s", domainID, machineType)
	}

	// 投影记录：releaseId 与 graph_version 一致，规模可对账。
	var releaseID, graphVersion string
	var domains, edges, resources, vehicles int
	if err := conn.QueryRow(ctx,
		`SELECT release_id, graph_version, domain_count, edge_count, resource_count, vehicle_count
		 FROM rcs_core.release_projections WHERE site_id='site-a' AND activation_id=$1`,
		view.GetActivationId()).Scan(&releaseID, &graphVersion, &domains, &edges, &resources, &vehicles); err != nil {
		t.Fatalf("查询投影记录失败: %v", err)
	}
	if releaseID != view.GetReleaseId() || graphVersion != view.GetReleaseId() ||
		domains != 1 || edges != 2 || resources != 2 || vehicles != 2 {
		t.Errorf("投影记录不符: release=%s graph=%s domains=%d edges=%d resources=%d vehicles=%d",
			releaseID, graphVersion, domains, edges, resources, vehicles)
	}
}

// TestReleaseProjectionRollbackRestoresPrevious 验证回退：新版本切换后执行图与
// 资源容量为新版本内容，回退到历史 releaseId 后恢复上一版本执行图与容量。
func TestReleaseProjectionRollbackRestoresPrevious(t *testing.T) {
	ctx := context.Background()
	_, _, coreRel, testURL := startCoreRelease(t, "site-a")
	mapClient := startMapRelease(t, coreRel, testURL, "site-a")
	reqCtx := &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R-PROJ-2"}
	conn := pgxMustConn(t, testURL)

	// v1：域 D1，边共用物理资源 R-SHARED（容量 1）。
	v1Doc := projectionDraftDoc("map-v1", &rcsv1.DraftDocument{
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: "M-V1", DomainId: "D1",
			Nodes: []*rcsv1.MapNode{{NodeId: "A", WaitingCapacity: 1}, {NodeId: "B", WaitingCapacity: 1}},
			Edges: []*rcsv1.MapEdge{{EdgeId: "E-V1", FromNodeId: "A", ToNodeId: "B",
				NominalTravelMs: 1500, ConflictGroupIds: []string{"CG-SHARED"}}},
			ConflictGroups: []*rcsv1.ConflictGroup{{ConflictGroupId: "CG-SHARED",
				PhysicalResourceId: "R-SHARED", OwnerDomainId: "D1", Capacity: 1}},
		}},
	})
	v1Rev := createDraftWithDocs(t, mapClient, ctx, reqCtx, "draft-v1", v1Doc)
	v1 := releaseDraft(t, mapClient, ctx, reqCtx, "op-v1", "draft-v1", v1Rev, "")
	if v1.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("v1 发布状态 %s", v1.GetState())
	}

	// v2：域 D2，切换执行图并把同一物理资源容量改为 2。
	v2Doc := projectionDraftDoc("map-v2", &rcsv1.DraftDocument{
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: "M-V2", DomainId: "D2",
			Nodes: []*rcsv1.MapNode{{NodeId: "X", WaitingCapacity: 1}, {NodeId: "Y", WaitingCapacity: 1}},
			Edges: []*rcsv1.MapEdge{{EdgeId: "E-V2", FromNodeId: "X", ToNodeId: "Y",
				NominalTravelMs: 800, ConflictGroupIds: []string{"CG-SHARED"}}},
			ConflictGroups: []*rcsv1.ConflictGroup{{ConflictGroupId: "CG-SHARED",
				PhysicalResourceId: "R-SHARED", OwnerDomainId: "D2", Capacity: 2}},
		}},
	})
	v2Rev := createDraftWithDocs(t, mapClient, ctx, reqCtx, "draft-v2", v2Doc)
	v2 := releaseDraft(t, mapClient, ctx, reqCtx, "op-v2", "draft-v2", v2Rev, v1.GetActivationId())
	if v2.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("v2 发布状态 %s（无活跃任务应直接切换）", v2.GetState())
	}
	graph := loadProjectionGraph(t, conn, "site-a")
	if _, ok := graph["M-V2/E-V2"]; !ok || len(graph) != 1 {
		t.Fatalf("v2 执行图不符: %+v", graph)
	}
	if res := loadProjectionResource(t, conn, "site-a", "R-SHARED"); res.Capacity != 2 || res.OwnerDomainID != "D2" {
		t.Fatalf("v2 资源容量/归属未更新: %+v", res)
	}

	// 回退：引用 v1 的历史 releaseId 重新激活，执行图与容量恢复上一版本。
	rollback, err := mapClient.RequestRelease(ctx, &rcsv1.RequestReleaseRequest{
		Context: reqCtx, OperationId: "op-rollback", Actor: &rcsv1.BusinessActor{PrincipalId: "op-map"},
		ExpectedActiveActivationId: ptrStr(v2.GetActivationId()),
		Target:                     &rcsv1.RequestReleaseRequest_RollbackReleaseId{RollbackReleaseId: v1.GetReleaseId()},
	})
	if err != nil || rollback.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("回退失败: %v %v", err, rollback)
	}
	graph = loadProjectionGraph(t, conn, "site-a")
	restored, ok := graph["M-V1/E-V1"]
	if !ok || len(graph) != 1 {
		t.Fatalf("回退后执行图未恢复 v1: %+v", graph)
	}
	if restored.GraphVersion != v1.GetReleaseId() || restored.StartNode != "A" || restored.EndNode != "B" {
		t.Errorf("回退执行图来源/端点不符: %+v", restored)
	}
	if res := loadProjectionResource(t, conn, "site-a", "R-SHARED"); res.Capacity != 1 || res.OwnerDomainID != "D1" {
		t.Errorf("回退后资源容量/归属未恢复: %+v", res)
	}
	// 每次激活（含回退）各留一条投影记录：v1、v2、回退共三条。
	if count := countProjections(t, conn, "site-a"); count != 3 {
		t.Errorf("投影记录数 %d，期望 3", count)
	}
}

// TestReleaseProjectionIdempotent 验证重复激活幂等：原 activationId 重试不重复投影、
// 不递增派发代次与资源授权版本；同内容再发布产生新激活但执行表内容一致。
func TestReleaseProjectionIdempotent(t *testing.T) {
	ctx := context.Background()
	_, _, coreRel, testURL := startCoreRelease(t, "site-a")
	mapClient := startMapRelease(t, coreRel, testURL, "site-a")
	reqCtx := &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R-PROJ-3"}
	conn := pgxMustConn(t, testURL)

	doc := projectionDraftDoc("map-idem", &rcsv1.DraftDocument{
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: "M-IDEM", DomainId: "D-IDEM",
			Nodes: []*rcsv1.MapNode{{NodeId: "A", WaitingCapacity: 1}, {NodeId: "B", WaitingCapacity: 1}},
			Edges: []*rcsv1.MapEdge{{EdgeId: "E-IDEM", FromNodeId: "A", ToNodeId: "B",
				NominalTravelMs: 1000, ConflictGroupIds: []string{"CG-IDEM"}}},
			ConflictGroups: []*rcsv1.ConflictGroup{{ConflictGroupId: "CG-IDEM",
				PhysicalResourceId: "R-IDEM", OwnerDomainId: "D-IDEM", Capacity: 1}},
		}},
	})
	revision := createDraftWithDocs(t, mapClient, ctx, reqCtx, "draft-idem", doc)
	v1 := releaseDraft(t, mapClient, ctx, reqCtx, "op-idem", "draft-idem", revision, "")
	if v1.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("首次发布状态 %s", v1.GetState())
	}
	before := loadProjectionGraph(t, conn, "site-a")
	beforeRes := loadProjectionResource(t, conn, "site-a", "R-IDEM")
	var beforeEpoch int64
	if err := conn.QueryRow(ctx,
		`SELECT dispatch_epoch FROM rcs_core.scheduling_domains WHERE domain_id='D-IDEM'`).
		Scan(&beforeEpoch); err != nil {
		t.Fatalf("读取派发代次失败: %v", err)
	}

	// 原 activationId 原参重试：返回已有结果，不重复投影。
	again, err := coreRel.ActivateRelease(ctx, &rcsv1.ActivateReleaseRequest{
		Context:      &rcsv1.RequestContext{SiteId: "site-a"},
		ActivationId: v1.GetActivationId(), ReleaseId: v1.GetReleaseId(),
		Manifest:    releaseManifestRef(t, conn, v1.GetReleaseId()),
		RequestedBy: &rcsv1.BusinessActor{PrincipalId: "op-map"},
	})
	if err != nil || again.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("原 activationId 重试应幂等成功: %v %v", err, again)
	}
	after := loadProjectionGraph(t, conn, "site-a")
	if len(after) != len(before) {
		t.Errorf("重试后执行图边数变化: %d → %d", len(before), len(after))
	}
	if res := loadProjectionResource(t, conn, "site-a", "R-IDEM"); res.AuthorizationVersion != beforeRes.AuthorizationVersion {
		t.Errorf("重试不应递增资源授权版本: %d → %d", beforeRes.AuthorizationVersion, res.AuthorizationVersion)
	}
	var afterEpoch int64
	if err := conn.QueryRow(ctx,
		`SELECT dispatch_epoch FROM rcs_core.scheduling_domains WHERE domain_id='D-IDEM'`).
		Scan(&afterEpoch); err != nil {
		t.Fatalf("读取派发代次失败: %v", err)
	}
	if afterEpoch != beforeEpoch {
		t.Errorf("重试不应递增派发代次: %d → %d", beforeEpoch, afterEpoch)
	}
	if count := countProjections(t, conn, "site-a"); count != 1 {
		t.Errorf("原 activationId 重试后投影记录数 %d，期望 1", count)
	}

	// 同内容再次发布：新激活记录切换执行图版本，但边/资源不重复、授权版本不变。
	v2 := releaseDraft(t, mapClient, ctx, reqCtx, "op-idem-2", "draft-idem", revision, v1.GetActivationId())
	if v2.GetState() != rcsv1.ReleaseView_ACTIVE || v2.GetReleaseId() == v1.GetReleaseId() {
		t.Fatalf("再次发布应生成新 releaseId 并生效: %+v", v2)
	}
	final := loadProjectionGraph(t, conn, "site-a")
	if len(final) != 1 {
		t.Fatalf("再次发布后执行图边数 %d，期望 1", len(final))
	}
	if row := final["M-IDEM/E-IDEM"]; row.GraphVersion != v2.GetReleaseId() {
		t.Errorf("执行图版本应指向新 releaseId: %+v", row)
	}
	if res := loadProjectionResource(t, conn, "site-a", "R-IDEM"); res.AuthorizationVersion != beforeRes.AuthorizationVersion {
		t.Errorf("再次发布不应递增资源授权版本: %d → %d", beforeRes.AuthorizationVersion, res.AuthorizationVersion)
	}
	if count := countProjections(t, conn, "site-a"); count != 2 {
		t.Errorf("两次激活后投影记录数 %d，期望 2", count)
	}
}
