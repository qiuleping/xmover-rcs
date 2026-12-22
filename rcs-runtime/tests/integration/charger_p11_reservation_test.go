package integration

// P-11 充电预约与准入集成用例：
//  1) 核心侧（真 PG）补电预约唯一性与共享功率配额：两车争同一桩只有一份预约，
//     配额耗尽后即使有空桩也拒绝，被拒请求不产生半份预约；
//  2) 驱动侧（真实 UDP 回环）白名单、禁用桩、未到位、非持有者与在途命令的零写守卫；
//  3) 核心 CheckCommandPermit 许可校验与驱动守卫的联动：许可被拒时适配端不得调用
//     驱动；许可通过但现场证据不足时驱动仍然零写（24 §2.4、§4.2、§11 P-11）。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph/charger"
)

// 充电桩命令帧（24 §4.1 冻结字节，作为独立于编解码实现的断言基准）。
var (
	chargerStartFrame = []byte{0x01, 0x05, 0x00, 0x04, 0x00, 0x01, 0xCB, 0x4D}
	chargerStopFrame  = []byte{0x01, 0x05, 0x00, 0x04, 0x00, 0x00, 0x0B, 0x8C}
	chargerQueryFrame = []byte{0x01, 0x01, 0x00, 0x01, 0x00, 0x0C, 0xCF, 0x6D}
)

// chargerAction 构造充电桩动作（vehicleId/sessionId 必填，车型用于白名单二次校验）。
func chargerAction(t *testing.T, actionType, vehicleID, sessionID, vehicleType string) *rcsv1.DeviceAction {
	t.Helper()
	params := map[string]any{"vehicleId": vehicleID, "sessionId": sessionID}
	if vehicleType != "" {
		params["vehicleType"] = vehicleType
	}
	return &rcsv1.DeviceAction{ActionType: actionType, Parameters: mustStruct(t, params)}
}

// resourceAuthOf 返回资源父行当前授权版本与容量（提交时须携带最新版本）。
func resourceAuthOf(t *testing.T, testURL, siteID, resourceID string) (uint64, int32) {
	t.Helper()
	var ver uint64
	var capacity int32
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT authorization_version, capacity_unit FROM rcs_core.resource_authorizations
		 WHERE site_id=$1 AND physical_resource_id=$2`, siteID, resourceID).
		Scan(&ver, &capacity); err != nil {
		t.Fatalf("读取资源父行 %s 失败: %v", resourceID, err)
	}
	return ver, capacity
}

// activeReservationsOf 统计某物理资源在有效期内的活跃预约数（容量水位口径）。
func activeReservationsOf(t *testing.T, testURL, siteID, resourceID string) int {
	t.Helper()
	var n int
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND physical_resource_id=$2
		   AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')`,
		siteID, resourceID).Scan(&n); err != nil {
		t.Fatalf("统计资源预约失败: %v", err)
	}
	return n
}

// reservationsOfVehicle 统计某车辆写入的预约数（验证被拒请求零业务行）。
func reservationsOfVehicle(t *testing.T, testURL, siteID, vehicleID string) int {
	t.Helper()
	var n int
	if err := pgxMustConn(t, testURL).QueryRow(context.Background(),
		`SELECT count(*) FROM rcs_core.resource_reservations
		 WHERE site_id=$1 AND vehicle_id=$2`, siteID, vehicleID).Scan(&n); err != nil {
		t.Fatalf("统计车辆预约失败: %v", err)
	}
	return n
}

// chargingGrant 构造补电预约的桩位/配额授予（携带当前授权版本与容量）。
func chargingGrant(t *testing.T, testURL, siteID, resourceID, conflictGroup string,
	capacityUnit int32) core.SegmentGrant {
	t.Helper()
	ver, capacity := resourceAuthOf(t, testURL, siteID, resourceID)
	now := time.Now().UTC()
	return core.SegmentGrant{
		ResourceID: resourceID, ConflictGroupID: conflictGroup,
		CapacityUnit: capacityUnit, WindowStart: now, WindowEnd: now.Add(10 * time.Minute),
		ExpectedAuthVersion: ver, ExpectedCapacity: capacity,
	}
}

// TestChargerP11CoreReservationAndPowerQuota 核心侧预约唯一与共享功率配额（真 PG）。
func TestChargerP11CoreReservationAndPowerQuota(t *testing.T) {
	ctx := context.Background()
	testURL := newTestDB(t, testPGURL(t))
	applyRealMigrations(t, pgxMustConn(t, testURL))
	st, err := core.NewStore(ctx, testURL)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	t.Cleanup(st.Close)

	const domainID = "dom-charge"
	seedDomain(t, testURL, chargerSite, domainID)
	seedVehicle(t, testURL, chargerSite, "AGV-1", domainID, "MT-1")
	seedVehicle(t, testURL, chargerSite, "AGV-2", domainID, "MT-1")
	seedVehicle(t, testURL, chargerSite, "AGV-3", domainID, "MT-1")
	seedVehicle(t, testURL, chargerSite, "AGV-4", domainID, "MT-1")

	// 三个桩各容量 1，共享同一供电配额（配额容量 2，单位与桩位一致）。
	for _, id := range []string{"res-charge-1", "res-charge-2", "res-charge-3"} {
		seedResourceAuth(t, testURL, chargerSite, id, 1, "cg-charge")
	}
	seedResourceAuth(t, testURL, chargerSite, "res-quota", 2, "cg-quota")
	seedCharger(t, testURL, chargerSite, "charge-01", "res-charge-1", []string{"MT-1"}, "res-quota")
	seedCharger(t, testURL, chargerSite, "charge-02", "res-charge-2", []string{"MT-1"}, "res-quota")
	seedCharger(t, testURL, chargerSite, "charge-03", "res-charge-3", []string{"MT-1"}, "res-quota")

	commit := func(vehicleID, chargerResource string) (*core.CommitResult, error) {
		now := time.Now().UTC()
		return st.CommitChargingReservation(ctx, &core.ChargingIntent{
			SiteID: chargerSite, DomainID: domainID, VehicleID: vehicleID,
			VehicleMode: int32(rcsv1.DeviceSnapshot_AUTOMATIC), VehicleObservedAt: now,
			Grants: []core.SegmentGrant{
				chargingGrant(t, testURL, chargerSite, chargerResource, "cg-charge", 1),
				chargingGrant(t, testURL, chargerSite, "res-quota", "cg-quota", 1),
			},
		})
	}

	// 1. AGV-1 取得 charge-01：桩位与配额各一份预约。
	res, err := commit("AGV-1", "res-charge-1")
	if err != nil {
		t.Fatalf("首车补电预约应成功: %v", err)
	}
	if len(res.ReservationIDs) != 2 {
		t.Fatalf("应写入桩位+配额两份预约，实际 %v", res.ReservationIDs)
	}

	// 2. AGV-2 争同一桩：容量冲突且不写入任何预约（预约唯一）。
	if _, err := commit("AGV-2", "res-charge-1"); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "CAPACITY_CONFLICT") {
		t.Fatalf("第二车争同桩应 CAPACITY_CONFLICT，实际 %v", err)
	}
	if n := reservationsOfVehicle(t, testURL, chargerSite, "AGV-2"); n != 0 {
		t.Fatalf("被拒车辆不得写入预约，实际 %d 份", n)
	}
	if n := activeReservationsOf(t, testURL, chargerSite, "res-charge-1"); n != 1 {
		t.Fatalf("桩位应只有一份预约，实际 %d", n)
	}

	// 3. 同车重复提交（携带最新授权版本）：核心不做预约回放，按容量拒绝且不产生第二份。
	if _, err := commit("AGV-1", "res-charge-1"); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "CAPACITY_CONFLICT") {
		t.Fatalf("同车重复预约应保持唯一（容量拒绝），实际 %v", err)
	}
	if n := activeReservationsOf(t, testURL, chargerSite, "res-charge-1"); n != 1 {
		t.Fatalf("重复预约后桩位仍应只有一份，实际 %d", n)
	}

	// 4. AGV-3 用另一空桩但共享配额：配额 2 尚未满，允许。
	if _, err := commit("AGV-3", "res-charge-2"); err != nil {
		t.Fatalf("配额未满时第二台桩应放行: %v", err)
	}

	// 5. AGV-4 使用第三台空桩：配额已 2/2，桩空闲也必须拒绝（功率配额不足）。
	if _, err := commit("AGV-4", "res-charge-3"); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "res-quota") {
		t.Fatalf("配额耗尽应拒绝并指出配额资源，实际 %v", err)
	}
	if n := reservationsOfVehicle(t, testURL, chargerSite, "AGV-4"); n != 0 {
		t.Fatalf("配额被拒不得写入预约，实际 %d 份", n)
	}
	if n := activeReservationsOf(t, testURL, chargerSite, "res-charge-3"); n != 0 {
		t.Fatalf("配额被拒不得占用空桩，实际 %d 份", n)
	}

	// 6. 快照投影：桩位容量水位与共享配额一致，供充电策略判定候选。
	snap, err := st.BuildSnapshot(ctx, chargerSite, nil)
	if err != nil {
		t.Fatalf("构建快照失败: %v", err)
	}
	ch := snap.Chargers["charge-01"]
	if ch == nil {
		t.Fatal("快照缺少充电桩 charge-01")
	}
	if ch.PowerQuotaID != "res-quota" || ch.PowerQuotaCapacity != 2 {
		t.Fatalf("桩视图应投影共享配额容量 2，实际 %q/%d", ch.PowerQuotaID, ch.PowerQuotaCapacity)
	}
	if ch.Capacity != 1 || ch.Used != 1 {
		t.Fatalf("桩位容量水位应为 1/1，实际 %d/%d", ch.Used, ch.Capacity)
	}
	if quota := snap.Resources["res-quota"]; quota == nil || quota.Used != 2 || quota.Capacity != 2 {
		t.Fatalf("共享配额水位应为 2/2，实际 %+v", quota)
	}
}

// TestChargerP11DriverReserveAndGuardsZeroWrite 驱动侧预约唯一、白名单、禁用桩与
// 未到位守卫：所有拒绝路径在任何网络写之前返回，桩替身收不到控制帧。
func TestChargerP11DriverReserveAndGuardsZeroWrite(t *testing.T) {
	stub := newUDPChargerStub(t)
	driver := newUDPChargerDriver(t, stub, func(cfg *charger.Config) {
		cfg.AllowedVehicleIDs = []string{"AGV-1", "AGV-2"}
		cfg.AllowedVehicleTypes = []string{"MT-1"}
	})

	// 无新鲜状态证据：拒绝启充且零写。
	if err := driver.Send("CMD-0", chargerAction(t, charger.ActionStart, "AGV-1", "S1", "MT-1")); !errors.Is(err, charger.ErrNoFreshStatus) {
		t.Fatalf("缺状态证据应 ErrNoFreshStatus，实际 %v", err)
	}
	stub.assertNoControl(t, 100*time.Millisecond)

	// 白名单外车辆预约直接拒绝。
	if err := driver.Reserve("AGV-9", "S9"); !errors.Is(err, charger.ErrVehicleNotAllowed) {
		t.Fatalf("白名单外车辆应 ErrVehicleNotAllowed，实际 %v", err)
	}
	// 同车同会话重复预约幂等；另一车争同一桩被拒（驱动侧预约唯一）。
	if err := driver.Reserve("AGV-1", "S1"); err != nil {
		t.Fatalf("首次预约应成功: %v", err)
	}
	if err := driver.Reserve("AGV-1", "S1"); err != nil {
		t.Fatalf("同车同会话重复预约应幂等: %v", err)
	}
	if err := driver.Reserve("AGV-2", "S2"); !errors.Is(err, charger.ErrOwnedByOther) {
		t.Fatalf("第二车预约同一桩应 ErrOwnedByOther，实际 %v", err)
	}
	// 非持有者停充：拒绝且零写（当前无在途物理动作，校验落在 owner 守卫）。
	if err := driver.Send("CMD-5", chargerAction(t, charger.ActionStop, "AGV-2", "S2", "MT-1")); !errors.Is(err, charger.ErrWrongOwner) {
		t.Fatalf("非持有者停充应 ErrWrongOwner，实际 %v", err)
	}
	stub.assertNoControl(t, 100*time.Millisecond)

	// 车型白名单不通过：零写。
	if err := driver.Send("CMD-1", chargerAction(t, charger.ActionStart, "AGV-1", "S1", "MT-9")); !errors.Is(err, charger.ErrVehicleNotAllowed) {
		t.Fatalf("车型白名单外应 ErrVehicleNotAllowed，实际 %v", err)
	}
	stub.assertNoControl(t, 100*time.Millisecond)

	// 未到位帧：在位位不成立时拒绝启充，零写。
	stub.send(t, chargerStatus(charger.Status{ActuatorHome: true}))
	waitChargerObs(t, driver, "未到位状态入库", func(o charger.Observation) bool {
		return o.Status != nil && !o.Status.RobotOnPlace
	})
	if err := driver.Send("CMD-2", chargerAction(t, charger.ActionStart, "AGV-1", "S1", "MT-1")); !errors.Is(err, charger.ErrNotOnPlace) {
		t.Fatalf("未到位应 ErrNotOnPlace，实际 %v", err)
	}
	stub.assertNoControl(t, 100*time.Millisecond)

	// 在位后合法启充：只写一帧 START，字节与 24 §4.1 一致。
	stub.send(t, chargerStatus(charger.Status{RobotOnPlace: true, ActuatorHome: true}))
	waitChargerObs(t, driver, "到位状态入库", func(o charger.Observation) bool {
		return o.Status != nil && o.Status.RobotOnPlace
	})
	if err := driver.Send("CMD-3", chargerAction(t, charger.ActionStart, "AGV-1", "S1", "MT-1")); err != nil {
		t.Fatalf("合法启充应成功: %v", err)
	}
	frame := stub.nextControl(t, time.Second)
	if string(frame) != string(chargerStartFrame) {
		t.Fatalf("启充帧不符：期望 % X，实际 % X", chargerStartFrame, frame)
	}

	// 同 commandId 同参数重发：幂等，不产生第二次物理动作。
	if err := driver.Send("CMD-3", chargerAction(t, charger.ActionStart, "AGV-1", "S1", "MT-1")); err != nil {
		t.Fatalf("同命令重发应幂等: %v", err)
	}
	stub.assertNoControl(t, 100*time.Millisecond)
	// 同 commandId 改参数：拒绝。
	if err := driver.Send("CMD-3", chargerAction(t, charger.ActionStart, "AGV-2", "S2", "MT-1")); !errors.Is(err, charger.ErrCommandConflict) {
		t.Fatalf("同命令改参应 ErrCommandConflict，实际 %v", err)
	}
	// 新 commandId 在启充证据未到时争抢：拒绝且零写。
	if err := driver.Send("CMD-4", chargerAction(t, charger.ActionStart, "AGV-1", "S1", "MT-1")); err == nil {
		t.Fatal("在途物理动作期间新命令应被拒绝")
	}
	stub.assertNoControl(t, 100*time.Millisecond)

	// 禁用桩：预约与启充都在写之前拒绝。
	disabledStub := newUDPChargerStub(t)
	disabled := newUDPChargerDriver(t, disabledStub, func(cfg *charger.Config) {
		cfg.Enabled = false
	})
	if err := disabled.Reserve("AGV-1", "S1"); !errors.Is(err, charger.ErrDeviceDisabled) {
		t.Fatalf("禁用桩预约应 ErrDeviceDisabled，实际 %v", err)
	}
	if err := disabled.Send("CMD-D", chargerAction(t, charger.ActionStart, "AGV-1", "S1", "MT-1")); !errors.Is(err, charger.ErrDeviceDisabled) {
		t.Fatalf("禁用桩启充应 ErrDeviceDisabled，实际 %v", err)
	}
	disabledStub.assertNoControl(t, 100*time.Millisecond)
}

// TestChargerP11PermitAndDriverGuardLinkage 许可校验与驱动守卫联动（真 PG + 真实 socket）：
// 适配端必须先取得核心许可，许可被拒时不得调用驱动；许可通过后仍由驱动按现场证据
// 做第二道守卫，现场证据不足时同样零写，只有两道都通过才产生一帧物理写。
func TestChargerP11PermitAndDriverGuardLinkage(t *testing.T) {
	ctx := context.Background()
	_, store, testURL := startCoreEvents(t, chargerSite)
	const deviceID = "charge-01"
	if _, err := store.StartDeviceSession(ctx, chargerSite, nil, deviceID, "conn-1",
		"charger.legacyUdp.v1", 0, "", ""); err != nil {
		t.Fatalf("登记设备会话失败: %v", err)
	}
	// 两个命令意图/发送尝试：CMD-P11 属于会话代次 1，CMD-P11B 属于切换后的代次 2。
	seedChargerCommandIntent(t, testURL, chargerSite, "CMD-P11", "start", deviceID)
	seedChargerSendAttempt(t, testURL, chargerSite, deviceID, "CMD-P11", 1, 1,
		time.Now().Add(time.Minute))
	seedChargerCommandIntent(t, testURL, chargerSite, "CMD-P11B", "start2", deviceID)
	seedChargerSendAttempt(t, testURL, chargerSite, deviceID, "CMD-P11B", 2, 1,
		time.Now().Add(time.Minute))
	seedChargerCommandIntent(t, testURL, chargerSite, "CMD-P11C", "start3", deviceID)
	seedChargerSendAttempt(t, testURL, chargerSite, deviceID, "CMD-P11C", 2, 1,
		time.Now().Add(-time.Minute)) // 许可已过期。

	stub := newUDPChargerStub(t)
	driver := newUDPChargerDriver(t, stub, nil)

	// 适配端发送路径：许可被拒时不调用驱动（零物理写）。
	sendWithPermit := func(commandID string, generation uint64, attempt uint32) error {
		if _, err := store.CheckCommandPermit(ctx, chargerSite, &rcsv1.CheckCommandPermitRequest{
			Context:   devCtx(chargerSite),
			Target:    &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: generation},
			CommandId: commandID, AttemptNo: attempt,
		}); err != nil {
			return err
		}
		return driver.Send(commandID, chargerAction(t, charger.ActionStart, "AGV-1", "S1", "MT-1"))
	}

	// 1. 新连接取得代次 2 后，旧代次的发送尝试不再许可（STALE_SESSION）。
	if _, err := store.StartDeviceSession(ctx, chargerSite, nil, deviceID, "conn-2",
		"charger.legacyUdp.v1", 1, "", ""); err != nil {
		t.Fatalf("切换设备会话失败: %v", err)
	}
	if err := sendWithPermit("CMD-P11", 2, 1); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "STALE_SESSION") {
		t.Fatalf("旧代次许可应 STALE_SESSION，实际 %v", err)
	}
	stub.assertNoControl(t, 150*time.Millisecond)

	// 2. 过期许可同样拒绝外发。
	if err := sendWithPermit("CMD-P11C", 2, 1); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "COMMAND_EXPIRED") {
		t.Fatalf("过期许可应 COMMAND_EXPIRED，实际 %v", err)
	}
	stub.assertNoControl(t, 150*time.Millisecond)

	// 3. 当前代次许可通过，但现场无新鲜证据：驱动守卫仍拒绝且零写。
	if _, err := store.CheckCommandPermit(ctx, chargerSite, &rcsv1.CheckCommandPermitRequest{
		Context:   devCtx(chargerSite),
		Target:    &rcsv1.DeviceSession{DeviceId: deviceID, SessionGeneration: 2},
		CommandId: "CMD-P11B", AttemptNo: 1,
	}); err != nil {
		t.Fatalf("当前代次应取得许可: %v", err)
	}
	if err := sendWithPermit("CMD-P11B", 2, 1); !errors.Is(err, charger.ErrNoFreshStatus) {
		t.Fatalf("许可通过但缺现场证据应 ErrNoFreshStatus，实际 %v", err)
	}
	stub.assertNoControl(t, 150*time.Millisecond)

	// 4. 现场到位后同一许可路径放行：恰好一帧 START。
	stub.send(t, chargerStatus(charger.Status{RobotOnPlace: true, ActuatorHome: true}))
	waitChargerObs(t, driver, "到位状态入库", func(o charger.Observation) bool {
		return o.Status != nil && o.Status.RobotOnPlace
	})
	if err := sendWithPermit("CMD-P11B", 2, 1); err != nil {
		t.Fatalf("许可与现场证据齐备应放行: %v", err)
	}
	frame := stub.nextControl(t, time.Second)
	if string(frame) != string(chargerStartFrame) {
		t.Fatalf("启充帧不符：期望 % X，实际 % X", chargerStartFrame, frame)
	}
}

// seedChargerCommandIntent 种下充电命令意图（绑定任务步骤与设备，供许可检查定位）。
func seedChargerCommandIntent(t *testing.T, testURL, siteID, commandID, stepKey, deviceID string) {
	t.Helper()
	ctx := context.Background()
	conn := pgxMustConn(t, testURL)
	taskID := "task-" + commandID
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.tasks
		 (task_id, site_id, source_id, external_task_id, state, priority_class,
		  request_digest, program)
		 VALUES ($1,$2,'test','ext-'||$1,1,1,'digest','[]'::jsonb)
		 ON CONFLICT (task_id) DO NOTHING`, taskID, siteID); err != nil {
		t.Fatalf("插入任务失败: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.command_intents
		 (intent_id, site_id, task_id, step_key, iteration, action_type, target_resource_id,
		  parameter_schema_id, parameters, state, command_id, device_id, session_generation)
		 VALUES ($1,$2,$3,$4,1,'charger.start','','rcs.charger.start.v1','{}'::jsonb,
		         'committed',$5,$6,1)`,
		"intent-"+commandID, siteID, taskID, stepKey, commandID, deviceID); err != nil {
		t.Fatalf("插入命令意图失败: %v", err)
	}
}

// seedChargerSendAttempt 种下发送尝试（会话代次、到期时间参与许可判定）。
func seedChargerSendAttempt(t *testing.T, testURL, siteID, deviceID, commandID string,
	generation int64, attemptNo int, expiresAt time.Time) {
	t.Helper()
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`INSERT INTO rcs_core.send_attempts
		 (attempt_id, site_id, device_id, session_generation, command_id, attempt_no,
		  protocol_ref, disposition, expires_at)
		 VALUES ($1,$2,$3,$4,$5,$6,'{}'::jsonb,'committed',$7)`,
		"attempt-"+commandID, siteID, deviceID, generation, commandID, attemptNo,
		expiresAt); err != nil {
		t.Fatalf("插入发送尝试失败: %v", err)
	}
}
