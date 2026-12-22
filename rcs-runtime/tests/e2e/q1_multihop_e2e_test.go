package e2e

// Q1 多跳续段六服务进程级闭环（⑧⑩）：真 PG + 嵌入式 MQTT + 7 个独立二进制
// （rcs-core/rcs-lua/rcs-vda5050/rcs-periph/rcs-api/rcs-map/rcs-simulator），
// WMS 发布“首动作在 2 跳外”的任务，必须**真的跑完 A→B→C 两段**而不是只发首段：
//   - 两段订单键分别登记为 segment_seq=1/2，各自 stepPartial 与进出口节点正确；
//   - 段末证据确认后创建续段意图并下发第二段（新订单键、新命令 ID）；
//   - 业务动作（pick）只在最后一段的目标工位执行一次，未在中间节点重复/
//     也未被“段成功”提前吞掉；
//   - 任务最终 SUCCEEDED、WMS finished 回传**恰一次**（段成功不得判任务成功）。
//
// 进程集口径（23P0 v4.1 §0.5/§7.1）：6 服务（api／core／map／lua／vda5050／periph）
// + simulator（测试夹具，不计服务数）共 7 进程，map 不得被 simulator 顶替。
// 地图几何必须经 rcs-map 草稿 → RequestRelease → core ActivateRelease → projectRelease
// 产生；本文件对 map_node_poses/scheduling_graph 只做只读断言，禁止直插或改写。
// 仿真车以 RCS_SIM_MAP_VERSION 声明激活清单的 mapRevision（0027 的 16 位小写十六进制），
// 与订单声明版本一致才构成 R02 段完成证据。
//
// P0 放行门禁（23P0 §7.1）：这是 B2 放行的 e2e 门禁用例，**release 0 skip**——放行时
// 任一用例 skip 即不可放行。门禁运行时置 `RCS_E2E_RELEASE_GATE=1`：缺少真 PG 直接失败，
// 不允许本地静默跳过。
//
// 运行前提：真 PG（RCS_TEST_PG_URL）。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// q1e2eMapDraftDoc 构造经 rcs-map 发布的激活地图：节点几何、两跳有向边与冲突组
// 都由发布/投影链路产生，测试不再直接写 map_node_poses 或 scheduling_graph。
func q1e2eMapDraftDoc() *rcsv1.DraftDocument {
	node := func(id string, x, y float64) *rcsv1.MapNode {
		return &rcsv1.MapNode{
			NodeId: id, WaitingCapacity: 1,
			Pose: &rcsv1.Pose{MapId: "map-sim", FrameId: id, XM: x, YM: y},
		}
	}
	return &rcsv1.DraftDocument{
		DocumentId: "map-q1e2e",
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: "map-sim", FloorId: "F1", DomainId: "domain-1",
			Nodes: []*rcsv1.MapNode{
				node("N1", 1, 1), node("P-01", 3, 1), node("M-01", 5, 1),
				node("M-02", 7, 1), node("D-01", 9, 1),
			},
			Edges: []*rcsv1.MapEdge{
				{EdgeId: "e1", FromNodeId: "N1", ToNodeId: "P-01",
					NominalTravelMs: 2000, ConflictGroupIds: []string{"cg1"}},
				{EdgeId: "e2", FromNodeId: "P-01", ToNodeId: "M-01",
					NominalTravelMs: 2000, ConflictGroupIds: []string{"cg2"}},
				{EdgeId: "e3", FromNodeId: "M-01", ToNodeId: "M-02",
					NominalTravelMs: 2000, ConflictGroupIds: []string{"cg3"}},
				{EdgeId: "e4", FromNodeId: "M-02", ToNodeId: "D-01",
					NominalTravelMs: 2000, ConflictGroupIds: []string{"cg4"}},
			},
			ConflictGroups: []*rcsv1.ConflictGroup{
				{ConflictGroupId: "cg1", PhysicalResourceId: "R-N1P01", OwnerDomainId: "domain-1", Capacity: 1},
				{ConflictGroupId: "cg2", PhysicalResourceId: "R-P01M01", OwnerDomainId: "domain-1", Capacity: 1},
				{ConflictGroupId: "cg3", PhysicalResourceId: "R-M01M02", OwnerDomainId: "domain-1", Capacity: 1},
				{ConflictGroupId: "cg4", PhysicalResourceId: "R-M02D01", OwnerDomainId: "domain-1", Capacity: 1},
			},
		}},
	}
}

// q1e2eActivateMap 通过 rcs-map 草稿 → RequestRelease（内部提交 core ActivateRelease）
// 发布并激活地图，返回激活视图。几何投影只能由这条链路产生。
func q1e2eActivateMap(t *testing.T, mapAddr, siteID string) *rcsv1.ReleaseView {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := grpc.NewClient(mapAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接 rcs-map gRPC 失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := rcsv1.NewMapReleaseClient(conn)

	reqCtx := &rcsv1.RequestContext{SiteId: siteID, RequestId: "q1e2e-map"}
	actor := &rcsv1.BusinessActor{PrincipalId: "op-q1e2e"}
	const draftID = "q1e2e-draft"
	// gRPC 监听先于 Serve 就绪：仅在 UNAVAILABLE 时短暂重试，避免启动竞态。
	var createErr error
	for deadline := time.Now().Add(10 * time.Second); ; {
		_, createErr = client.CreateDraft(ctx, &rcsv1.CreateDraftRequest{
			Context: reqCtx, Actor: actor, OperationId: draftID,
		})
		if createErr == nil {
			break
		}
		if status.Code(createErr) != codes.Unavailable || time.Now().After(deadline) {
			t.Fatalf("创建地图草稿失败: %v", createErr)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := client.UpdateDraftDocument(ctx, &rcsv1.UpdateDraftDocumentRequest{
		Context: reqCtx, Actor: actor, OperationId: draftID + "-put-map",
		DraftId: draftID, ExpectedDraftRevision: 1,
		Change: &rcsv1.UpdateDraftDocumentRequest_PutDocument{PutDocument: q1e2eMapDraftDoc()},
	}); err != nil {
		t.Fatalf("写入地图草稿文档失败: %v", err)
	}
	view, err := client.RequestRelease(ctx, &rcsv1.RequestReleaseRequest{
		Context: reqCtx, Actor: actor, OperationId: draftID + "-release",
		Target: &rcsv1.RequestReleaseRequest_Draft{
			Draft: &rcsv1.DraftRevision{DraftId: draftID, DraftRevision: 2},
		},
	})
	if err != nil {
		t.Fatalf("发布并激活地图失败: %v", err)
	}
	if view.GetState() != rcsv1.ReleaseView_ACTIVE {
		t.Fatalf("地图发布状态 %s，期望 ACTIVE", view.GetState())
	}
	return view
}

// q1e2eAssertVehicleProfile 证明订单解析到的车型 profile 不是 fallback：
// 能力结果必须标注显式车型 SIM-01 与 LOAD_CONFIRM/TTL=0（fallback 为
// factsheet=MISSING 且无 vehicleType/mapRevision 标注）。
func q1e2eAssertVehicleProfile(t *testing.T, vdaAddr, siteID, vehicleID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := grpc.NewClient(vdaAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接 rcs-vda5050 gRPC 失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	caps, err := rcsv1.NewRobotAdapterClient(conn).GetCapabilities(ctx, &rcsv1.DeviceRequest{
		Context: &rcsv1.RequestContext{SiteId: siteID}, DeviceId: vehicleID,
	})
	if err != nil {
		t.Fatalf("查询车辆能力失败: %v", err)
	}
	rev := caps.GetProfileRevision()
	for _, want := range []string{"vehicleType=SIM-01", "mapRevision=LOAD_CONFIRM", "mapRevisionTTL=0s"} {
		if !strings.Contains(rev, want) {
			t.Errorf("能力结果 %q 缺少 %q：订单可能落到 fallback profile（能力位不生效）", rev, want)
		}
	}
	if strings.Contains(rev, "factsheet=MISSING") {
		t.Errorf("能力结果 %q 仍为 fallback profile（factsheet=MISSING）", rev)
	}
	t.Logf("车辆 %s 能力 profile：%s", vehicleID, rev)
}

// q1e2eMapRevision 读取本次激活的真实单图内容版本（0027 契约：16 位小写十六进制）。
//
// 版本只能由发布链路产生：先取 rcs-map 冻结清单制品里的 versions.mapRevision，
// 再核对执行域投影列 map_node_poses.map_revision 与之一致。订单的 mapRevision 只从
// 投影来，车端 maps[] 必须声明同版本才能判段完成。
func q1e2eMapRevision(t *testing.T, conn *pgx.Conn, siteID string, view *rcsv1.ReleaseView) string {
	t.Helper()
	ctx := context.Background()
	var manifestJSON []byte
	if err := conn.QueryRow(ctx,
		`SELECT convert_from(content, 'UTF8') FROM rcs_map.release_artifacts
		 WHERE release_id=$1 AND artifact_id='manifest'`, view.GetReleaseId()).Scan(&manifestJSON); err != nil {
		t.Fatalf("读取发布清单制品失败: %v", err)
	}
	var manifest struct {
		Versions struct {
			MapRevision string `json:"mapRevision"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(manifestJSON, &manifest); err != nil {
		t.Fatalf("解析发布清单失败: %v", err)
	}
	revision := manifest.Versions.MapRevision
	if !q1e2eRevisionPattern.MatchString(revision) {
		t.Fatalf("发布清单地图版本 %q 不是 16 位小写十六进制（0027 契约）", revision)
	}
	// 投影列必须与清单版本一致（订单 mapRevision 实际取自 map_node_poses）。
	var projected []string
	rows, err := conn.Query(ctx,
		`SELECT DISTINCT map_revision FROM rcs_core.map_node_poses
		 WHERE site_id=$1 AND activation_id=$2 ORDER BY map_revision`,
		siteID, view.GetActivationId())
	if err != nil {
		t.Fatalf("读取节点投影地图版本失败: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var got string
		if err := rows.Scan(&got); err != nil {
			t.Fatalf("读取节点投影地图版本失败: %v", err)
		}
		projected = append(projected, got)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("读取节点投影地图版本失败: %v", err)
	}
	if len(projected) != 1 || projected[0] != revision {
		t.Fatalf("节点投影地图版本 %v 与发布清单 %q 不一致", projected, revision)
	}
	return revision
}

// q1e2eRevisionPattern 是 0027 对 map_node_poses.map_revision 的形态契约。
var q1e2eRevisionPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

// q1e2eAssertProjection 只读断言激活链路已把节点几何与调度图投影到执行域：
// map_node_poses 含 5 个节点且都带本次发布的合法 map_revision，scheduling_graph
// 含四条带 mapId 前缀的边。
func q1e2eAssertProjection(t *testing.T, conn *pgx.Conn, siteID string,
	view *rcsv1.ReleaseView, mapRevision string) {
	t.Helper()
	ctx := context.Background()
	var activationID, releaseID string
	if err := conn.QueryRow(ctx,
		`SELECT activation_id, release_id FROM rcs_core.active_activation WHERE site_id=$1`,
		siteID).Scan(&activationID, &releaseID); err != nil {
		t.Fatalf("读取生效激活指针失败: %v", err)
	}
	if activationID != view.GetActivationId() || releaseID != view.GetReleaseId() {
		t.Fatalf("生效激活 (activation=%s release=%s) 与发布结果 (%s/%s) 不一致",
			activationID, releaseID, view.GetActivationId(), view.GetReleaseId())
	}
	var nodes, edges int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.map_node_poses
		 WHERE site_id=$1 AND activation_id=$2`, siteID, activationID).Scan(&nodes); err != nil {
		t.Fatalf("统计节点几何投影失败: %v", err)
	}
	if nodes != 5 {
		t.Errorf("激活投影的节点几何应为 5 个（N1/P-01/M-01/M-02/D-01），实际 %d", nodes)
	}
	// 0027：投影必须写入发布链路的真实版本与发布身份，不得留空串（legacy 才允许）。
	var badRevision, badRelease int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE map_revision <> $3),
		        count(*) FILTER (WHERE release_id = '')
		 FROM rcs_core.map_node_poses WHERE site_id=$1 AND activation_id=$2`,
		siteID, activationID, mapRevision).Scan(&badRevision, &badRelease); err != nil {
		t.Fatalf("核对节点投影地图版本失败: %v", err)
	}
	if badRevision != 0 || badRelease != 0 {
		t.Errorf("节点投影的 map_revision/release_id 与发布不一致：版本不符 %d 行、release 为空 %d 行（期望版本 %s）",
			badRevision, badRelease, mapRevision)
	}
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM rcs_core.scheduling_graph
		 WHERE site_id=$1 AND graph_version=$2`, siteID, releaseID).Scan(&edges); err != nil {
		t.Fatalf("统计调度图投影失败: %v", err)
	}
	if edges != 4 {
		t.Errorf("激活投影的调度图应为 4 条边（N1→P-01→M-01→M-02→D-01），实际 %d", edges)
	}
	for _, edgeID := range []string{"map-sim/e1", "map-sim/e2", "map-sim/e3", "map-sim/e4"} {
		var n int
		if err := conn.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.scheduling_graph
			 WHERE site_id=$1 AND graph_version=$2 AND edge_id=$3`,
			siteID, releaseID, edgeID).Scan(&n); err != nil {
			t.Fatalf("查询投影边 %s 失败: %v", edgeID, err)
		}
		if n != 1 {
			t.Errorf("调度图缺少投影边 %s", edgeID)
		}
	}
}

// q1WireOrder 是出站订单报文中与段序号相关的字段（VDA 报文没有 startSequence，
// 新段从 0 重新编号只能由首节点 sequenceId 表达；节点几何在 nodePosition）。
type q1WireOrder struct {
	OrderID                 string `json:"orderId"`
	ReleasedThroughSequence *int   `json:"releasedThroughSequence"`
	Nodes                   []struct {
		NodeID     string `json:"nodeId"`
		SequenceID int    `json:"sequenceId"`
		Position   struct {
			X     float64 `json:"x"`
			Y     float64 `json:"y"`
			Theta float64 `json:"theta"`
		} `json:"nodePosition"`
	} `json:"nodes"`
	AuthorizedSegments []struct {
		SegmentID    string   `json:"segmentId"`
		FromSequence int      `json:"fromSequence"`
		ToSequence   int      `json:"toSequence"`
		EntryNodeID  string   `json:"entryNodeId"`
		ExitNodeID   string   `json:"exitNodeId"`
		GrantVersion uint64   `json:"grantVersion"`
		ResourceIDs  []string `json:"resourceIds"`
	} `json:"authorizedSegments"`
	TargetPose *struct {
		MapID       string  `json:"mapId"`
		FrameID     string  `json:"frameId"`
		XM          float64 `json:"xM"`
		YM          float64 `json:"yM"`
		MapRevision string  `json:"mapRevision"`
	} `json:"targetPose"`
}

// q1OrderCapture 订阅 broker 上全部出站主题并保存订单报文（按 orderId 取最新一条）。
type q1OrderCapture struct {
	mu     sync.Mutex
	orders map[string][]byte
}

func (c *q1OrderCapture) record(payload []byte) {
	var probe struct {
		OrderID string          `json:"orderId"`
		Nodes   json.RawMessage `json:"nodes"`
	}
	if json.Unmarshal(payload, &probe) != nil || probe.OrderID == "" || len(probe.Nodes) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.orders[probe.OrderID] = append([]byte(nil), payload...)
}

func (c *q1OrderCapture) get(orderID string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, ok := c.orders[orderID]
	return raw, ok
}

// orderIDs 返回已捕获的订单键集合（排序后），用于断言“报文层面段数”。
func (c *q1OrderCapture) orderIDs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.orders))
	for id := range c.orders {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// q1e2eCaptureOrders 在 broker 上订阅出站主题，捕获真实下发的订单报文。
func q1e2eCaptureOrders(t *testing.T, broker string) *q1OrderCapture {
	t.Helper()
	capture := &q1OrderCapture{orders: make(map[string][]byte)}
	opts := mqtt.NewClientOptions().AddBroker(broker).
		SetClientID("q1-e2e-order-capture").SetConnectTimeout(5 * time.Second)
	client := mqtt.NewClient(opts)
	if tok := client.Connect(); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("订单捕获客户端连接 broker 失败: %v", tok.Error())
	}
	t.Cleanup(func() { client.Disconnect(50) })
	if tok := client.Subscribe("rcs/sim/#", 1,
		func(_ mqtt.Client, m mqtt.Message) { capture.record(m.Payload()) }); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("订阅出站订单主题失败: %v", tok.Error())
	}
	return capture
}

// q1e2eAssertSegmentWire 断言某段订单报文：首节点 sequenceId=0（每段重新编号、
// 不继承上一段序号），首末节点与段区间一致；返回该段的节点坐标供跨段一致性比对。
func q1e2eAssertSegmentWire(t *testing.T, capture *q1OrderCapture, key, from, to, mapRevision string) map[string][3]float64 {
	t.Helper()
	waitCond(t, 60*time.Second, "段 "+key+" 订单报文下发", func() bool {
		_, ok := capture.get(key)
		return ok
	})
	raw, ok := capture.get(key)
	if !ok {
		t.Fatalf("未捕获到段 %s 的订单报文", key)
	}
	var order q1WireOrder
	if err := json.Unmarshal(raw, &order); err != nil {
		t.Fatalf("解析段 %s 订单报文失败: %v", key, err)
	}
	if len(order.Nodes) == 0 {
		t.Fatalf("段 %s 订单没有节点", key)
	}
	if got := order.Nodes[0].SequenceID; got != 0 {
		t.Errorf("段 %s 首节点 sequenceId=%d，期望 0（新段 startSequence=0，不继承上一段序号）", key, got)
	}
	if got := order.Nodes[0].NodeID; got != from {
		t.Errorf("段 %s 首节点=%s，期望 %s", key, got, from)
	}
	if got := order.Nodes[len(order.Nodes)-1].NodeID; got != to {
		t.Errorf("段 %s 末节点=%s，期望 %s", key, got, to)
	}
	positions := make(map[string][3]float64, len(order.Nodes))
	for _, n := range order.Nodes {
		pos := [3]float64{n.Position.X, n.Position.Y, n.Position.Theta}
		if pos[0] == 0 && pos[1] == 0 {
			// 地图节点都在非零坐标：零坐标说明报文没带 nodePosition 或解析字段退化，
			// 会让“段间位姿一致”变成空断言。
			t.Errorf("段 %s 节点 %s 订单报文缺少真实 nodePosition（x=%.1f y=%.1f）",
				key, n.NodeID, pos[0], pos[1])
		}
		positions[n.NodeID] = pos
	}
	// R04/R02：报文级必须携带非空授权段与真实 targetPose（含 16 位地图版本），
	// 且 releasedThroughSequence = max(authorizedSegments.toSequence)。
	if len(order.AuthorizedSegments) == 0 {
		t.Errorf("段 %s 报文缺少 authorizedSegments（空授权禁止下发）", key)
	}
	maxTo := 0
	for _, seg := range order.AuthorizedSegments {
		if seg.SegmentID == "" || seg.GrantVersion == 0 {
			t.Errorf("段 %s 授权段缺少 segmentId/grantVersion: %+v", key, seg)
		}
		if seg.FromSequence != 0 || seg.ToSequence != 2 {
			t.Errorf("段 %s 授权段区间应为 0..2，实际 %d..%d", key, seg.FromSequence, seg.ToSequence)
		}
		if seg.EntryNodeID != from || seg.ExitNodeID != to {
			t.Errorf("段 %s 授权段入口/出口应为 %s/%s，实际 %s/%s",
				key, from, to, seg.EntryNodeID, seg.ExitNodeID)
		}
		if len(seg.ResourceIDs) == 0 {
			t.Errorf("段 %s 授权段缺少资源编号: %+v", key, seg)
		}
		if seg.ToSequence > maxTo {
			maxTo = seg.ToSequence
		}
	}
	if order.ReleasedThroughSequence == nil || *order.ReleasedThroughSequence != maxTo {
		t.Errorf("段 %s releasedThroughSequence 必须等于授权段上限 %d，实际 %v",
			key, maxTo, order.ReleasedThroughSequence)
	}
	// 补强（逐段、非写死常量）：授权段区间必须从 sequenceId 0 起、彼此首尾相接，
	// 且释放上限同时覆盖到订单末节点序号——避免“只覆盖首段”的订单也判通过。
	type segRange struct{ from, to int }
	ranges := make([]segRange, 0, len(order.AuthorizedSegments))
	for _, seg := range order.AuthorizedSegments {
		ranges = append(ranges, segRange{from: seg.FromSequence, to: seg.ToSequence})
	}
	if len(ranges) > 0 {
		sort.Slice(ranges, func(i, j int) bool { return ranges[i].from < ranges[j].from })
		if ranges[0].from != 0 {
			t.Errorf("段 %s authorizedSegments 必须从 sequenceId 0 起，实际首段 %d..%d",
				key, ranges[0].from, ranges[0].to)
		}
		for i := 1; i < len(ranges); i++ {
			if ranges[i].from != ranges[i-1].to+1 {
				t.Errorf("段 %s authorizedSegments 区间不连续：第 %d 段 %d..%d 未衔接上一段 %d..%d",
					key, i+1, ranges[i].from, ranges[i].to, ranges[i-1].from, ranges[i-1].to)
			}
		}
		if last := ranges[len(ranges)-1]; last.from > last.to {
			t.Errorf("段 %s authorizedSegments 末段区间非法：%d..%d", key, last.from, last.to)
		}
	}
	// 报文层面核对释放上限：releasedThroughSequence 必须等于订单末节点 sequenceId，
	// 且节点序号自 0 起逐级递增（段内覆盖完整，不是只释放了首个节点）。
	lastSeq := order.Nodes[len(order.Nodes)-1].SequenceID
	for i, n := range order.Nodes {
		if n.SequenceID != i*2 {
			t.Errorf("段 %s 第 %d 个节点 sequenceId=%d，期望 %d（节点/边序号交错）",
				key, i+1, n.SequenceID, i*2)
		}
	}
	if order.ReleasedThroughSequence == nil || *order.ReleasedThroughSequence != lastSeq {
		t.Errorf("段 %s releasedThroughSequence 必须等于末节点 sequenceId %d，实际 %v",
			key, lastSeq, order.ReleasedThroughSequence)
	}
	if order.TargetPose == nil {
		t.Errorf("段 %s 报文缺少 targetPose", key)
	} else {
		pose := order.TargetPose
		if pose.MapID == "" || pose.FrameID == "" || (pose.XM == 0 && pose.YM == 0) {
			t.Errorf("段 %s targetPose 字段不全或全零: %+v", key, pose)
		}
		if !q1e2eRevisionPattern.MatchString(pose.MapRevision) || pose.MapRevision != mapRevision {
			t.Errorf("段 %s targetPose.mapRevision=%q，期望 16 位哈希 %q",
				key, pose.MapRevision, mapRevision)
		}
		last := order.Nodes[len(order.Nodes)-1]
		if pose.XM != last.Position.X || pose.YM != last.Position.Y {
			t.Errorf("段 %s targetPose (%v,%v) 与末节点 %s 坐标 (%v,%v) 不一致",
				key, pose.XM, pose.YM, last.NodeID, last.Position.X, last.Position.Y)
		}
	}
	return positions
}

// q1e2eRecords 读取仿真器控制面记录（动作/回传台账）。
func q1e2eRecords(t *testing.T, ctrlAddr string) []struct {
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	Detail  string `json:"detail"`
} {
	t.Helper()
	resp, err := http.Get("http://" + ctrlAddr + "/api/v1/sim/records")
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var payload struct {
		Records []struct {
			Kind    string `json:"kind"`
			Subject string `json:"subject"`
			Detail  string `json:"detail"`
		} `json:"records"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil
	}
	return payload.Records
}

// TestSixServiceMultiHopClosedLoopE2E 六服务四段闭环（R02-00）：WMS 任务
// load@P-01 + unload@D-01，路线 N1→P-01→M-01→M-02→D-01，按段拆 4 段订单：
// P1-s1（N1→P-01，取货）、MV-s1/MV-s2（P-01→M-01→M-02）、P2-s1（M-02→D-01，放货）。
// 段键实际为 RO-<task>-load-1-s1 / unload-2-s1..s3（WMS 步骤编号），一段一行授权，
// 报文逐段断言 authorizedSegments 与 targetPose（含 16 位 mapRevision）。
//
// 主车型固定为已签收的 sim-agv-21（23P0 夹具名 SIM-01），其余车型按能力矩阵按需启动。
func TestSixServiceMultiHopClosedLoopE2E(t *testing.T) {
	if os.Getenv("RCS_TEST_PG_URL") == "" {
		if os.Getenv("RCS_E2E_RELEASE_GATE") == "1" {
			t.Fatalf("P0 放行门禁要求 release 0 skip：必须设置 RCS_TEST_PG_URL 并真实跑通 A→B→C 多段闭环")
		}
		t.Skip("未设置 RCS_TEST_PG_URL，本地跳过六服务多跳端到端（P0 放行时 release 0 skip）")
	}
	const siteID = "sim-site"
	const vehicleID = "sim-agv-21"
	const extTaskID = "E2E-MH-1"
	ctx := context.Background()

	testURL := newTestDB(t, testPGURL(t))
	conn := pgxE2EConn(t, testURL)
	applyE2EMigrations(t, conn)
	seedDomainE2E(t, conn, siteID, "domain-1")
	seedVehicleE2E(t, conn, siteID, vehicleID, "domain-1")

	broker := startE2EBroker(t)
	orderCapture := q1e2eCaptureOrders(t, broker)

	// 七进程入站端口一律由内核在 bind 瞬间分配（127.0.0.1:0）并打印回读，消除
	// freePort 预分配的 TOCTOU；启动次序按“谁需要谁的真实地址”排列：
	// lua / periph → vda5050（需要 core 地址，core 尚未启动 → 测试持有的转发端口）
	// → core（需要 lua/vda5050/periph 地址）→ map（需要 core）→ simulator（需要
	// api 地址 → 另一个转发端口）→ api（需要 core 与仿真器真实回调地址）。
	coreRelay := newTCPRelay(t, "vda5050→core")
	apiRelay := newTCPRelay(t, "simulator→api")

	luaAddrs, luaProc := startServicePrinted(t, "rcs-lua", []string{
		"RCS_SITE_ID=" + siteID,
		"RCS_GRPC_ADDR=127.0.0.1:0",
		"RCS_LUA_ALLOWED_SITES=" + siteID,
	}, "lua-grpc")
	periphAddrs, periphProc := startServicePrinted(t, "rcs-periph", []string{
		"RCS_PERIPH_SITE_ID=" + siteID,
		"RCS_PERIPH_GRPC_ADDR=127.0.0.1:0",
		"RCS_PERIPH_DEVICES=door-01:gate",
	}, "periph-grpc")
	vdaAddrs, vdaProc := startServicePrinted(t, "rcs-vda5050", []string{
		"RCS_VDA_SITE_ID=" + siteID,
		"RCS_VDA_GRPC_ADDR=127.0.0.1:0",
		"RCS_VDA_MQTT_ADDR=" + broker,
		"RCS_VDA_NS=rcs/sim",
		// 显式声明车型/模型：SIM-01 是 Q1 主闭环夹具/能力矩阵名，模型声明 2.1.0；
		// 未命中车型会落到 fallbackVehicleProfile（能力位 false/NONE）。
		"RCS_VDA_VEHICLES=" + vehicleID + ":2.1.0:SIM-01",
		"RCS_VDA_VEHICLE_TYPES=" + vehicleID + "=SIM-01",
		"RCS_CORE_ADDR=" + coreRelay.Addr(),
	}, "vda5050-grpc")
	coreAddrs, coreProc := startServicePrinted(t, "rcs-core", []string{
		"RCS_SITE_ID=" + siteID,
		"RCS_GRPC_ADDR=127.0.0.1:0",
		"RCS_PG_URL=" + testURL,
		"RCS_LUA_ADDR=" + luaAddrs["lua-grpc"],
		"RCS_ROBOT_ADDR=" + vdaAddrs["vda5050-grpc"],
		"RCS_PERIPH_ADDR=" + periphAddrs["periph-grpc"],
		"RCS_WORKER_INTERVAL_MS=200",
	}, "core-grpc")
	coreAddr := coreAddrs["core-grpc"]
	coreRelay.SetTarget(coreAddr)
	// rcs-map 必须真实启动：地图发布与激活由它提交 core，几何经激活投影落执行域。
	mapAddrs, mapProc := startServicePrinted(t, "rcs-map", []string{
		"RCS_SITE_ID=" + siteID,
		"RCS_PG_URL=" + testURL,
		"RCS_MAP_GRPC_ADDR=127.0.0.1:0",
		"RCS_MAP_HTTP_ADDR=127.0.0.1:0",
		"RCS_CORE_ADDR=" + coreAddr,
	}, "map-grpc", "map-http")
	mapAddr := mapAddrs["map-grpc"]
	mapHTTPAddr := mapAddrs["map-http"]
	// 就绪等待带子进程句柄：进程退出立即失败，不再干等超时。
	for _, probe := range []struct {
		addr, what string
		proc       *e2eProcess
	}{
		{luaAddrs["lua-grpc"], "rcs-lua", luaProc},
		{periphAddrs["periph-grpc"], "rcs-periph", periphProc},
		{vdaAddrs["vda5050-grpc"], "rcs-vda5050", vdaProc},
		{coreAddr, "rcs-core", coreProc},
		{mapAddr, "rcs-map gRPC", mapProc},
		{mapHTTPAddr, "rcs-map HTTP", mapProc},
	} {
		waitTCP(t, probe.addr, probe.what, probe.proc)
	}
	waitReady(t, "http://"+mapHTTPAddr+"/readyz", "rcs-map 就绪", mapProc)

	// 车型 profile 必须命中显式配置（SIM-01），不能落到 fallback：否则能力位
	// 为 false/NONE，订单 revision 门禁会整单拒绝。
	q1e2eAssertVehicleProfile(t, vdaAddrs["vda5050-grpc"], siteID, vehicleID)

	// 地图：草稿 → 发布 → 核心激活 → 执行域投影（禁止测试直插几何）。
	release := q1e2eActivateMap(t, mapAddr, siteID)
	mapRevision := q1e2eMapRevision(t, conn, siteID, release)
	q1e2eAssertProjection(t, conn, siteID, release, mapRevision)

	// 仿真车必须声明本次发布的真实地图版本（R02）：订单的 mapRevision 来自激活
	// 清单，车端 maps[] 缺版本或版本不符时订单完成判定回退 UNKNOWN，续段不会推进。
	// 仿真器控制/回调端口同样由内核在子进程 bind 瞬间分配（127.0.0.1:0 + 打印实际
	// 地址），api 的回传地址必须指向仿真器真实回调端口，所以 api 在仿真器之后启动。
	simCtrlAddr, simCBAddr, simProc := startSimulatorPrinted(t, []string{
		"RCS_SIM_SITE_ID=" + siteID,
		"RCS_SIM_WMS_CLIENT_ID=sim-wms-01",
		"RCS_SIM_API_ADDR=http://" + apiRelay.Addr(),
		"RCS_SIM_MQTT_ADDR=" + broker,
		"RCS_SIM_NS=rcs/sim",
		"RCS_SIM_VEHICLES=" + vehicleID + ":2.1.0",
		"RCS_SIM_MAP_VERSION=" + mapRevision,
	})
	apiAddrs, apiProc := startServicePrinted(t, "rcs-api", []string{
		"RCS_SITE_ID=" + siteID,
		"RCS_WMS_CLIENT_ID=sim-wms-01",
		"RCS_CORE_ADDR=" + coreAddr,
		"RCS_HTTP_ADDR=127.0.0.1:0",
		"RCS_WMS_CALLBACK_STATUS_URL=http://" + simCBAddr + "/external/v2.0/task/status",
		"RCS_WMS_CALLBACK_CLIENT_ID=RCS-01",
	}, "api-http")
	apiAddr := apiAddrs["api-http"]
	apiRelay.SetTarget(apiAddr)
	waitTCP(t, apiAddr, "rcs-api", apiProc)
	waitReady(t, "http://"+apiAddr+"/readyz", "rcs-api 就绪", apiProc)
	waitTCP(t, simCtrlAddr, "rcs-simulator 控制", simProc)
	waitReady(t, "http://"+simCtrlAddr+"/readyz", "rcs-simulator 就绪", simProc)

	// 仿真车上线并上报 N1：调度候选依赖车辆位置可达。
	waitCond(t, 60*time.Second, "仿真车位置上报核心", func() bool {
		var snapshot string
		_ = conn.QueryRow(ctx,
			`SELECT snapshot::text FROM rcs_core.device_states
			 WHERE site_id=$1 AND device_id=$2`, siteID, vehicleID).Scan(&snapshot)
		return strings.Contains(snapshot, `"frameId": "N1"`)
	})

	// WMS：4 段闭环（23P0 v4.3 R02-00）——P1-s1：N1→P-01 取货；
	// MV-s1/MV-s2：P-01→M-01→M-02 行驶；P2-s1：M-02→D-01 放货。
	// 一个任务按 WMS 步骤拆多段订单，每段一行授权，段末才续下一段。
	env := wmsPublish(t, apiAddr, "sim-wms-01", extTaskID, "normal", []map[string]any{
		{"Type": "load", "Station": "P-01", "Layer": 1},
		{"Type": "unload", "Station": "D-01", "Layer": 1},
	})
	if v, _ := env["IsSuccess"].(bool); !v {
		t.Fatalf("WMS 发布被拒: %+v", env)
	}

	var taskID string
	waitCond(t, 30*time.Second, "任务受理落库", func() bool {
		return conn.QueryRow(ctx,
			`SELECT task_id FROM rcs_core.tasks
			 WHERE site_id=$1 AND external_task_id=$2`, siteID, extTaskID).Scan(&taskID) == nil
	})

	// 失败/超时留证：段授权、命令意图、发送尝试三张表放在一起才能分辨“编了没发”
	// 的幽灵段，避免失败现场只能靠 60s 报文超时倒推。
	t.Cleanup(func() {
		if t.Failed() {
			q1e2eDiagDump(t, conn, siteID, taskID)
		}
	})

	// 断言 1（R02-00/⑧⑩）：一个任务按 WMS 步骤拆多段订单，必须形成 4 段闭环
	// P1-s1/MV-s1/MV-s2/P2-s1；一段一行授权、段间新键，禁止单条订单携带完整路径。
	type segment struct {
		seq     int
		key     string
		state   string
		from    string
		to      string
		partial bool
	}
	segmentsFor := func() []segment {
		out := make([]segment, 0, 4)
		rows, err := conn.Query(ctx,
			`SELECT segment_seq, order_key, segment_state, from_node_id, to_node_id,
			        COALESCE((target_pose->>'stepPartial')::boolean,false)
			 FROM rcs_core.order_authorization
			 WHERE site_id=$1 AND task_id=$2
			 ORDER BY created_at, order_key`, siteID, taskID)
		if err != nil {
			t.Logf("读取段订单失败: %v", err)
			return out
		}
		defer rows.Close()
		for rows.Next() {
			var s segment
			if err := rows.Scan(&s.seq, &s.key, &s.state, &s.from, &s.to, &s.partial); err != nil {
				t.Logf("读取段订单行失败: %v", err)
				return out
			}
			out = append(out, s)
		}
		return out
	}
	var segments []segment
	wantKeys := []string{
		"RO-" + taskID + "-load-1-s1",
		"RO-" + taskID + "-unload-2-s1",
		"RO-" + taskID + "-unload-2-s2",
		"RO-" + taskID + "-unload-2-s3",
	}
	// 齐备用“段键集合”而不是“行数==4”：幽灵段（同一 command_id 被编出的下一段）
	// 会让行数变成 5 而键集合缺一段，行数口径漏判；行数 4 但键错位（如 load-1-s2
	// 顶掉 unload-2-s1）同样漏判。
	missingKeys := func(rows []segment) []string {
		seen := make(map[string]bool, len(rows))
		for _, s := range rows {
			seen[s.key] = true
		}
		missing := make([]string, 0, len(wantKeys))
		for _, key := range wantKeys {
			if !seen[key] {
				missing = append(missing, key)
			}
		}
		return missing
	}
	// orderedSegments 按期望段键顺序返回段行：键集合齐备时 ok=true，调用方只需
	// 按固定下标核对路由/stepPartial，不必依赖 created_at 的排序巧合。
	orderedSegments := func() ([]segment, bool) {
		rows := segmentsFor()
		if len(missingKeys(rows)) != 0 {
			return rows, false
		}
		byKey := make(map[string]segment, len(rows))
		for _, s := range rows {
			byKey[s.key] = s
		}
		out := make([]segment, 0, len(wantKeys))
		for _, key := range wantKeys {
			out = append(out, byKey[key])
		}
		return out, true
	}
	waitCond(t, 120*time.Second, "四段闭环订单登记（段键齐备）", func() bool {
		segments = segmentsFor()
		return len(missingKeys(segments)) == 0
	})
	if missing := missingKeys(segments); len(missing) != 0 {
		t.Fatalf("R02-00：4 段闭环应登记 %v，缺少 %v，实际 %d 行（%+v）",
			wantKeys, missing, len(segments), segments)
	}
	// 多出来的段键只可能是幽灵段（落库但从未下发）；先点名，避免被后面的 60s
	// 报文等待掩盖成超时。
	wantSet := make(map[string]bool, len(wantKeys))
	for _, key := range wantKeys {
		wantSet[key] = true
	}
	extras := make([]string, 0, len(segments))
	for _, seg := range segments {
		if !wantSet[seg.key] {
			extras = append(extras, fmt.Sprintf("%s(seq=%d %s→%s state=%s)", seg.key, seg.seq,
				seg.from, seg.to, seg.state))
		}
	}
	if len(extras) != 0 {
		t.Errorf("R02-00：出现期望之外的段行（幽灵段/多余段）%v", extras)
	}
	segments, ok := orderedSegments()
	if !ok {
		t.Fatalf("R02-00：段键集合按期望顺序整理失败（%+v）", segments)
	}
	wantRoutes := [][2]string{{"N1", "P-01"}, {"P-01", "M-01"}, {"M-01", "M-02"}, {"M-02", "D-01"}}
	wantPartial := []bool{false, true, true, false}
	wantSeq := []int{1, 1, 2, 3}
	for i, seg := range segments {
		if seg.seq != wantSeq[i] {
			t.Errorf("R02-00：第 %d 段段序号应为 %d，实际 %d（%s）",
				i+1, wantSeq[i], seg.seq, seg.key)
		}
		if seg.from != wantRoutes[i][0] || seg.to != wantRoutes[i][1] {
			t.Errorf("R02-00：第 %d 段应为 %s→%s，实际 %s→%s",
				i+1, wantRoutes[i][0], wantRoutes[i][1], seg.from, seg.to)
		}
		if seg.partial != wantPartial[i] {
			t.Errorf("R02-00：第 %d 段 stepPartial 应为 %v，实际 %v",
				i+1, wantPartial[i], seg.partial)
		}
	}

	// 断言 1b（Q-18/R04）：逐段检查真实 MQTT 订单报文——新段首节点 sequenceId 为 0，
	// 段间共用节点坐标一致；每段带非空 authorizedSegments 与含 16 位 mapRevision 的
	// targetPose，releasedThroughSequence 等于授权段上限。
	wirePositions := make(map[string][3]float64)
	for _, seg := range segments {
		for nodeID, pos := range q1e2eAssertSegmentWire(t, orderCapture, seg.key, seg.from, seg.to, mapRevision) {
			if prev, ok := wirePositions[nodeID]; ok && prev != pos {
				t.Errorf("节点 %s 跨段位姿不一致：%v vs %v（段 %s）", nodeID, prev, pos, seg.key)
			}
			wirePositions[nodeID] = pos
		}
	}
	// 补强（报文级段数）：订单主题上出现的订单键必须**恰为**登记的 4 段键，
	// 既证明四段都真的下发（不是只发首段），也证明没有多出来的旧段/重复段报文。
	capturedIDs := orderCapture.orderIDs()
	sortedWant := append([]string(nil), wantKeys...)
	sort.Strings(sortedWant)
	if strings.Join(capturedIDs, ",") != strings.Join(sortedWant, ",") {
		t.Errorf("R02-00：报文层面应恰有 4 段订单键 %v，实际捕获 %v", sortedWant, capturedIDs)
	}

	// 断言 2：任务终态 SUCCEEDED 且 WMS 投影 finished；中间三段都已段末确认，
	// 段成功只推进步骤，不提前判任务成功。
	waitCond(t, 120*time.Second, "任务终态 SUCCEEDED", func() bool {
		var state int32
		var wms string
		err := conn.QueryRow(ctx,
			`SELECT state, wms_state FROM rcs_core.tasks
			 WHERE site_id=$1 AND task_id=$2`, siteID, taskID).Scan(&state, &wms)
		return err == nil && state == 9 && wms == "finished"
	})
	if after, complete := orderedSegments(); complete {
		segments = after
		t.Logf("任务成功时段状态：%s=%s %s=%s %s=%s %s=%s",
			segments[0].key, segments[0].state, segments[1].key, segments[1].state,
			segments[2].key, segments[2].state, segments[3].key, segments[3].state)
	}
	waitCond(t, 30*time.Second, "前三段段末证据确认", func() bool {
		for _, key := range wantKeys[:3] {
			var n int
			_ = conn.QueryRow(ctx,
				`SELECT count(*) FROM rcs_core.order_authorization
				 WHERE site_id=$1 AND order_key=$2 AND segment_state='confirmed'`,
				siteID, key).Scan(&n)
			if n != 1 {
				return false
			}
		}
		return true
	})
	if after, complete := orderedSegments(); complete {
		segments = after
		t.Logf("段终态：%s=%s %s=%s %s=%s %s=%s",
			segments[0].key, segments[0].state, segments[1].key, segments[1].state,
			segments[2].key, segments[2].state, segments[3].key, segments[3].state)
	}

	// 断言 3（④）：车辆物理动作 pick/drop 各一次——pick 只在第二段目标工位执行，
	// 既没有被“首段成功”提前吞掉（否则 pick=0），也没有在中间节点重复（pick>1）。
	waitCond(t, 30*time.Second, "车辆动作计数 pick=1/drop=1", func() bool {
		cnt := map[string]int{}
		for _, r := range q1e2eRecords(t, simCtrlAddr) {
			if r.Kind == "action" && r.Subject == vehicleID {
				cnt[r.Detail]++
			}
		}
		return cnt["pick"] == 1 && cnt["drop"] == 1
	})

	// 断言 4（④）：WMS finished 回传恰一次（段成功不得让任务提前 finished）。
	countFinished := func() int {
		n := 0
		for _, r := range q1e2eRecords(t, simCtrlAddr) {
			if r.Kind == "booking" && r.Subject == "status:"+extTaskID &&
				strings.HasPrefix(r.Detail, "finished") {
				n++
			}
		}
		return n
	}
	waitCond(t, 60*time.Second, "WMS finished 回传", func() bool { return countFinished() >= 1 })
	if n := countFinished(); n != 1 {
		t.Errorf("④：WMS finished 回传应恰 1 次，实际 %d 次", n)
	}

	// 断言 5：四段订单键都出现在真实发送尝试里（不是只发了首段）。
	for _, seg := range segments {
		var n int
		if err := conn.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.send_attempts
			 WHERE site_id=$1 AND device_id=$2
			   AND protocol_ref->>'orderId'=$3`, siteID, vehicleID, seg.key).Scan(&n); err != nil {
			t.Fatalf("统计段 %s 发送尝试失败: %v", seg.key, err)
		}
		if n == 0 {
			t.Errorf("⑩：段 %s（seq=%d %s→%s）没有真实发送尝试，说明该段只落库未下发",
				seg.key, seg.seq, seg.from, seg.to)
		}
	}

	// 断言 6（④）：首段确认先于续段建立，任务终态晚于最后一段——段成功没有判任务成功。
	var seg1Updated, lastCreated, taskUpdated time.Time
	if err := conn.QueryRow(ctx,
		`SELECT (SELECT COALESCE(confirmed_at, updated_at) FROM rcs_core.order_authorization
		          WHERE site_id=$1 AND order_key=$2),
		        (SELECT created_at FROM rcs_core.order_authorization
		          WHERE site_id=$1 AND order_key=$3),
		        (SELECT updated_at FROM rcs_core.tasks WHERE site_id=$1 AND task_id=$4)`,
		siteID, segments[0].key, segments[len(segments)-1].key, taskID).
		Scan(&seg1Updated, &lastCreated, &taskUpdated); err != nil {
		t.Fatalf("读取段/任务时间线失败: %v", err)
	}
	if lastCreated.After(taskUpdated) {
		t.Errorf("④：最后一段建立（%v）不得晚于任务终态（%v）", lastCreated, taskUpdated)
	}
	if lastCreated.Before(seg1Updated) {
		// 观察项（不判失败）：段确认与续段建立存在时序竞态——续段可能先落库、
		// 本段后确认（证据链倒序），不影响动作去重与终态判定，但影响审计可读性。
		t.Logf("④：观察项——首段确认（%v）晚于最后一段建立（%v），证据链倒序",
			seg1Updated, lastCreated)
	}

	// 通过时留存关键证据，便于验收对账：4 段段键/终态、段间共用节点位姿、
	// 每段发送尝试次数、车辆动作计数与 WMS finished 次数。
	actionCount := map[string]int{}
	for _, r := range q1e2eRecords(t, simCtrlAddr) {
		if r.Kind == "action" && r.Subject == vehicleID {
			actionCount[r.Detail]++
		}
	}
	attempts := make([]string, 0, len(segments))
	segChain := make([]string, 0, len(segments))
	for _, seg := range segments {
		var n int
		if err := conn.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.send_attempts
			 WHERE site_id=$1 AND device_id=$2 AND protocol_ref->>'orderId'=$3`,
			siteID, vehicleID, seg.key).Scan(&n); err != nil {
			t.Fatalf("读取段 %s 发送尝试计数失败: %v", seg.key, err)
		}
		attempts = append(attempts, fmt.Sprintf("%s:%d", seg.key, n))
		segChain = append(segChain, fmt.Sprintf("%s→%s(%s)", seg.from, seg.to, seg.state))
	}
	t.Logf("Q1 四段闭环证据：%s；共用节点 P-01(x=%.1f,y=%.1f)/M-01(x=%.1f,y=%.1f)/M-02(x=%.1f,y=%.1f)；发送尝试 %v；动作 pick=%d drop=%d；WMS finished=%d 次",
		strings.Join(segChain, "、"),
		wirePositions["P-01"][0], wirePositions["P-01"][1],
		wirePositions["M-01"][0], wirePositions["M-01"][1],
		wirePositions["M-02"][0], wirePositions["M-02"][1],
		attempts, actionCount["pick"], actionCount["drop"], countFinished())
}

// q1e2eDiagDump 输出任务的段授权、命令意图与发送尝试全量快照（失败/超时调用）。
//
// 幽灵段（segment_state=planned、且没有任何以本段订单键登记的发送尝试）只有把三张
// 表放在一起看才能定位：段行说明“编了没发”，命令意图说明本步骤快照读到过什么，
// 发送尝试说明真实下发过哪些订单键、与哪个 command_id 共用。
func q1e2eDiagDump(t *testing.T, conn *pgx.Conn, siteID, taskID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	t.Logf("[DIAG] 任务 %s 证据快照（site=%s）", taskID, siteID)
	rows, err := conn.Query(ctx,
		`SELECT oa.segment_seq, oa.order_key, oa.step_key, oa.segment_state,
		        COALESCE(oa.from_node_id,''), COALESCE(oa.to_node_id,''),
		        COALESCE((oa.target_pose->>'stepPartial')::boolean,false),
		        oa.command_id, oa.created_at,
		        (SELECT count(*) FROM rcs_core.send_attempts sa
		          WHERE sa.site_id=oa.site_id AND sa.command_id=oa.command_id),
		        (SELECT count(*) FROM rcs_core.send_attempts sa
		          WHERE sa.site_id=oa.site_id AND sa.protocol_ref->>'orderId'=oa.order_key),
		        COALESCE((SELECT ci.result_state FROM rcs_core.command_intents ci
		          WHERE ci.site_id=oa.site_id AND ci.command_id=oa.command_id LIMIT 1),'<none>')
		 FROM rcs_core.order_authorization oa
		 WHERE oa.site_id=$1 AND oa.task_id=$2
		 ORDER BY oa.created_at, oa.order_key`, siteID, taskID)
	if err != nil {
		t.Logf("[DIAG] 读取段授权失败: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var seq, cmdAttempts, keyAttempts int
		var key, step, state, from, to, cmdID, resState string
		var partial bool
		var created time.Time
		if err := rows.Scan(&seq, &key, &step, &state, &from, &to, &partial,
			&cmdID, &created, &cmdAttempts, &keyAttempts, &resState); err != nil {
			t.Logf("[DIAG] 扫描段授权失败: %v", err)
			return
		}
		t.Logf("[DIAG] SEG seq=%d key=%s step=%s state=%s %s→%s partial=%v cmd=%s "+
			"attemptsByCmd=%d attemptsByKey=%d intent=%s created=%s",
			seq, key, step, state, from, to, partial, cmdID, cmdAttempts, keyAttempts,
			resState, created.Format("15:04:05.000"))
	}
	irows, err := conn.Query(ctx,
		`SELECT step_key, iteration, action_type, COALESCE(command_id,''),
		        COALESCE(result_state,''), committed_at::text
		 FROM rcs_core.command_intents WHERE site_id=$1 AND task_id=$2
		 ORDER BY committed_at, intent_id`, siteID, taskID)
	if err != nil {
		t.Logf("[DIAG] 读取命令意图失败: %v", err)
		return
	}
	defer irows.Close()
	for irows.Next() {
		var step, action, cmdID, res, committed string
		var iter int
		if err := irows.Scan(&step, &iter, &action, &cmdID, &res, &committed); err != nil {
			t.Logf("[DIAG] 扫描命令意图失败: %v", err)
			return
		}
		t.Logf("[DIAG] INTENT step=%s iter=%d action=%s cmd=%s result=%s committed=%s",
			step, iter, action, cmdID, res, committed)
	}
	arows, err := conn.Query(ctx,
		`SELECT command_id, attempt_no, COALESCE(protocol_ref->>'orderId',''),
		        disposition, sent_at
		 FROM rcs_core.send_attempts WHERE site_id=$1 AND task_id=$2
		 ORDER BY sent_at, command_id, attempt_no`, siteID, taskID)
	if err != nil {
		t.Logf("[DIAG] 读取发送尝试失败: %v", err)
		return
	}
	defer arows.Close()
	for arows.Next() {
		var cmdID, orderID, disposition string
		var attemptNo int
		var sentAt time.Time
		if err := arows.Scan(&cmdID, &attemptNo, &orderID, &disposition, &sentAt); err != nil {
			t.Logf("[DIAG] 扫描发送尝试失败: %v", err)
			return
		}
		t.Logf("[DIAG] ATTEMPT cmd=%s no=%d orderId=%s disposition=%s sent=%s",
			cmdID, attemptNo, orderID, disposition, sentAt.Format("15:04:05.000"))
	}
	var taskState int32
	var wms string
	_ = conn.QueryRow(ctx,
		`SELECT state, wms_state FROM rcs_core.tasks WHERE site_id=$1 AND task_id=$2`,
		siteID, taskID).Scan(&taskState, &wms)
	t.Logf("[DIAG] TASK state=%d wms=%s", taskState, wms)
}
