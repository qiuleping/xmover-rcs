package core

// MAP-009 S2：发布制品改为 protobuf 二进制后，执行域投影需同时接受二进制与存量 JSON。
// 本用例验证两种格式投影出一致的调度域/边/资源数据。

import (
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// projectionSampleDocument 构造最小地图文档（2 节点 1 边 + 冲突组 + 工位）。
func projectionSampleDocument() *rcsv1.DraftDocument {
	return &rcsv1.DraftDocument{
		DocumentId: "M1",
		Content: &rcsv1.DraftDocument_MapDocument{MapDocument: &rcsv1.MapDocument{
			MapId: "M1", FloorId: "F1", DomainId: "dom-1",
			Nodes: []*rcsv1.MapNode{
				{NodeId: "N1", Pose: &rcsv1.Pose{XM: 0, YM: 0}},
				{NodeId: "N2", Pose: &rcsv1.Pose{XM: 3, YM: 0}},
			},
			Edges: []*rcsv1.MapEdge{{
				EdgeId: "E1", FromNodeId: "N1", ToNodeId: "N2", LengthM: 3,
				ConflictGroupIds: []string{"CG1"},
			}},
			ConflictGroups: []*rcsv1.ConflictGroup{{
				ConflictGroupId: "CG1", PhysicalResourceId: "RES1",
				OwnerDomainId: "dom-1", Capacity: 1,
			}},
			ExternalStations: []*rcsv1.ExternalStationBinding{{
				ExternalStationCode: "ST1", StationPointId: "N1",
			}},
		}},
	}
}

// TestReleaseProjectionAcceptsBinaryAndJSON 验证二进制与存量 JSON 文档的投影一致。
func TestReleaseProjectionAcceptsBinaryAndJSON(t *testing.T) {
	doc := projectionSampleDocument()
	binary, err := proto.Marshal(doc)
	if err != nil {
		t.Fatalf("二进制编码失败: %v", err)
	}
	jsonRaw, err := protojson.Marshal(doc)
	if err != nil {
		t.Fatalf("JSON 编码失败: %v", err)
	}
	binProjection := newReleaseProjection()
	if err := binProjection.addDocument("M1", binary); err != nil {
		t.Fatalf("二进制投影失败: %v", err)
	}
	jsonProjection := newReleaseProjection()
	if err := jsonProjection.addDocument("M1", jsonRaw); err != nil {
		t.Fatalf("JSON 投影失败: %v", err)
	}
	if !binProjection.hasMap || !jsonProjection.hasMap {
		t.Fatal("两种格式都应识别为地图文档")
	}
	if len(binProjection.edges) != len(jsonProjection.edges) || len(binProjection.edges) != 1 {
		t.Fatalf("调度边数量不一致: 二进制 %d，JSON %d",
			len(binProjection.edges), len(jsonProjection.edges))
	}
	for id, edge := range binProjection.edges {
		other, ok := jsonProjection.edges[id]
		if !ok || edge != other {
			t.Fatalf("边 %s 投影不一致: %+v / %+v", id, edge, other)
		}
	}
	if len(binProjection.resources) != len(jsonProjection.resources) {
		t.Fatalf("资源数量不一致: %d/%d", len(binProjection.resources), len(jsonProjection.resources))
	}
	for id, res := range binProjection.resources {
		other, ok := jsonProjection.resources[id]
		if !ok || *res != *other {
			t.Fatalf("资源 %s 投影不一致", id)
		}
	}
	// 非法二进制应返回 INVALID_ARTIFACT，而不是静默忽略。
	if err := newReleaseProjection().addDocument("BROKEN", []byte{0xFF, 0xFF, 0xFF}); err == nil {
		t.Fatal("损坏的二进制制品应返回错误")
	}
}
