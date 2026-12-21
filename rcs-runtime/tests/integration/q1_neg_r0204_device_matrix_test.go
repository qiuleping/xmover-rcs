package integration

// ACC-R02-04（四设备能力矩阵）：同一订单/同一动作在四台并列设备上必须得到
// “能力拒绝”与“放行”两种不同结果，且拒绝侧零外发。
// 本文件只补测试，不改业务实现。
//
// 断言依据：23P0 验收断言清单 ACC-R02-04、23Q0 §11（车型能力只能来自已签收
// Factsheet，禁止从同族车型继承）与不变量 I07。
//
// 夹具与产品口径的对应关系（车型键取自 internal/vda5050/gateway/profile_data.go，
// 不使用实现方未登记的假车型名）：
//   - `SIM-01-A` / `SIM-01-B`：SIM-01 档，FactsheetStatus=CONFIRMED，pick 已签收 → 放行；
//   - `SIM-CE-1`：XQE201CE 档，FactsheetStatus=MISSING（产品口径“SIM-CE 未签收 pick”），
//     能力表只有 startCharging/finishResponse，取放货不得从 XQE201 继承 → 能力拒绝；
//   - `SIM-XS1-1`：XS1 档，FactsheetStatus=SUBMODEL_UNCONFIRMED（子型号 XS1-153/XS1-61
//     未定，无可继承 profile），能力表只有 startCharging/cancelOrder → 能力拒绝。
//
// 失败信息按两类区分，便于归因（禁止用放宽断言的方式“修绿”）：
//   - 「行为错」：未签收车型真的外发了报文/被放行，或已签收车型被误拒；
//   - 「证据缺失」：用例没走到能力判断点（能力矩阵读不到、拒绝码缺失、报文计数异常），
//     此时“零外发”属于空转通过，同样判失败。

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/vda5050"
)

// r0204MatrixVehicle 是能力矩阵中的一台设备（product 名称 + 网关车型键）。
type r0204MatrixVehicle struct {
	deviceID    string
	protocol    string
	vehicleType string
	topic       string
	expectAllow bool
}

// r0204MatrixVehicles 返回四设备矩阵：两台已签收并列 + 两台未签收（CE / XS1）。
func r0204MatrixVehicles() []r0204MatrixVehicle {
	return []r0204MatrixVehicle{
		{deviceID: "SIM-01-A", protocol: "2.1.0", vehicleType: "SIM-01",
			topic: "uagv/v2/LAB/SN-SIM-A/order", expectAllow: true},
		{deviceID: "SIM-01-B", protocol: "2.1.0", vehicleType: "SIM-01",
			topic: "uagv/v2/LAB/SN-SIM-B/order", expectAllow: true},
		{deviceID: "SIM-CE-1", protocol: "2.0.0", vehicleType: "XQE201CE",
			topic: "XQE/v2/EP/SN-CE-1/order", expectAllow: false},
		{deviceID: "SIM-XS1-1", protocol: "2.0.0", vehicleType: "XS1",
			topic: "XS1/v2/EP/SN-XS1-1/order", expectAllow: false},
	}
}

// r0204StartAdapter 以 profile 主题布局启动包含四台设备的适配器（车型固定显式声明）。
func r0204StartAdapter(t *testing.T, broker string,
	vehicles []r0204MatrixVehicle) rcsv1.RobotAdapterClient {
	t.Helper()
	cfg := vda5050.Config{
		SiteID: "site-a", MQTTAddr: broker, Namespace: "rcs/sim",
		StaleAfter: 30, TopicLayout: "profile",
	}
	serials := map[string]string{
		"SIM-01-A": "SN-SIM-A", "SIM-01-B": "SN-SIM-B",
		"SIM-CE-1": "SN-CE-1", "SIM-XS1-1": "SN-XS1-1",
	}
	for _, v := range vehicles {
		cfg.Vehicles = append(cfg.Vehicles, vda5050.VehicleConfig{
			ID: v.deviceID, Protocol: v.protocol, Model: strings.ToLower(v.vehicleType),
			VehicleType: v.vehicleType, SerialNumber: serials[v.deviceID],
			SupportsTypedOrder: true,
			TypedOrderFeatures: []string{"edge_actions", "reverse_actions", "order_actions"},
		})
	}
	svc := vda5050.NewServiceWithPermit(cfg,
		slog.New(slog.NewTextHandler(nopWriter{}, nil)), &fakePermit{})
	if err := svc.Start(context.Background(), broker); err != nil {
		t.Fatalf("适配器连接 broker 失败: %v", err)
	}
	t.Cleanup(svc.Stop)
	return bufconnRobotClient(t, svc)
}

// r0204PickCap 在能力矩阵里查 pick 动作；未登记（未签收）时 found=false。
func r0204PickCap(caps *rcsv1.DeviceCapabilities) (query, dedup, found bool) {
	for _, a := range caps.GetActions() {
		if a.GetActionType() == "pick" {
			return a.GetCanQueryResult(), a.GetCanDeduplicate(), true
		}
	}
	return false, false, false
}

// TestQ1ACCR0204FourDeviceCapabilityMatrix 覆盖四设备矩阵：同一订单/同一 pick 动作，
// 未签收车型能力拒绝且零外发，已签收车型放行且各发布一条。
func TestQ1ACCR0204FourDeviceCapabilityMatrix(t *testing.T) {
	ctx := context.Background()
	broker := startBroker(t)
	vehicles := r0204MatrixVehicles()
	client := r0204StartAdapter(t, broker, vehicles)

	collectors := make(map[string]*mqttCollector, len(vehicles))
	for _, v := range vehicles {
		collectors[v.deviceID] = vdaCollect(t, broker,
			"collect-r0204-"+v.deviceID, v.topic)
	}

	// 同一订单、同一动作：不声明 mapRevision，确保被验证的是“动作能力”而不是
	// 地图版本能力门禁（后者由 ACC-R02-03 单独覆盖）。
	allowSeen := 0
	rejectSeen := 0
	for _, v := range vehicles {
		v := v
		t.Run(v.deviceID, func(t *testing.T) {
			order := vgTypedOrder(t, "RK-R0204")
			order.MapRevision = ""
			rep, err := client.SendCommand(ctx,
				gatewayOrderReq("site-a", v.deviceID, "CMD-R0204-"+v.deviceID, order))

			if v.expectAllow {
				if err != nil {
					t.Fatalf("行为错：已签收车型 %s（%s）的 pick 应放行，实际被拒: %v",
						v.deviceID, v.vehicleType, err)
				}
				if got := rep.GetDisposition(); got != rcsv1.SendCommandReply_ATTEMPTED {
					t.Fatalf("行为错：已签收车型 %s 应 ATTEMPTED，实际 %v",
						v.deviceID, got)
				}
				if !waitFor(t, 5*time.Second, func() bool {
					return len(collectors[v.deviceID].messages()) >= 1
				}) {
					t.Fatalf("行为错：已签收车型 %s 未产生订单报文（放行判据不成立）", v.deviceID)
				}
				allowSeen++
				return
			}

			// 未签收车型：必须在编译期被能力门禁拒绝，且不返回 ATTEMPTED。
			if err == nil {
				t.Fatalf("行为错：未签收车型 %s（%s）的 pick 不得放行，实际 rep=%+v",
					v.deviceID, v.vehicleType, rep)
			}
			if got := status.Code(err); got != codes.InvalidArgument {
				t.Fatalf("行为错：未签收车型 %s 的 pick 应以能力拒绝（InvalidArgument）返回，"+
					"实际 %v（%v）", v.deviceID, got, err)
			}
			if !strings.Contains(err.Error(), "pick") {
				t.Fatalf("证据缺失：未签收车型 %s 的拒绝没有指向 pick 动作，实际 %v",
					v.deviceID, err)
			}
			rejectSeen++
		})
	}
	if allowSeen != 2 || rejectSeen != 2 {
		t.Fatalf("证据缺失：四设备矩阵未全部走到判断点（放行=%d 拒绝=%d，期望 2/2）"+
			"——零外发断言此时不成立", allowSeen, rejectSeen)
	}

	// 零外发：未签收车型窗口内必须一条报文都没有；已签收车型各一条（不串台）。
	for _, v := range vehicles {
		n := len(collectors[v.deviceID].messages())
		if v.expectAllow {
			if n != 1 {
				t.Errorf("行为错：已签收车型 %s 报文数 %d，期望 1", v.deviceID, n)
			}
			continue
		}
		if n != 0 {
			t.Errorf("行为错：未签收车型 %s 被拒后仍发布 %d 条订单报文，期望 0", v.deviceID, n)
		}
	}

	// 证据层：未签收车型的 pick 不得出现在能力矩阵里（能力只来自已签收 Factsheet，
	// 不得从同族继承），已签收车型必须可查询/可去重——证明“拒绝/放行”差异来自能力位。
	for _, v := range vehicles {
		caps, err := client.GetCapabilities(ctx, &rcsv1.DeviceRequest{
			Context: vdaDeviceCtx("site-a"), DeviceId: v.deviceID,
		})
		if err != nil {
			t.Fatalf("证据缺失：读取设备 %s 能力失败: %v", v.deviceID, err)
		}
		query, dedup, found := r0204PickCap(caps)
		if v.expectAllow {
			if !found || !query || !dedup {
				t.Errorf("证据缺失：已签收车型 %s 的 pick 应登记且可查询/可去重，"+
					"实际 found=%v query=%v dedup=%v（profile=%q）",
					v.deviceID, found, query, dedup, caps.GetProfileRevision())
			}
			continue
		}
		if found {
			t.Errorf("行为错：未签收车型 %s 的 pick 出现在能力矩阵里（query=%v dedup=%v），"+
				"能力被从同族车型继承", v.deviceID, query, dedup)
		}
		want := "factsheet=MISSING"
		if v.vehicleType == "XS1" {
			want = "factsheet=SUBMODEL_UNCONFIRMED"
		}
		if !strings.Contains(caps.GetProfileRevision(), want) {
			t.Errorf("证据缺失：设备 %s 未落到 %s 的车型档，ProfileRevision=%q",
				v.deviceID, want, caps.GetProfileRevision())
		}
	}
}
