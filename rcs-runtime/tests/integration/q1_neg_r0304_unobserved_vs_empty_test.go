package integration

// ACC-R03-04 负例（“未观测”与“观测为空”必须可区分，且两者都不得幽灵释放）。
// 本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R03-04、23Q0 §3.1（离开证据三要素）与不变量 I02/I03。
//
// 口径：
//   - 「未观测」（device_occupancy 从未有该资源的观测）与「空」（有观测但上报 clear，
//     即“无占用”）是两种不同证据状态：前者只能记“没有离开证据”，后者要区分来源是否
//     可信、是否新鲜、是否早于进入、授权版本是否够新；四类都不得当成离开证据；
//   - 未观测时电梯/通道类资源必须保持 UNKNOWN（或 OCCUPIED）冻结，容量水位不下降、
//     资源父行保持 RESERVED、不得出现幽灵 RELEASED 行；
//   - 保护原因码必须落库且两类互不相同（可对账的“区分码”），否则现场无法判断是
//     “设施没上报”还是“上报了空但不可信”。
//
// 失败信息区分两类：行为错（真的释放/降容量）与证据缺失（原因码/观测没落库，用例
// 空转通过）。

import (
	"context"
	"testing"
	"time"
)

// r0304ObsCase 是一类“非离开证据”观测场景。
type r0304ObsCase struct {
	name             string
	reservationState string // 预约初始状态（OCCUPIED / UNKNOWN）
	expectReason     string // 期望保护原因码
	unobserved       bool   // true 表示“从未上报”，不写入 device_occupancy
	occupancy        string // 上报的占用值（clear / unknown）
	source           string // 上报来源；空串表示来源不可识别
	obsAge           string // 观测时间相对进入时间的偏移（PostgreSQL interval）
	authVersion      int64  // 预约登记的授权版本（用于“版本落后”分支）
	obsVersion       int64  // 观测携带的授权版本
}

// r0304SeedObs 按场景写入（或故意不写入）设施实占观测。
func r0304SeedObs(t *testing.T, c r0304ObsCase, testURL, siteID, resourceID string) {
	t.Helper()
	if c.unobserved {
		// 不写 device_occupancy：模拟设施从未上报（与“上报为空”必须可区分）。
		if n := queryCount(t, testURL,
			`SELECT count(*) FROM rcs_core.device_occupancy
			 WHERE site_id=$1 AND physical_resource_id=$2`, siteID, resourceID); n != 0 {
			t.Fatalf("%s：用例前提不成立：未观测场景不得存在实占观测行（实际 %d 行）", c.name, n)
		}
		return
	}
	var source any
	if c.source != "" {
		source = c.source
	}
	if _, err := pgxMustConn(t, testURL).Exec(context.Background(),
		`INSERT INTO rcs_core.device_occupancy
		 (site_id, physical_resource_id, device_id, sensor_or_source_id, occupancy,
		  authorization_version, observed_at)
		 VALUES ($1,$2,'sensor-1',$3,$4,$5, now() - $6::interval)
		 ON CONFLICT (site_id, physical_resource_id) DO UPDATE
		 SET occupancy=$4, sensor_or_source_id=$3, authorization_version=$5,
		     observed_at = now() - $6::interval`,
		siteID, resourceID, source, c.occupancy, c.obsVersion, c.obsAge); err != nil {
		t.Fatalf("%s：写入实占观测失败: %v", c.name, err)
	}
}

// r0304RunObsCase 建立单个资源场景并触发终态结算，返回预约 ID 与库地址。
func r0304RunObsCase(t *testing.T, c r0304ObsCase, extID string) (string, string) {
	t.Helper()
	const siteID = "site-a"
	const resourceID = "RZ-R0304"
	store, _, testURL := startScheduler(t, siteID)
	ctx := context.Background()
	seedDomain(t, testURL, siteID, "dom-1")
	seedVehicle(t, testURL, siteID, "V-1", "dom-1", "AGV")
	seedResourceAuth(t, testURL, siteID, resourceID, 1, "cg-rz")
	// 父行预置 RESERVED：只有这样才能验证“非离开证据不得把父行改成 RELEASED”。
	if _, err := pgxMustConn(t, testURL).Exec(ctx,
		`UPDATE rcs_core.resource_authorizations SET state='RESERVED'
		 WHERE site_id=$1 AND physical_resource_id=$2`, siteID, resourceID); err != nil {
		t.Fatalf("%s：预置资源父行状态失败: %v", c.name, err)
	}

	taskID := r0304RunningTask(t, store, testURL, siteID, extID, "V-1")
	resID := seedReservation(t, testURL, siteID, "dom-1", resourceID, taskID, "V-1",
		c.reservationState, time.Now().Add(time.Hour), "N1")
	if c.authVersion > 0 {
		if _, err := pgxMustConn(t, testURL).Exec(ctx,
			`UPDATE rcs_core.resource_reservations SET authorization_version=$3
			 WHERE site_id=$1 AND reservation_id=$2`,
			siteID, resID, c.authVersion); err != nil {
			t.Fatalf("%s：预置预约授权版本失败: %v", c.name, err)
		}
	}
	r0304SeedObs(t, c, testURL, siteID, resourceID)

	if err := store.CompleteTaskExecution(ctx, siteID, taskID, true, "ACC-R03-04 "+c.name); err != nil {
		t.Fatalf("%s：终态收敛返回错误: %v", c.name, err)
	}
	return resID, testURL
}

// r0304ObsCases 是本用例覆盖的七类“非离开证据”场景。
func r0304ObsCases() []r0304ObsCase {
	return []r0304ObsCase{
		// 「未观测」：设施从未上报，只能记“没有离开证据”。
		{name: "未观测", reservationState: "OCCUPIED", expectReason: "NO_DEPARTURE_EVIDENCE",
			unobserved: true},
		// 「空」的四条分支：上报 clear，但不能作为离开证据。
		{name: "空但来源不可识别", reservationState: "OCCUPIED",
			expectReason: "OBSERVATION_UNTRUSTED", occupancy: "clear", obsAge: "1 minutes"},
		{name: "空但观测过期", reservationState: "OCCUPIED",
			expectReason: "OBSERVATION_STALE", occupancy: "clear", source: "sensor-rz",
			obsAge: "10 minutes"},
		{name: "空但早于进入", reservationState: "OCCUPIED",
			expectReason: "OBSERVATION_BEFORE_ENTRY", occupancy: "clear", source: "sensor-rz",
			obsAge: "2 minutes"},
		{name: "空但授权版本落后", reservationState: "OCCUPIED",
			expectReason: "AUTH_VERSION_STALE", occupancy: "clear", source: "sensor-rz",
			obsAge: "1 minutes", authVersion: 3, obsVersion: 1},
		// 「不明」：上报占用状态未知，也不得推成空。
		{name: "上报占用未知", reservationState: "OCCUPIED",
			expectReason: "OCCUPANCY_UNKNOWN", occupancy: "unknown", source: "sensor-rz",
			obsAge: "1 minutes"},
		// 电梯/通道类未知态：未观测时保持 UNKNOWN 冻结，不得被结算成 RELEASED。
		{name: "未知态未观测保持UNKNOWN", reservationState: "UNKNOWN",
			expectReason: "NO_DEPARTURE_EVIDENCE", unobserved: true},
	}
}

// TestQ1ACCR0304UnobservedVersusEmptyDistinguishable 逐场景验证“未观测 / 空 / 不明”
// 三类证据保持保护、原因码可区分、容量与父行不变，且没有幽灵释放行。
func TestQ1ACCR0304UnobservedVersusEmptyDistinguishable(t *testing.T) {
	const siteID = "site-a"
	const resourceID = "RZ-R0304"
	reasons := make(map[string]string)
	executed := 0
	for i, c := range r0304ObsCases() {
		c := c
		t.Run(c.name, func(t *testing.T) {
			// 子场景可能因夹具/嵌入式 PG 不可用整体跳过；跳过的场景不产生证据，
			// 不能让父级区分码断言拿空值判“证据缺失”。
			defer func() {
				if !t.Skipped() {
					executed++
				}
			}()
			resID, testURL := r0304RunObsCase(t, c, "EXT-R0304-VE-"+itoaR0304(i))

			// 行为：预约状态不得被结算改动（OCCUPIED / UNKNOWN 冻结）。
			if st := reservationStateOf(t, testURL, resID); st != c.reservationState {
				t.Errorf("行为错：%s 时预约必须保持 %s，实际 %q", c.name, c.reservationState, st)
			}
			// 行为：容量水位不得下降（第二台车可被误授权）。
			if n := activeReservationsOn(t, testURL, resourceID); n != 1 {
				t.Errorf("行为错：%s 时容量必须继续保持 1，实际 %d", c.name, n)
			}
			// 行为：资源父行不得被置 RELEASED。
			if st := r0304AuthState(t, testURL, siteID, resourceID); st != "RESERVED" {
				t.Errorf("行为错：%s 时资源父行必须保持 RESERVED，实际 %q", c.name, st)
			}
			// 行为：不得出现幽灵 RELEASED 行。
			if n := queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.resource_reservations
				 WHERE site_id=$1 AND physical_resource_id=$2 AND state='RELEASED'`,
				siteID, resourceID); n != 0 {
				t.Errorf("行为错：%s 时留下幽灵 RELEASED 行 %d 条", c.name, n)
			}
			// 证据：保护原因码必须落库（可对账）。
			reason := r0304ProtectionReason(t, testURL, resID)
			if reason != c.expectReason {
				t.Errorf("证据缺失：%s 的保护原因码应为 %q，实际 %q", c.name, c.expectReason, reason)
			}
			// 证据：保护起始时间必须落库（冻结不是“忘了写”，而是明确保护）。
			if n := queryCount(t, testURL,
				`SELECT count(*) FROM rcs_core.resource_reservations
				 WHERE reservation_id=$1 AND protected_since IS NOT NULL`, resID); n != 1 {
				t.Errorf("证据缺失：%s 未记录保护起始时间 protected_since", c.name)
			}
			reasons[c.name] = reason
		})
	}

	// 区分码：两类证据的原因码必须互不相同，否则现场无法区分“设施没上报”与
	// “上报了空但不可信”。
	// 一个场景都没跑（全部因夹具/嵌入式 PG 不可用而跳过）时没有证据可判：父级跟着
	// 跳过，而不是拿空原因码报“证据缺失”制造假失败（CI 偶发即此形态：FAIL 计时 0.00s）。
	if executed == 0 {
		t.Skip("全部子场景已跳过（夹具/嵌入式 PG 不可用），区分码断言无证据可判")
	}
	unobserved := reasons["未观测"]
	emptySet := map[string]bool{
		"OBSERVATION_UNTRUSTED": true, "OBSERVATION_STALE": true,
		"OBSERVATION_BEFORE_ENTRY": true, "AUTH_VERSION_STALE": true,
	}
	if unobserved == "" || emptySet[unobserved] {
		t.Errorf("证据缺失：未观测的原因码 %q 落在“空观测不可用”分支里，两类证据无法区分", unobserved)
	}
	for _, name := range []string{"空但来源不可识别", "空但观测过期", "空但早于进入", "空但授权版本落后"} {
		if reasons[name] == "" || reasons[name] == unobserved {
			t.Errorf("证据缺失：%s 的原因码 %q 与未观测相同/%q，两类证据无法区分",
				name, reasons[name], unobserved)
		}
	}
	if reasons["上报占用未知"] == unobserved || emptySet[reasons["上报占用未知"]] {
		t.Errorf("证据缺失：上报占用未知的原因码 %q 与未观测/空观测不可用混同",
			reasons["上报占用未知"])
	}
}

// itoaR0304 生成场景后缀（避免引入额外依赖）。
func itoaR0304(i int) string {
	if i < 10 {
		return string(rune('0' + i))
	}
	return string(rune('0'+i/10)) + string(rune('0'+i%10))
}
