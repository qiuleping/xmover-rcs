package integration

// Q1 地图修订（mapRevision）契约用例（⑪：ACC-R02-S3／S5，ACC-R02-03 夹具）。
//
// 口径（23Q0 §11.5–11.8；23P0 v3/v4）：
//   - `mapRevision` 是**16 位小写十六进制内容哈希**（地图内容 SHA-256 前 16 位，`^[0-9a-f]{16}$`），
//     **不是数字序号**；夹具固定 `map-lab`=`a1b2c3d4e5f60718`、同图旧版=`0f1e2d3c4b5a6978`、
//     多地图站点第二张图=`b7c8d9e0f1a2b3c4`（保留 `releaseId` 与每图独立 hash）。
//   - 编单必须把 `map_node_poses.map_revision` 写进 `Pose.MapRevision`（`targetPose` 与每个节点位姿），
//     并随订单持久化到 `order_authorization.target_pose`；哈希按不透明字符串原样携带，
//     不解析、不比较大小、不推“下一版”。
//   - 单节点段（取货／卸货，S5）同样必须由已发布地图几何生成，禁裸 `actions` 报文。
//   - 车端 revision 的判定与 N/A／来源／TTL 证据在网关 `VehicleProfile` 与 `inferOrderState`
//     内完成，见 TestQ1VehicleProfileMapRevisionCapability；本文件只断言编单侧与能力契约。
//   - v4 口径：`mapRevisionSource` 统一 `LOAD_CONFIRM`（事件型证据，`TTL=0`——有效期到会话/
//     重启/地图切换）；factsheet `maps[].mapVersion` 本期顺延、仅预留，不作为入口；
//     会话重建/重启/地图切换后未重新确认视为不可信；`supportsMapRevision=false` 且订单
//     要求 revision 时必须在**下发前拒绝**并记能力码，不得以 `N/A` 放行。
//
// 基线：c417014／5000781 上均为红（编单不填 mapRevision），等后端新 tip 后复跑转绿；
// ⑨a／⑨b 仍按阻塞项处理（见 q1_contract_gaps_test.go）。

import (
	"context"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/vda5050/gateway"
)

// 地图内容哈希夹具（16 位小写十六进制；23P0 §0.6 固定值，禁止再写数字序号）。
const (
	q1mMapHashR5   = "a1b2c3d4e5f60718" // map-lab 当前激活版本（23P0 夹具 R5）
	q1mMapHashR4   = "0f1e2d3c4b5a6978" // map-lab 旧版（同 mapId、几何有差异）
	q1mMapHashLab2 = "b7c8d9e0f1a2b3c4" // 多地图站点第二张图（每图独立 hash）
)

// q1mMapHashRe 是地图修订的合法形状：16 位小写十六进制内容哈希。
var q1mMapHashRe = regexp.MustCompile(`^[0-9a-f]{16}$`)

// q1mEdge 是两跳以内路线的一条边（资源名与等待点按边命名，便于断言）。
type q1mEdge struct{ id, from, to, resource, waitPoint string }

// q1mSite 是一次用例的站点上下文（存储、适配器、库地址与任务）。
type q1mSite struct {
	store   *core.Store
	robot   *fakeRobotAdapter
	testURL string
	siteID  string
	taskID  string
}

// q1mStartSite 起站点与工作者：车辆在 startNode，目标工位 station，
// poses 为「节点 → 地图内容哈希」（同一激活版本的投影）。
func q1mStartSite(t *testing.T, extTaskID, station, startNode, mapID string,
	edges []q1mEdge, poses map[string]string) *q1mSite {
	t.Helper()
	const siteID = "site-a"
	store, sched, testURL := startScheduler(t, siteID)
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	for _, e := range edges {
		seedGraphEdge(t, testURL, siteID, e.id, e.from, e.to, 1.0, e.resource,
			"cg-"+e.id, e.waitPoint, 1)
		seedResourceAuth(t, testURL, siteID, e.resource, 1, "cg-"+e.id)
	}
	activationID := "act-" + extTaskID
	q1mSeedActivation(t, testURL, siteID, activationID)
	nodes := make([]string, 0, len(poses))
	for node := range poses {
		nodes = append(nodes, node)
	}
	sort.Strings(nodes)
	for i, node := range nodes {
		q1mSeedNodePoseRev(t, testURL, siteID, activationID, mapID, node, poses[node],
			float64(11*(i+1)), float64(22*(i+1)))
	}

	ledger := newActionLedger()
	robot := newFakeRobotAdapter(t, store, siteID, "V-1", "conn-v1", false, ledger)
	reportVehiclePose(t, store, siteID, "V-1", robot.generation, startNode, mapID, 11, 22)
	taskID := seedAssignedTask(t, store, testURL, siteID, extTaskID, station, "V-1")
	seedRobotIntent(t, testURL, siteID, taskID, "intent-"+extTaskID, "load-1",
		"robot.load", "", `{"station":"`+station+`"}`)

	luaClient := startLuaServer(t, []string{siteID})
	_, _ = runWorker(t, store, sched, core.WorkerConfig{
		SiteID: siteID, Interval: 20 * time.Millisecond, ResendAfter: 50 * time.Millisecond,
		Lua: luaClient, Robot: robot,
	})
	return &q1mSite{store: store, robot: robot, testURL: testURL, siteID: siteID, taskID: taskID}
}

// q1mWaitAnyOrder 等待该任务的第一条订单（不绑定订单键命名，聚焦地图修订断言）。
func q1mWaitAnyOrder(t *testing.T, robot *fakeRobotAdapter, timeout time.Duration) *rcsv1.RobotOrder {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		robot.mu.Lock()
		order := robot.lastOrder
		robot.mu.Unlock()
		if order != nil && order.GetRobotOrderKey() != "" {
			return order
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待订单下发超时（%v 内没有订单）", timeout)
	return nil
}

// q1mAssertOrderPoseRevision 断言订单的目标位姿与每个节点位姿都携带同一 16 位内容哈希，
// 且位姿字段齐备（mapId／frameId／xM／yM 非全零）。
func q1mAssertOrderPoseRevision(t *testing.T, order *rcsv1.RobotOrder, hash, scene string) {
	t.Helper()
	check := func(where string, pose *rcsv1.Pose) {
		got := pose.GetMapRevision()
		if !q1mMapHashRe.MatchString(got) {
			t.Errorf("%s：%s 的 mapRevision 必须是 16 位小写十六进制内容哈希（夹具 %s），实际 %q",
				scene, where, hash, got)
		} else if got != hash {
			t.Errorf("%s：%s 的 mapRevision 应为 %q（当前激活版本），实际 %q",
				scene, where, hash, got)
		}
		if pose.GetMapId() == "" || pose.GetFrameId() == "" ||
			(pose.GetXM() == 0 && pose.GetYM() == 0) {
			t.Errorf("%s：%s 位姿字段不全（mapId=%q frameId=%q xM=%v yM=%v）",
				scene, where, pose.GetMapId(), pose.GetFrameId(), pose.GetXM(), pose.GetYM())
		}
	}
	check("targetPose", order.GetTargetPose())
	for _, node := range order.GetNodes() {
		check("节点 "+node.GetNodeId(), node.GetPose())
	}
}

// q1mStoredTargetRevision 读取订单授权行持久化的期望地图修订（§11.5 要求随订单落库）。
func q1mStoredTargetRevision(t *testing.T, testURL, siteID, orderKey string) string {
	t.Helper()
	var rev string
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT COALESCE(target_pose->>'mapRevision','')
		 FROM rcs_core.order_authorization WHERE site_id=$1 AND order_key=$2`,
		siteID, orderKey).Scan(&rev); err != nil {
		t.Fatalf("读取订单持久化的 mapRevision 失败(%s): %v", orderKey, err)
	}
	return rev
}

// TestQ1OrderPoseCarriesMapRevision（ACC-R02-S3／S5 编单侧）：
// 两段续段与单节点段都必须携带 16 位内容哈希，并随订单落库；哈希按不透明字符串原样携带。
func TestQ1OrderPoseCarriesMapRevision(t *testing.T) {
	t.Run("two_hop_same_revision", func(t *testing.T) {
		site := q1mStartSite(t, "EXT-Q1R-HOP", "C", "A", "map-lab", []q1mEdge{
			{id: "E-A-B", from: "A", to: "B", resource: "R-AB", waitPoint: "B"},
			{id: "E-B-C", from: "B", to: "C", resource: "R-BC", waitPoint: "C"},
		}, map[string]string{"B": q1mMapHashR5, "C": q1mMapHashR5})

		first := q1mWaitAnyOrder(t, site.robot, 5*time.Second)
		q1mAssertOrderPoseRevision(t, first, q1mMapHashR5, "第一段")
		if got := q1mStoredTargetRevision(t, site.testURL, site.siteID,
			first.GetRobotOrderKey()); got != q1mMapHashR5 {
			t.Errorf("第一段订单应持久化期望地图修订 %q，实际 %q", q1mMapHashR5, got)
		}

		// 段末回证后续段仍必须使用同一版本哈希（不得跨版本混用旧版 R4）。
		attempt := q1mLatestAttempt(t, site.testURL, site.siteID, "V-1")
		reportVehiclePose(t, site.store, site.siteID, "V-1", site.robot.generation,
			"B", "map-lab", 33, 44)
		q1mReportSucceeded(t, site.robot, "V-1", attempt)
		second := q1mWaitOtherOrder(t, site.robot, first.GetRobotOrderKey(), 6*time.Second)
		q1mAssertOrderPoseRevision(t, second, q1mMapHashR5, "续段")
		if got := q1mStoredTargetRevision(t, site.testURL, site.siteID,
			second.GetRobotOrderKey()); got != q1mMapHashR5 {
			t.Errorf("续段订单应持久化期望地图修订 %q，实际 %q", q1mMapHashR5, got)
		}
	})

	t.Run("single_node_segment", func(t *testing.T) {
		// S5：取货在车辆当前节点，单节点段也必须由已发布地图几何生成。
		site := q1mStartSite(t, "EXT-Q1R-NODE", "B", "B", "map-lab", nil,
			map[string]string{"B": q1mMapHashR5})
		order := q1mWaitAnyOrder(t, site.robot, 5*time.Second)
		nodes := order.GetNodes()
		if len(nodes) != 1 || nodes[0].GetNodeId() != "B" {
			t.Fatalf("S5：单节点段应只有节点 B，实际 %v", orderNodeIDs(order))
		}
		if acts := nodes[0].GetActions(); len(acts) != 1 || acts[0].GetActionType() != "pick" {
			t.Errorf("S5：单节点段必须把业务动作挂在节点上（禁裸 actions 报文），实际 %d 个", len(acts))
		}
		q1mAssertOrderPoseRevision(t, order, q1mMapHashR5, "单节点段")
	})

	t.Run("hash_is_opaque", func(t *testing.T) {
		// §11.5：哈希是不透明内容标识，不做数值/字典序比较，也不推“下一版”——
		// 把“看起来更旧”的哈希作为当前激活版本时，编单必须原样携带。
		site := q1mStartSite(t, "EXT-Q1R-OPAQUE", "B", "A", "map-lab-2", []q1mEdge{
			{id: "E-A-B2", from: "A", to: "B", resource: "R-AB2", waitPoint: "B"},
		}, map[string]string{"B": q1mMapHashLab2})
		order := q1mWaitAnyOrder(t, site.robot, 5*time.Second)
		q1mAssertOrderPoseRevision(t, order, q1mMapHashLab2, "第二张图")
	})

	t.Run("older_looking_hash_still_carried", func(t *testing.T) {
		// 字典序更小（0f1e… < a1b2…）的哈希若正是当前激活版本，必须原样携带：
		// 一旦实现做了大小/序号比较，本子例就会把它改写成“下一版”。
		if !(q1mMapHashR4 < q1mMapHashR5) {
			t.Fatalf("夹具前提不成立：%q 应字典序小于 %q", q1mMapHashR4, q1mMapHashR5)
		}
		site := q1mStartSite(t, "EXT-Q1R-LOWER", "B", "A", "map-lab-3", []q1mEdge{
			{id: "E-A-B3", from: "A", to: "B", resource: "R-AB3", waitPoint: "B"},
		}, map[string]string{"B": q1mMapHashR4})
		order := q1mWaitAnyOrder(t, site.robot, 5*time.Second)
		q1mAssertOrderPoseRevision(t, order, q1mMapHashR4, "字典序更小的激活版本")
	})

	// 旧版哈希只用于负例（车端上报旧 version 不得判段成功），此处仅做形状自检，
	// 防止夹具被写成数字序号。
	if !q1mMapHashRe.MatchString(q1mMapHashR4) || q1mMapHashR4 == q1mMapHashR5 {
		t.Fatalf("旧版夹具必须是同图不同内容的 16 位哈希，实际 %q", q1mMapHashR4)
	}
}

// TestQ1VehicleProfileMapRevisionCapability（ACC-R02-03 能力证据）：
// 车端 revision 能力与来源必须落在 VehicleProfile：supportsMapRevision（bool）、
// mapRevisionSource（本期统一 LOAD_CONFIRM，事件型；factsheet 仅预留）、
// TTL（`TTL=0`：有效期到会话/重启/地图切换，不用 300s）；车端不上报 revision 时按 N/A
// 记录并保留 profile 证据，不得默认等于订单哈希，也不得据推断判段成功。
func TestQ1VehicleProfileMapRevisionCapability(t *testing.T) {
	typ := reflect.TypeOf(gateway.VehicleProfile{})

	supports, ok := typ.FieldByName("SupportsMapRevision")
	if !ok {
		t.Fatalf("ACC-R02-03：VehicleProfile 缺 SupportsMapRevision 能力位（车端不报 revision 时无法记 N/A + profile 证据）")
	}
	if supports.Type.Kind() != reflect.Bool {
		t.Errorf("ACC-R02-03：SupportsMapRevision 应为 bool，实际 %s", supports.Type)
	}

	source, ok := typ.FieldByName("MapRevisionSource")
	if !ok {
		t.Fatalf("ACC-R02-03：VehicleProfile 缺 MapRevisionSource（本期须统一 LOAD_CONFIRM 事件型来源，N/A/来源无法取证）")
	}
	if source.Type.Kind() != reflect.String {
		t.Errorf("ACC-R02-03：MapRevisionSource 应是来源枚举（字符串，本期取值 LOAD_CONFIRM），实际 %s",
			source.Type)
	}

	hasTTL := false
	for i := 0; i < typ.NumField(); i++ {
		name := strings.ToLower(typ.Field(i).Name)
		if strings.Contains(name, "maprevision") && strings.Contains(name, "ttl") {
			hasTTL = true
			break
		}
	}
	if !hasTTL {
		t.Errorf("ACC-R02-03：VehicleProfile 缺 mapRevision TTL（TTL=0 事件型：会话/重启/地图切换即失效）")
	}

	// 审计与行为要求（v4）：拒绝/未知时必须能定位 order_key、mapRevisionSource、TTL 判定
	// 时间与来源值；TTL=0 表示有效期到会话/重启/地图切换，不用 300s；factsheet 本期顺延。
	// 以下两条行为断言依赖后端提供能力注入口（GetCapabilities 的 mapRevisions/profile），
	// 待实现后补：①仅 mapId（N/A）判 UNKNOWN；②supportsMapRevision=false 且订单要求
	// revision 时下发前拒绝并记能力码，不得以 N/A 放行。
	t.Logf("ACC-R02-03 审计要求：不支持 revision 的车型记 N/A 并保留 profile 证据；" +
		"仅 mapId（无 revision）判 UNKNOWN；会话重建/重启/地图切换后未重新确认判 UNKNOWN；" +
		"mapRevisionSource 本期统一 LOAD_CONFIRM（事件型，TTL=0）；factsheet 仅预留")
}
