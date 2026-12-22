package integration

// D13/D14 设施联动闭环回归（真 PostgreSQL）：
//   D13-1 电梯轿厢资源按现场离开证据释放（released_by_evidence），超窗不释放；
//   D13-2 门未关不得选层、出口未清空不得开门，联动失败挂等待边（原因可定位）；
//   D13-3 交接单持有跨交接保持：超窗撤销与死锁解除都不撤设施交接预约；
//   D14-4 跨域轿厢/井道争用只走 resource_authorizations.capacity_unit（不用冲突组）；
//   D14-5 争用返回可诊断原因并进入等待图（observe 模式下放行结果不变）；
//   D14-6 发布投影把连接声明的物理资源落成容量账本（capacity=声明值、无冲突组）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// seedHandoffVehicle 登记车辆并把任务绑定到车辆（PrepareHandoff 的归属前置）。
func seedHandoffVehicle(t *testing.T, testURL, siteID, vehicleID, domainID, taskID string) {
	t.Helper()
	seedVehicle(t, testURL, siteID, vehicleID, domainID, "agv")
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`UPDATE rcs_core.vehicles SET assigned_task_id=$2
		 WHERE site_id=$1 AND vehicle_id=$3`, siteID, taskID, vehicleID); err != nil {
		t.Fatalf("绑定车辆任务失败: %v", err)
	}
}

// reserveHandoff 构造并提交一次交接准备，返回视图。
func reserveHandoff(t *testing.T, store *core.Store, in *core.HandoffInput) *core.HandoffView {
	t.Helper()
	view, err := store.PrepareHandoff(context.Background(), in)
	if err != nil {
		t.Fatalf("准备交接失败: %v", err)
	}
	return view
}

// occupancyOf 读取资源实占观测（不存在返回空串）。
func occupancyOf(t *testing.T, testURL, siteID, resourceID string) string {
	t.Helper()
	return queryString(t, testURL,
		`SELECT COALESCE(occupancy,'') FROM rcs_core.device_occupancy
		 WHERE site_id=$1 AND physical_resource_id=$2`, siteID, resourceID)
}

// releasedEvidenceOf 读取预约的释放证据（未写入返回空串）。
func releasedEvidenceOf(t *testing.T, testURL, reservationID string) string {
	t.Helper()
	return queryString(t, testURL,
		`SELECT COALESCE(released_by_evidence,'') FROM rcs_core.resource_reservations
		 WHERE reservation_id=$1`, reservationID)
}

// reservationOfHandoff 返回交接单在指定资源上的预约 ID。
func reservationOfHandoff(t *testing.T, testURL, handoffID, resourceID string) string {
	t.Helper()
	return queryString(t, testURL,
		`SELECT reservation_id FROM rcs_core.resource_reservations
		 WHERE handoff_id=$1 AND physical_resource_id=$2`, handoffID, resourceID)
}

// TestD13FacilityReleaseByEvidence 车辆离开轿厢（设施 clear 在进入之后）时，
// 交接提交按证据释放轿厢预约并写 released_by_evidence；未放行的落点预约不按证据释放。
func TestD13FacilityReleaseByEvidence(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedHandoffVehicle(t, testURL, "site-a", "V-A", "dom-a", "T-HO")
	seedResourceAuth(t, testURL, "site-a", "lift-1", 1, "")
	seedResourceAuth(t, testURL, "site-a", "L-B", 1, "")
	reserveHandoff(t, store, &core.HandoffInput{
		SiteID: "site-a", HandoffID: "HO-1", TaskID: "T-HO", VehicleID: "V-A",
		SourceDomainID: "dom-a", TargetDomainID: "dom-b",
		ConnectionResourceID: "lift-1", TargetLandingPointID: "L-B",
	})
	// 车辆已进入轿厢：轿厢预约转 OCCUPIED 并写进入时间（R03 只认该时间）。
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`UPDATE rcs_core.resource_reservations
		 SET state='OCCUPIED', entered_at=now() - interval '1 minute'
		 WHERE handoff_id='HO-1' AND physical_resource_id='lift-1'`); err != nil {
		t.Fatalf("模拟进入轿厢失败: %v", err)
	}
	// 现场证据：轿厢 clear（观测时间晚于进入时间）。
	seedOccupancy(t, testURL, "site-a", "lift-1", "clear")

	view, err := store.CommitHandoff(ctx, "site-a", "HO-1",
		map[string]any{"landing": "N-B"}, true)
	if err != nil {
		t.Fatalf("提交交接失败: %v", err)
	}
	if view.State != "COMMITTED" {
		t.Fatalf("交接状态应为 COMMITTED，实际 %s", view.State)
	}
	if len(view.FacilityReleases) != 1 {
		t.Fatalf("应恰有 1 条设施释放结论（轿厢），实际 %+v", view.FacilityReleases)
	}
	note := view.FacilityReleases[0]
	if !note.Released || note.ResourceID != "lift-1" || note.Evidence == "" {
		t.Fatalf("轿厢应按证据释放，实际 %+v", note)
	}
	carRes := reservationOfHandoff(t, testURL, "HO-1", "lift-1")
	if got := reservationStateOf(t, testURL, carRes); got != "RELEASED" {
		t.Fatalf("轿厢预约应 RELEASED，实际 %s", got)
	}
	if got := releasedEvidenceOf(t, testURL, carRes); got == "" {
		t.Fatalf("轿厢释放必须写 released_by_evidence")
	}
	// 落点预约从未放行（RESERVED）：不按离开证据释放，由交接撤销路径处理。
	landRes := reservationOfHandoff(t, testURL, "HO-1", "L-B")
	if got := reservationStateOf(t, testURL, landRes); got != "RESERVED" {
		t.Fatalf("未放行落点预约不应按证据释放，实际 %s", got)
	}
}

// TestD13FacilityReleaseRequiresEvidence 无离开证据（轿厢仍被占）时不得释放：
// 预约保持活跃、写保护原因、released_by_evidence 为空，超窗也不撤销。
func TestD13FacilityReleaseRequiresEvidence(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedHandoffVehicle(t, testURL, "site-a", "V-A", "dom-a", "T-HO")
	seedResourceAuth(t, testURL, "site-a", "lift-1", 1, "")
	seedResourceAuth(t, testURL, "site-a", "L-B", 1, "")
	reserveHandoff(t, store, &core.HandoffInput{
		SiteID: "site-a", HandoffID: "HO-2", TaskID: "T-HO", VehicleID: "V-A",
		SourceDomainID: "dom-a", TargetDomainID: "dom-b",
		ConnectionResourceID: "lift-1", TargetLandingPointID: "L-B",
	})
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`UPDATE rcs_core.resource_reservations
		 SET state='OCCUPIED', entered_at=now() - interval '1 minute'
		 WHERE handoff_id='HO-2' AND physical_resource_id='lift-1'`); err != nil {
		t.Fatalf("模拟进入轿厢失败: %v", err)
	}
	// 车辆仍在轿厢：设施证据为占满，不构成离开证据。
	seedOccupancy(t, testURL, "site-a", "lift-1", "occupied")

	view, err := store.CommitHandoff(ctx, "site-a", "HO-2", nil, true)
	if err != nil {
		t.Fatalf("提交交接失败: %v", err)
	}
	if len(view.FacilityReleases) != 1 || view.FacilityReleases[0].Released {
		t.Fatalf("无离开证据时不应释放轿厢，实际 %+v", view.FacilityReleases)
	}
	if reason := view.FacilityReleases[0].Reason; reason != "OCCUPANCY_OCCUPIED" {
		t.Fatalf("保持保护原因应为 OCCUPANCY_OCCUPIED，实际 %q", reason)
	}
	carRes := reservationOfHandoff(t, testURL, "HO-2", "lift-1")
	if got := reservationStateOf(t, testURL, carRes); got != "OCCUPIED" {
		t.Fatalf("无证据时轿厢预约应保持 OCCUPIED，实际 %s", got)
	}
	if got := releasedEvidenceOf(t, testURL, carRes); got != "" {
		t.Fatalf("无证据时不得写 released_by_evidence，实际 %q", got)
	}
	if got := queryString(t, testURL,
		`SELECT COALESCE(protection_reason,'') FROM rcs_core.resource_reservations
		 WHERE reservation_id=$1`, carRes); got == "" {
		t.Fatalf("无证据时必须记录保护原因（可对账）")
	}
}

// TestD13DoorInterlockBlocksFloorSelection 门通道有通过证据时禁止选层：
// 返回可诊断原因、不落交接记录、等待边可定位；门清空后同一 handoffId 可继续。
func TestD13DoorInterlockBlocksFloorSelection(t *testing.T) {
	store, _, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedHandoffVehicle(t, testURL, "site-a", "V-A", "dom-a", "T-HO")
	seedResourceAuth(t, testURL, "site-a", "lift-1", 1, "")
	seedResourceAuth(t, testURL, "site-a", "door-1", 1, "")
	seedOccupancy(t, testURL, "site-a", "door-1", "occupied")

	in := &core.HandoffInput{
		SiteID: "site-a", HandoffID: "HO-3", TaskID: "T-HO", VehicleID: "V-A",
		SourceDomainID: "dom-a", TargetDomainID: "dom-b",
		ConnectionResourceID: "lift-1", TargetLandingPointID: "L-B",
		DoorResourceID: "door-1",
	}
	_, err := store.PrepareHandoff(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "DOOR_NOT_CLOSED") {
		t.Fatalf("门未关应拒绝选层并给出 DOOR_NOT_CLOSED，实际 %v", err)
	}
	if n := queryInt(t, testURL,
		`SELECT count(*) FROM rcs_core.cross_domain_handoffs WHERE handoff_id='HO-3'`); n != 0 {
		t.Fatalf("联动失败不得落交接记录（不空转），实际 %d 条", n)
	}
	if n := queryInt(t, testURL,
		`SELECT count(*) FROM rcs_core.wait_edges
		 WHERE waiter_task_id='T-HO' AND resource_id='door-1'
		   AND reason='facility_interlock:DOOR_NOT_CLOSED'`); n != 1 {
		t.Fatalf("联动失败应挂等待边（原因 facility_interlock:DOOR_NOT_CLOSED），实际 %d 条", n)
	}

	seedOccupancy(t, testURL, "site-a", "door-1", "clear")
	if view := reserveHandoff(t, store, in); view.State != "PREPARED" {
		t.Fatalf("门清空后应可准备交接，实际 %s", view.State)
	}
}

// TestD13ExitInterlockBlocksDoorOpen 出口（落点）未清空时不得开门/进梯：
// 交接停在 PREPARED 并挂等待边；出口清空后同一 handoffId 推进到 TRANSFERRING。
func TestD13ExitInterlockBlocksDoorOpen(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedHandoffVehicle(t, testURL, "site-a", "V-A", "dom-a", "T-HO")
	seedResourceAuth(t, testURL, "site-a", "lift-1", 1, "")
	// 出口容量 2 + 占用证据：让准备阶段能正常预留落点，从而单独验证开门前的出口联锁。
	seedResourceAuth(t, testURL, "site-a", "L-B", 2, "")
	seedOccupancy(t, testURL, "site-a", "L-B", "occupied")
	reserveHandoff(t, store, &core.HandoffInput{
		SiteID: "site-a", HandoffID: "HO-4", TaskID: "T-HO", VehicleID: "V-A",
		SourceDomainID: "dom-a", TargetDomainID: "dom-b",
		ConnectionResourceID: "lift-1", TargetLandingPointID: "L-B",
	})

	_, err := store.CommitHandoff(ctx, "site-a", "HO-4", nil, false)
	if err == nil || !strings.Contains(err.Error(), "EXIT_NOT_CLEAR") {
		t.Fatalf("出口未清空应拒绝开门并给出 EXIT_NOT_CLEAR，实际 %v", err)
	}
	if got := queryString(t, testURL,
		`SELECT state FROM rcs_core.cross_domain_handoffs WHERE handoff_id='HO-4'`); got != "PREPARED" {
		t.Fatalf("联动失败时交接应停在 PREPARED，实际 %s", got)
	}
	if n := queryInt(t, testURL,
		`SELECT count(*) FROM rcs_core.wait_edges
		 WHERE resource_id='L-B' AND reason='facility_interlock:EXIT_NOT_CLEAR'`); n != 1 {
		t.Fatalf("出口联动失败应挂等待边，实际 %d 条", n)
	}

	seedOccupancy(t, testURL, "site-a", "L-B", "clear")
	view, err := store.CommitHandoff(ctx, "site-a", "HO-4", nil, false)
	if err != nil {
		t.Fatalf("出口清空后应可推进: %v", err)
	}
	if view.State != "TRANSFERRING" {
		t.Fatalf("应推进到 TRANSFERRING，实际 %s", view.State)
	}
}

// TestD13HandoffHoldSurvivesMaintenance 交接单持有跨交接保持：超窗撤销与
// 死锁解除都不撤设施交接预约，被冻结的域单独上报。
func TestD13HandoffHoldSurvivesMaintenance(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedResourceAuth(t, testURL, "site-a", "lift-1", 1, "")
	seedResourceAuth(t, testURL, "site-a", "road-A", 1, "cg-A")
	// 交接单持有轿厢（未放行，窗口内），普通任务持有 road-A。
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`INSERT INTO rcs_core.resource_reservations
		 (reservation_id, site_id, domain_id, physical_resource_id, conflict_group_id,
		  task_id, vehicle_id, handoff_id, capacity_unit, window_start, window_end, state)
		 VALUES ('res-ho-hold','site-a','dom-a','lift-1','ho-HO-9','T-HO','V-A','HO-9',
		         1, now(), now() + interval '10 minutes', 'RESERVED')`); err != nil {
		t.Fatalf("插入交接持有预约失败: %v", err)
	}
	plain := seedReservation(t, testURL, "site-a", "dom-b", "road-A", "T-B", "V-B",
		"RESERVED", time.Now().UTC().Add(10*time.Minute), "WP-A")
	// 双向等待构成闭环：T-HO 等 road-A，T-B 等 lift-1。
	if err := store.RecordWaitEdge(ctx, "site-a", "dom-a", "T-HO", "V-A",
		"road-A", "T-B", "V-B", "capacity"); err != nil {
		t.Fatalf("记录等待边失败: %v", err)
	}
	if err := store.RecordWaitEdge(ctx, "site-a", "dom-b", "T-B", "V-B",
		"lift-1", "T-HO", "V-A", "capacity"); err != nil {
		t.Fatalf("记录等待边失败: %v", err)
	}

	res, err := store.ResolveDeadlocks(ctx, "site-a")
	if err != nil {
		t.Fatalf("死锁解除失败: %v", err)
	}
	if len(res.Cycles) == 0 {
		t.Fatalf("应检测到等待闭环")
	}
	if len(res.HeldHandoffs) != 1 || res.HeldHandoffs[0] != "res-ho-hold" {
		t.Fatalf("环内交接持有应单独上报，实际 %v", res.HeldHandoffs)
	}
	if got := reservationStateOf(t, testURL, "res-ho-hold"); got != "RESERVED" {
		t.Fatalf("交接持有不得被死锁撤销，实际 %s", got)
	}
	if got := reservationStateOf(t, testURL, plain); got != "RELEASED" {
		t.Fatalf("环内普通未放行预约应撤销以解环，实际 %s", got)
	}
	if len(res.Frozen) == 0 || res.Frozen[0] != "dom-a" {
		t.Fatalf("交接持有涉及的域应冻结，实际 %v", res.Frozen)
	}

	// 超窗撤销同样不碰交接持有（D13：不接受「超窗即释放」）。
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`UPDATE rcs_core.resource_reservations SET window_end=now() - interval '5 minutes'
		 WHERE reservation_id='res-ho-hold'`); err != nil {
		t.Fatalf("置超窗失败: %v", err)
	}
	revoked, err := store.RevokeExpiredReservations(ctx, "site-a")
	if err != nil {
		t.Fatalf("超窗撤销失败: %v", err)
	}
	if revoked != 0 {
		t.Fatalf("交接持有不得被超窗撤销，实际撤销 %d 条", revoked)
	}
	if got := reservationStateOf(t, testURL, "res-ho-hold"); got != "RESERVED" {
		t.Fatalf("超窗后交接持有应保持 RESERVED，实际 %s", got)
	}
}

// TestD14CapacityContentionDiagnosable 跨域轿厢争用走 capacity_unit：第二个交接
// 返回可诊断原因（资源/容量/持有交接单/模式）、写等待边与 observe 审计，
// 且资源父行没有冲突组（容量账本不依赖冲突组）。
func TestD14CapacityContentionDiagnosable(t *testing.T) {
	ctx := context.Background()
	store, _, testURL := startScheduler(t, "site-a")
	seedDomain(t, testURL, "site-a", "dom-a")
	seedDomain(t, testURL, "site-a", "dom-b")
	seedHandoffVehicle(t, testURL, "site-a", "V-A", "dom-a", "T-A1")
	seedHandoffVehicle(t, testURL, "site-a", "V-B", "dom-b", "T-B1")
	// 轿厢容量 1，且不建冲突组：互斥只由 capacity_unit 承担。
	seedResourceAuth(t, testURL, "site-a", "lift-1", 1, "")
	reserveHandoff(t, store, &core.HandoffInput{
		SiteID: "site-a", HandoffID: "HO-1", TaskID: "T-A1", VehicleID: "V-A",
		SourceDomainID: "dom-a", TargetDomainID: "dom-b",
		ConnectionResourceID: "lift-1", TargetLandingPointID: "L-B",
	})

	_, err := store.PrepareHandoff(ctx, &core.HandoffInput{
		SiteID: "site-a", HandoffID: "HO-2", TaskID: "T-B1", VehicleID: "V-B",
		SourceDomainID: "dom-b", TargetDomainID: "dom-a",
		ConnectionResourceID: "lift-1", TargetLandingPointID: "L-A",
	})
	if err == nil {
		t.Fatalf("轿厢容量 1 时第二个交接应争用失败")
	}
	for _, want := range []string{"CAPACITY_CONFLICT", "lift-1", "HO-1", "capacityMutexMode=observe"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("争用原因缺少 %q: %v", want, err)
		}
	}
	// 争用进入等待图（等待方=第二个任务，阻塞方=持有交接单），而不是只留一条错误文本。
	var reason string
	if err := pgxMustConn(t, testURL).QueryRow(ctx,
		`SELECT reason FROM rcs_core.wait_edges
		 WHERE site_id='site-a' AND waiter_task_id='T-B1' AND resource_id='lift-1'`).
		Scan(&reason); err != nil {
		t.Fatalf("争用应写等待边: %v", err)
	}
	if !strings.Contains(reason, "facility_capacity:observe") || !strings.Contains(reason, "HO-1") {
		t.Fatalf("等待边原因应可定位交接持有者，实际 %q", reason)
	}
	// observe 审计（would_block）落库，供上线前对照。
	if n := queryInt(t, testURL,
		`SELECT count(*) FROM rcs_core.audit_log
		 WHERE site_id='site-a' AND action='traffic_capacity_mutex'
		   AND result='would_block' AND object_key='lift-1'`); n != 1 {
		t.Fatalf("observe 模式应写 would_block 审计，实际 %d 条", n)
	}
	// 容量账本：capacity_unit 来自资源父行，冲突组为空（不用冲突组做容量互斥）。
	if got := queryInt(t, testURL,
		`SELECT capacity_unit FROM rcs_core.resource_authorizations
		 WHERE site_id='site-a' AND physical_resource_id='lift-1'`); got != 1 {
		t.Fatalf("轿厢容量应取 capacity_unit=1，实际 %d", got)
	}
	if got := queryString(t, testURL,
		`SELECT COALESCE(conflict_group_id,'') FROM rcs_core.resource_authorizations
		 WHERE site_id='site-a' AND physical_resource_id='lift-1'`); got != "" {
		t.Fatalf("跨域轿厢争用不应依赖冲突组，实际 %q", got)
	}
}

// createDraftWithDocsV2 写入声明为 v2 的文档：连接声明 capacity/facility
// 属机械判定的 v2 内容，写入方必须显式声明 writerSchemaVersion=v2。
func createDraftWithDocsV2(t *testing.T, mapClient rcsv1.MapReleaseClient, ctx context.Context,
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
			DraftId: draftID, ExpectedDraftRevision: revision, WriterSchemaVersion: "v2",
			Change: &rcsv1.UpdateDraftDocumentRequest_PutDocument{PutDocument: doc},
		}); err != nil {
			t.Fatalf("写入草稿 %s 文档 %s 失败: %v", draftID, doc.GetDocumentId(), err)
		}
		revision++
	}
	return revision
}

// TestD14ConnectionResourceProjection 发布投影把连接声明的物理资源（井道/轿厢）
// 落成容量账本：容量取声明值、不建冲突组、不覆盖既有资源。
func TestD14ConnectionResourceProjection(t *testing.T) {
	ctx := context.Background()
	_, _, coreRel, testURL := startCoreRelease(t, "site-a")
	mapClient := startMapRelease(t, coreRel, testURL, "site-a")
	reqCtx := &rcsv1.RequestContext{SiteId: "site-a", RequestId: "R-D14-CONN"}
	conn := pgxMustConn(t, testURL)

	capacity := uint32(2)
	doc := projectionDraftDoc("map-conn", &rcsv1.DraftDocument{
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: "M-CONN", DomainId: "D1",
			Nodes: []*rcsv1.MapNode{{NodeId: "A", WaitingCapacity: 1}, {NodeId: "B", WaitingCapacity: 1}},
			Edges: []*rcsv1.MapEdge{{EdgeId: "E-1", FromNodeId: "A", ToNodeId: "B",
				NominalTravelMs: 1000, ConflictGroupIds: []string{"CG-1"}}},
			ConflictGroups: []*rcsv1.ConflictGroup{{ConflictGroupId: "CG-1",
				PhysicalResourceId: "R-1", OwnerDomainId: "D1", Capacity: 1}},
			Connections: []*rcsv1.MapConnection{{
				ConnectionId: "CONN-1", FromMapId: "M-CONN", ToMapId: "M-CONN",
				FromNodeId: "A", ToNodeId: "B", FromDomainId: "D1", ToDomainId: "D2",
				ConnectionType:      rcsv1.MapConnection_CONNECTION_TYPE_CROSS_FLOOR,
				PhysicalResourceIds: []string{"shaft-1", "R-1"},
				Capacity:            proto.Uint32(capacity),
				Facility: &rcsv1.FacilityBinding{
					FacilityId: "lift-1", Type: rcsv1.FacilityBinding_FACILITY_TYPE_ELEVATOR,
					Direction: rcsv1.FacilityBinding_DIRECTION_INBOUND,
				},
			}},
		}},
	})
	revision := createDraftWithDocsV2(t, mapClient, ctx, reqCtx, "draft-conn", doc)
	view := releaseDraft(t, mapClient, ctx, reqCtx, "op-conn", "draft-conn", revision, "")
	if view.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("发布状态 %s", view.GetState())
	}

	// 连接声明的井道资源：容量取声明值 2，无冲突组、无单一域归属。
	shaft := loadProjectionResource(t, conn, "site-a", "shaft-1")
	if shaft.Capacity != 2 || shaft.ConflictGroupID != "" || shaft.OwnerDomainID != "" {
		t.Fatalf("井道资源容量账本不符: %+v", shaft)
	}
	// 同 ID 的既有资源（R-1）保持原容量与冲突组，不被连接声明覆盖。
	existing := loadProjectionResource(t, conn, "site-a", "R-1")
	if existing.Capacity != 1 || existing.ConflictGroupID != "CG-1" || existing.OwnerDomainID != "D1" {
		t.Fatalf("既有资源不应被连接声明改写: %+v", existing)
	}
}
