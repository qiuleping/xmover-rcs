package e2e

// ACC-R03-00（正例：离开证据成立后释放并可再授权）e2e 深度补齐。
// 本文件只补测试，不改业务实现，也不改动既有四段闭环用例文件。
//
// 断言依据：rcs-architecture/23P0验收断言清单R02-R05-R08.md ACC-R03-00；
// 安全不变量 I05（容量水位与授权版本单调）与 I09（释放证据可查）。
//
// 场景（真 PG + 六服务 + simulator，窄道 R-N1P01 容量 1）：
//   - 车辆 sim-agv-21 执行 load@P-01 任务，走完 N1→P-01；
//   - 末段成功后断言预约行完成 RESERVED→…→RELEASED、released_at 非空、
//     释放审计三列取值（released_by_evidence 属三要素，保护两列被清空）、
//     窄道活跃占用水位归零，且站点级授权父行 resource_authorizations.state
//     从占用态回到 RELEASED（容量可再授权）；
//   - 随后 sim-agv-22 请求同一窄道：必须拿到新授权（预约行 vehicle_id 为第二台车、
//     authorization_version 单调递增、授权父行被本次再授权重新持有——以“父行版本覆盖
//     该预约版本”为持久证据；采样时预约仍活跃还要求父行非 RELEASED 且 reserved_by 指向
//     本任务）并真实下发订单推进（send_attempts 可查）。
//
// 权威口径：
//   - 当前 schema 没有 resource_occupancy 表；站点级物理占用/保护的权威是
//     rcs_core.resource_authorizations.state（迁移 0001：OCCUPIED/UNKNOWN/FROZEN）；
//   - rcs_core.resource_reservations 是“任务级许可”，并承载释放审计三列
//     protection_reason / protected_since / released_by_evidence
//     （迁移 0025，纯 add-only，见 0025_occupancy_protection.sql）；
//   - 因此本条用 reservations.{state, released_at, released_by_evidence,
//     protection_reason, protected_since} + resource_authorizations.state 的组合断言：
//     许可按证据释放（审计三列取值自洽）+ 父行回到可再授权状态，才算“容量真的回来了”；
//   - 释放证据只有三要素：position-departed（可信位姿已到该段授权出口节点）/
//     occupancy=clear（设施上报空且新鲜、来源可信、授权版本不落后）/ never-entered
//     （从未放行）。releaseReservation 在释放语句里同写 state='RELEASED'、
//     released_at=now()、released_by_evidence，并清空 protection_reason/protected_since；
//     未获证据时只写 protection_reason（不释放）。
//   - “未获证据保持占用”与“非证据释放（超窗撤销，released_by_evidence IS NULL）”
//     两态由 tests/ha 的 TestQ1ACCR0300ReleaseEvidenceStates 覆盖：本 e2e 的六服务
//     闭环无法稳定造出“车辆离线/离开位姿未上报”和“超窗撤销”两条分支。
//
// P0 放行门禁：本用例与四段闭环同属 release 门禁套件，命名 TestSixService* 以便
// `-run 'TestSixService'` 一并执行；RCS_E2E_RELEASE_GATE=1 时缺真 PG 直接失败。

import (
	"context"
	"os"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// r0300SubmitTask 通过核心 SubmitTask 受理“指定车辆”的任务：请求车辆固化在
// 任务程序的 requestedVehicleId 上，调度只会在该车上派车（派车可复现）。
func r0300SubmitTask(t *testing.T, coreAddr, siteID, extID, vehicleID, station string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := grpc.NewClient(coreAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接 rcs-core gRPC 失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	rep, err := rcsv1.NewTaskControlClient(conn).SubmitTask(ctx, &rcsv1.SubmitTaskRequest{
		Context: &rcsv1.RequestContext{SiteId: siteID, RequestId: "r0300-" + extID},
		Actor:   &rcsv1.BusinessActor{PrincipalId: "wms-e2e"},
		Task: &rcsv1.TaskSpec{
			ExternalTaskId: extID,
			PriorityClass:  rcsv1.TaskPriorityClass_TASK_PRIORITY_NORMAL,
			Program: &rcsv1.TaskProgram{
				RequestedVehicleId: vehicleID,
				Actions: []*rcsv1.TaskAction{{
					Type: rcsv1.TaskAction_LOAD, ExternalStationCode: station, Layer: 1,
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("R03-00：受理任务 %s（车辆 %s）失败: %v", extID, vehicleID, err)
	}
	return rep.GetTask().GetTaskId()
}

// TestSixServiceReleaseReauthorizationE2E —— 释放 → 容量归零 → 第二台车再授权并推进。
func TestSixServiceReleaseReauthorizationE2E(t *testing.T) {
	if os.Getenv("RCS_TEST_PG_URL") == "" {
		if os.Getenv("RCS_E2E_RELEASE_GATE") == "1" {
			t.Fatalf("P0 放行门禁要求 release 0 skip：必须设置 RCS_TEST_PG_URL 并真实跑通释放与再授权")
		}
		t.Skip("未设置 RCS_TEST_PG_URL，本地跳过释放/再授权端到端（P0 放行时 release 0 skip）")
	}
	const siteID = "sim-site"
	const firstVehicle = "sim-agv-21"
	const secondVehicle = "sim-agv-22"
	ctx := context.Background()

	testURL := newTestDB(t, testPGURL(t))
	conn := pgxE2EConn(t, testURL)
	applyE2EMigrations(t, conn)
	seedDomainE2E(t, conn, siteID, "domain-1")
	seedVehicleE2E(t, conn, siteID, firstVehicle, "domain-1")
	seedVehicleE2E(t, conn, siteID, secondVehicle, "domain-1")

	broker := startE2EBroker(t)

	// 七进程入站端口由内核在 bind 瞬间分配（127.0.0.1:0）并打印回读；启动次序
	// 按“谁需要谁的真实地址”排列：lua / periph → vda5050（需要 core 地址，core
	// 尚未启动 → 测试持有的转发端口）→ core → map → simulator（需要 api 地址 →
	// 另一个转发端口）→ api（需要 core 与仿真器真实回调地址）。
	coreRelay := newTCPRelay(t, "vda5050→core")
	apiRelay := newTCPRelay(t, "simulator→api")

	luaAddrs, luaProc := startServicePrinted(t, "rcs-lua", []string{
		"RCS_SITE_ID=" + siteID, "RCS_GRPC_ADDR=127.0.0.1:0",
		"RCS_LUA_ALLOWED_SITES=" + siteID,
	}, "lua-grpc")
	periphAddrs, periphProc := startServicePrinted(t, "rcs-periph", []string{
		"RCS_PERIPH_SITE_ID=" + siteID, "RCS_PERIPH_GRPC_ADDR=127.0.0.1:0",
		"RCS_PERIPH_DEVICES=door-01:gate",
	}, "periph-grpc")
	vdaAddrs, vdaProc := startServicePrinted(t, "rcs-vda5050", []string{
		"RCS_VDA_SITE_ID=" + siteID, "RCS_VDA_GRPC_ADDR=127.0.0.1:0",
		"RCS_VDA_MQTT_ADDR=" + broker, "RCS_VDA_NS=rcs/sim",
		"RCS_VDA_VEHICLES=" + firstVehicle + ":2.1.0:SIM-01," + secondVehicle + ":2.1.0:SIM-01",
		"RCS_VDA_VEHICLE_TYPES=" + firstVehicle + "=SIM-01," + secondVehicle + "=SIM-01",
		"RCS_CORE_ADDR=" + coreRelay.Addr(),
	}, "vda5050-grpc")
	coreAddrs, coreProc := startServicePrinted(t, "rcs-core", []string{
		"RCS_SITE_ID=" + siteID, "RCS_GRPC_ADDR=127.0.0.1:0", "RCS_PG_URL=" + testURL,
		"RCS_LUA_ADDR=" + luaAddrs["lua-grpc"],
		"RCS_ROBOT_ADDR=" + vdaAddrs["vda5050-grpc"],
		"RCS_PERIPH_ADDR=" + periphAddrs["periph-grpc"],
		"RCS_WORKER_INTERVAL_MS=200",
	}, "core-grpc")
	coreAddr := coreAddrs["core-grpc"]
	coreRelay.SetTarget(coreAddr)
	mapAddrs, mapProc := startServicePrinted(t, "rcs-map", []string{
		"RCS_SITE_ID=" + siteID, "RCS_PG_URL=" + testURL,
		"RCS_MAP_GRPC_ADDR=127.0.0.1:0", "RCS_MAP_HTTP_ADDR=127.0.0.1:0",
		"RCS_CORE_ADDR=" + coreAddr,
	}, "map-grpc", "map-http")
	mapAddr := mapAddrs["map-grpc"]
	mapHTTPAddr := mapAddrs["map-http"]
	// 就绪等待带子进程句柄：进程退出立即失败，不再静默等满超时。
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

	// 地图几何只能经 rcs-map 发布链路产生（禁止测试直插几何）。
	release := q1e2eActivateMap(t, mapAddr, siteID)
	mapRevision := q1e2eMapRevision(t, conn, siteID, release)
	q1e2eAssertProjection(t, conn, siteID, release, mapRevision)

	// 仿真器控制/回调端口同样由内核在子进程 bind 瞬间分配（127.0.0.1:0 + 打印实际
	// 地址）；api 的回传地址必须指向真实回调端口，故 api 后启动。
	simCtrlAddr, simCBAddr, simProc := startSimulatorPrinted(t, []string{
		"RCS_SIM_SITE_ID=" + siteID, "RCS_SIM_WMS_CLIENT_ID=sim-wms-01",
		"RCS_SIM_API_ADDR=http://" + apiRelay.Addr(),
		"RCS_SIM_MQTT_ADDR=" + broker,
		"RCS_SIM_NS=rcs/sim",
		"RCS_SIM_VEHICLES=" + firstVehicle + ":2.1.0," + secondVehicle + ":2.1.0",
		"RCS_SIM_MAP_VERSION=" + mapRevision,
	})
	apiAddrs, apiProc := startServicePrinted(t, "rcs-api", []string{
		"RCS_SITE_ID=" + siteID, "RCS_WMS_CLIENT_ID=sim-wms-01",
		"RCS_CORE_ADDR=" + coreAddr, "RCS_HTTP_ADDR=127.0.0.1:0",
		"RCS_WMS_CALLBACK_STATUS_URL=http://" + simCBAddr + "/external/v2.0/task/status",
		"RCS_WMS_CALLBACK_CLIENT_ID=RCS-01",
	}, "api-http")
	apiAddr := apiAddrs["api-http"]
	apiRelay.SetTarget(apiAddr)
	waitTCP(t, apiAddr, "rcs-api", apiProc)
	waitReady(t, "http://"+apiAddr+"/readyz", "rcs-api 就绪", apiProc)
	waitTCP(t, simCtrlAddr, "rcs-simulator 控制", simProc)
	waitReady(t, "http://"+simCtrlAddr+"/readyz", "rcs-simulator 就绪", simProc)

	// 两台车都必须上线并上报位姿：订单编译要求起点带地图与真实坐标。
	for _, vehicleID := range []string{firstVehicle, secondVehicle} {
		vid := vehicleID
		waitCond(t, 60*time.Second, "仿真车 "+vid+" 上报核心", func() bool {
			var snapshot string
			_ = conn.QueryRow(ctx,
				`SELECT snapshot::text FROM rcs_core.device_states
				 WHERE site_id=$1 AND device_id=$2`, siteID, vid).Scan(&snapshot)
			return snapshot != ""
		})
	}

	// ---- 第一段：车辆 1 走 N1→P-01（窄道 R-N1P01 容量 1）----
	task1 := r0300SubmitTask(t, coreAddr, siteID, "E2E-R0300-1", firstVehicle, "P-01")
	waitCond(t, 120*time.Second, "第一任务终态 SUCCEEDED", func() bool {
		var state int32
		return conn.QueryRow(ctx,
			`SELECT state FROM rcs_core.tasks WHERE site_id=$1 AND task_id=$2`,
			siteID, task1).Scan(&state) == nil && state == 9
	})

	// 释放断言：预约行终态 RELEASED、released_at 非空，且释放审计三列自洽
	// （0025 add-only：released_by_evidence 属三要素之一，保护两列必须被清空）。
	type resRow struct {
		state            string
		releasedAt       *time.Time
		evidence         *string
		protectionReason *string
		protectedSince   *time.Time
		version          int64
		vehicle          string
	}
	firstRes := func() resRow {
		var r resRow
		if err := conn.QueryRow(ctx,
			`SELECT state, released_at, released_by_evidence, protection_reason,
			        protected_since, authorization_version, COALESCE(vehicle_id,'')
			 FROM rcs_core.resource_reservations
			 WHERE site_id=$1 AND task_id=$2 AND physical_resource_id='R-N1P01'
			 ORDER BY created_at LIMIT 1`, siteID, task1).
			Scan(&r.state, &r.releasedAt, &r.evidence, &r.protectionReason,
				&r.protectedSince, &r.version, &r.vehicle); err != nil {
			t.Fatalf("R03-00：读取第一任务预约行失败: %v", err)
		}
		return r
	}
	waitCond(t, 30*time.Second, "第一任务预约释放", func() bool {
		return firstRes().state == "RELEASED"
	})
	rc := firstRes()
	// 行为错：状态机没走到 RELEASED / 缺释放时刻 / 残留保护标记（与 RELEASED 自相矛盾）。
	if rc.state != "RELEASED" {
		t.Errorf("R03-00 行为错：离开证据成立后预约必须 RELEASED，实际 %q", rc.state)
	}
	if rc.releasedAt == nil {
		t.Errorf("R03-00 行为错：释放必须有 released_at（离开证据时间），实际为空")
	}
	if rc.protectionReason != nil {
		t.Errorf("R03-00 行为错：证据释放必须清空 protection_reason，"+
			"实际残留 %q（仍是保护态却写成 RELEASED）", *rc.protectionReason)
	}
	if rc.protectedSince != nil {
		t.Errorf("R03-00 行为错：证据释放必须清空 protected_since，"+
			"实际残留 %v（仍是保护态却写成 RELEASED）", *rc.protectedSince)
	}
	// 证据缺失：释放不可查（I09）——释放理由必须落 released_by_evidence。
	allowedEvidence := map[string]bool{
		"position-departed": true, "occupancy=clear": true, "never-entered": true,
	}
	switch {
	case rc.evidence == nil || *rc.evidence == "":
		t.Errorf("R03-00 证据缺失：RELEASED 行未记录 released_by_evidence" +
			"（释放理由不可查，I09）；期望取值属 {position-departed, occupancy=clear, never-entered}")
	case !allowedEvidence[*rc.evidence]:
		t.Errorf("R03-00 行为错：release 不由三要素之一成立，released_by_evidence=%q，"+
			"期望属 {position-departed, occupancy=clear, never-entered}", *rc.evidence)
	}
	if rc.vehicle != firstVehicle {
		t.Errorf("R03-00：预约行应归属第一台车 %s，实际 %q", firstVehicle, rc.vehicle)
	}
	// 容量归零：窄道不再有占用态预约行，后续可再授权。
	if n := queryCountE2E(t, conn,
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND physical_resource_id='R-N1P01'
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')`, siteID); n != 0 {
		t.Errorf("R03-00：窄道容量必须归零，实际仍有 %d 行占用", n)
	}

	// 站点级物理占用权威：授权父行必须随释放回到 RELEASED（cleanupAuthAfterRelease：
	// 无活跃预约且无实占时置 RELEASED 并递增授权版本），仅“预约行 RELEASED”不足以
	// 证明站点侧真的放开了窄道。
	type authRow struct {
		state      string
		version    int64
		reservedBy *string
	}
	authOf := func() authRow {
		var a authRow
		if err := conn.QueryRow(ctx,
			`SELECT state, authorization_version, reserved_by
			 FROM rcs_core.resource_authorizations
			 WHERE site_id=$1 AND physical_resource_id='R-N1P01'`, siteID).
			Scan(&a.state, &a.version, &a.reservedBy); err != nil {
			t.Fatalf("R03-00：读取窄道授权父行失败: %v", err)
		}
		return a
	}
	authAfterFirst := authRow{}
	waitCond(t, 30*time.Second, "窄道授权父行释放", func() bool {
		return authOf().state == "RELEASED"
	})
	authAfterFirst = authOf()
	if authAfterFirst.state != "RELEASED" {
		t.Errorf("R03-00：窄道授权父行释放后应为 RELEASED（站点级物理占用权威），实际 %q",
			authAfterFirst.state)
	}

	// ---- 第二段：车辆 2 请求同一窄道 ----
	task2 := r0300SubmitTask(t, coreAddr, siteID, "E2E-R0300-2", secondVehicle, "P-01")
	waitCond(t, 120*time.Second, "第二台车拿到授权并下发订单", func() bool {
		var n int
		_ = conn.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.send_attempts
			 WHERE site_id=$1 AND device_id=$2`, siteID, secondVehicle).Scan(&n)
		return n > 0
	})
	secondResOf := func() resRow {
		var r resRow
		if err := conn.QueryRow(ctx,
			`SELECT state, released_at, released_by_evidence, protection_reason,
			        protected_since, authorization_version, COALESCE(vehicle_id,'')
			 FROM rcs_core.resource_reservations
			 WHERE site_id=$1 AND task_id=$2 AND physical_resource_id='R-N1P01'
			 ORDER BY created_at DESC LIMIT 1`, siteID, task2).
			Scan(&r.state, &r.releasedAt, &r.evidence, &r.protectionReason,
				&r.protectedSince, &r.version, &r.vehicle); err != nil {
			return resRow{}
		}
		return r
	}
	// 下发订单前必须先落窄道预约：没有预约行就是“未取得授权”，直接给明确失败。
	if secondResOf().state == "" {
		t.Fatalf("R03-00：第二台车未登记窄道预约（未取得授权）")
	}
	// 再授权的持久证据（不采样瞬时状态）：
	//   - 本用例是“单段短程 + 站点动作”，真 PG 下第二任务下发后数百毫秒即可能收敛并
	//     按证据释放，父行随之回到 RELEASED。若断言“此刻父行仍是我方持有态”，会把
	//     “再授权已发生且已按证据释放”误判为“未再授权”——现场出现过的 60s 超时正是
	//     这个竞态（任务已收敛、释放证据已落库，只是父行不再处于 RESERVED）。
	//   - commit.go / order_segment.go 在同一事务里写预约版本与父行版本，父行状态取
	//     strongestState(authState,"RESERVED")（至少 RESERVED 并记 reserved_by），因此
	//     “父行版本 >= 该预约版本”即父行确实被本次再授权重新持有的持久证据：释放只会在
	//     此基础上再加 1，旧令牌始终失效。
	//   - 采样时预约仍活跃，则父行必须仍被本任务持有（非 RELEASED 且 reserved_by 指向
	//     本任务，这才是“容量真的被占住”）；预约已释放，则父行必须同步结算且释放证据合法。
	waitCond(t, 60*time.Second, "窄道再授权（父行版本覆盖第二台车预约版本）", func() bool {
		r := secondResOf()
		return r.version > rc.version && authOf().version >= r.version
	})
	secondRes := secondResOf()
	secondAuth := authOf()
	if secondRes.vehicle != secondVehicle {
		t.Errorf("R03-00：再授权预约必须归属第二台车 %s，实际 %q", secondVehicle, secondRes.vehicle)
	}
	if secondRes.version <= rc.version {
		t.Errorf("R03-00：再授权的授权版本必须单调递增（前 %d，现 %d）", rc.version, secondRes.version)
	}
	if secondAuth.version < secondRes.version {
		t.Errorf("R03-00 行为错：授权父行版本 %d 未覆盖第二台车预约版本 %d"+
			"（再授权只写了预约、没推进父行）", secondAuth.version, secondRes.version)
	}
	if secondAuth.version <= authAfterFirst.version {
		t.Errorf("R03-00：授权父行版本必须随再授权递增（释放后 %d，再授权 %d）",
			authAfterFirst.version, secondAuth.version)
	}
	activeStates := map[string]bool{
		"RESERVED": true, "ENTER_GRANTED": true, "OCCUPIED": true, "UNKNOWN": true,
	}
	if activeStates[secondRes.state] && secondRes.releasedAt == nil {
		if secondAuth.state == "RELEASED" {
			t.Errorf("R03-00 行为错：第二台车预约仍活跃（%s/版本 %d）却父行为 RELEASED"+
				"（容量可被再次放行，I05）", secondRes.state, secondRes.version)
		}
		if secondAuth.reservedBy == nil || *secondAuth.reservedBy != task2 {
			t.Errorf("R03-00 行为错：父行应记录第二台车的持有任务 %s，实际 %v",
				task2, secondAuth.reservedBy)
		}
	} else {
		switch secondAuth.state {
		case "RELEASED", "OCCUPIED", "UNKNOWN":
		default:
			t.Errorf("R03-00 行为错：第二台车预约已结算（%s），父行应同步结算，实际 %q",
				secondRes.state, secondAuth.state)
		}
		if secondRes.evidence != nil && !allowedEvidence[*secondRes.evidence] {
			t.Errorf("R03-00 行为错：第二任务释放证据 %q 不属三要素", *secondRes.evidence)
		}
	}
	// 第二台车必须真正推进：要么已到终态，要么在 RUNNING（已受理订单）。
	waitCond(t, 120*time.Second, "第二任务推进", func() bool {
		var state int32
		return conn.QueryRow(ctx,
			`SELECT state FROM rcs_core.tasks WHERE site_id=$1 AND task_id=$2`,
			siteID, task2).Scan(&state) == nil && (state == 5 || state == 9)
	})
	var secondState int32
	_ = conn.QueryRow(ctx,
		`SELECT state FROM rcs_core.tasks WHERE site_id=$1 AND task_id=$2`,
		siteID, task2).Scan(&secondState)
	evidenceText := "<nil>"
	if rc.evidence != nil {
		evidenceText = *rc.evidence
	}
	protectionText := "<nil>"
	if rc.protectionReason != nil {
		protectionText = *rc.protectionReason
	}
	secondEvidence := "<nil>"
	if secondRes.evidence != nil {
		secondEvidence = *secondRes.evidence
	}
	secondHolder := "<nil>"
	if secondAuth.reservedBy != nil {
		secondHolder = *secondAuth.reservedBy
	}
	t.Logf("R03-00 证据：第一任务预约 state=%s released_at=%v released_by_evidence=%s "+
		"protection_reason=%s protected_since=%v 版本=%d；"+
		"窄道授权父行 释放后=%s(版本 %d) 再授权后=%s(版本 %d reserved_by=%s)；"+
		"第二任务预约 state=%s 版本=%d 归属=%s 释放证据=%s 任务状态=%d",
		rc.state, rc.releasedAt, evidenceText,
		protectionText, rc.protectedSince, rc.version,
		authAfterFirst.state, authAfterFirst.version, secondAuth.state, secondAuth.version,
		secondHolder, secondRes.state, secondRes.version, secondRes.vehicle,
		secondEvidence, secondState)
}
