package charger

// 驱动语义单测（P-11/P-13/P-14/P-15 的设备层判据）：所有拒绝路径必须零物理写，
// 同命令幂等、改参拒绝、单桩单未决动作，虚拟桩不产生实体帧。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// countingSender 是记录物理写的发送边界替身（零写断言依据）。
type countingSender struct {
	mu     sync.Mutex
	frames [][]byte
	err    error
}

// SendControl 记录一帧控制命令；err 非空时模拟发送失败（不记录）。
func (s *countingSender) SendControl(_ context.Context, frame []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.frames = append(s.frames, append([]byte(nil), frame...))
	return nil
}

// count 返回已记录的物理写数量。
func (s *countingSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.frames)
}

// last 返回最后一帧。
func (s *countingSender) last() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.frames) == 0 {
		return nil
	}
	return s.frames[len(s.frames)-1]
}

// mustStruct 构造动作参数。
func mustStruct(t *testing.T, m map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(m)
	if err != nil {
		t.Fatalf("构造参数失败: %v", err)
	}
	return s
}

// action 构造充电桩动作。
func action(t *testing.T, actionType, vehicleID, sessionID, vehicleType string) *rcsv1.DeviceAction {
	t.Helper()
	params := map[string]any{"vehicleId": vehicleID, "sessionId": sessionID}
	if vehicleType != "" {
		params["vehicleType"] = vehicleType
	}
	return &rcsv1.DeviceAction{
		ActionType:        actionType,
		ParameterSchemaId: "rcs." + actionType + ".v1",
		Parameters:        mustStruct(t, params),
	}
}

// touchConfig 返回一台实体桩配置（白名单两辆车、车型 FORK）。
func touchConfig() Config {
	return Config{
		SiteID: "site-01", DeviceID: "charge-01", Enabled: true,
		Transport: TransportUDP, ChargingType: ChargingTypeTouch,
		Endpoint: Endpoint{Host: "127.0.0.1", Port: 8091},
		Listen: &UDPListen{
			Host: "127.0.0.1", Port: 8092,
			AllowedSources: []Endpoint{{Host: "127.0.0.1", Port: 8091}},
		},
		AllowedVehicleIDs:   []string{"AGV-1", "AGV-2"},
		AllowedVehicleTypes: []string{"FORK"},
		DockPointID:         "DOCK-01", PowerGroupID: "power-01",
	}
}

// virtualConfig 返回一台虚拟桩配置（不建立 socket）。
func virtualConfig() Config {
	return Config{
		SiteID: "site-01", DeviceID: "charge-v01", Enabled: true,
		Transport: TransportUDP, ChargingType: ChargingTypeVirtual,
		AllowedVehicleIDs: []string{"AGV-1"},
	}
}

// newTouchDriver 构造带测试时钟与写计数的实体桩驱动。
func newTouchDriver(t *testing.T, cfg Config) (*Driver, *countingSender, *fakeClock) {
	t.Helper()
	clock := &fakeClock{at: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	sender := &countingSender{}
	d, err := newDriver(cfg, clock.Now, sender)
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}
	return d, sender, clock
}

// TestStartGuardsZeroWrite 断言禁用、白名单、无新鲜状态、未在位、故障、他人持有
// 六类拒绝都发生在任何物理写之前（P-11）。
func TestStartGuardsZeroWrite(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T) (*Driver, *countingSender, *fakeClock)
		act   func(t *testing.T) *rcsv1.DeviceAction
		want  error
	}{
		{
			name: "禁用桩",
			setup: func(t *testing.T) (*Driver, *countingSender, *fakeClock) {
				cfg := touchConfig()
				cfg.Enabled = false
				return newTouchDriver(t, cfg)
			},
			act:  func(t *testing.T) *rcsv1.DeviceAction { return action(t, ActionStart, "AGV-1", "CHG-1", "FORK") },
			want: ErrDeviceDisabled,
		},
		{
			name:  "白名单外车辆",
			setup: func(t *testing.T) (*Driver, *countingSender, *fakeClock) { return newTouchDriver(t, touchConfig()) },
			act:   func(t *testing.T) *rcsv1.DeviceAction { return action(t, ActionStart, "AGV-9", "CHG-1", "FORK") },
			want:  ErrVehicleNotAllowed,
		},
		{
			name:  "缺少车型无法校验车型白名单",
			setup: func(t *testing.T) (*Driver, *countingSender, *fakeClock) { return newTouchDriver(t, touchConfig()) },
			act:   func(t *testing.T) *rcsv1.DeviceAction { return action(t, ActionStart, "AGV-1", "CHG-1", "") },
			want:  ErrVehicleNotAllowed,
		},
		{
			name:  "无新鲜状态",
			setup: func(t *testing.T) (*Driver, *countingSender, *fakeClock) { return newTouchDriver(t, touchConfig()) },
			act:   func(t *testing.T) *rcsv1.DeviceAction { return action(t, ActionStart, "AGV-1", "CHG-1", "FORK") },
			want:  ErrNoFreshStatus,
		},
		{
			name: "未到位",
			setup: func(t *testing.T) (*Driver, *countingSender, *fakeClock) {
				d, s, clock := newTouchDriver(t, touchConfig())
				d.ingest(EncodeStatus(Status{ActuatorHome: true}), "test", clock.Now())
				return d, s, clock
			},
			act:  func(t *testing.T) *rcsv1.DeviceAction { return action(t, ActionStart, "AGV-1", "CHG-1", "FORK") },
			want: ErrNotOnPlace,
		},
		{
			name: "故障位有效",
			setup: func(t *testing.T) (*Driver, *countingSender, *fakeClock) {
				d, s, clock := newTouchDriver(t, touchConfig())
				d.ingest(EncodeStatus(Status{RobotOnPlace: true, Fault: true}), "test", clock.Now())
				return d, s, clock
			},
			act:  func(t *testing.T) *rcsv1.DeviceAction { return action(t, ActionStart, "AGV-1", "CHG-1", "FORK") },
			want: ErrDeviceFault,
		},
		{
			name: "他人持有桩位",
			setup: func(t *testing.T) (*Driver, *countingSender, *fakeClock) {
				d, s, clock := newTouchDriver(t, touchConfig())
				d.ingest(EncodeStatus(Status{RobotOnPlace: true, ActuatorHome: true}), "test", clock.Now())
				if err := d.Reserve("AGV-2", "CHG-2"); err != nil {
					t.Fatalf("预约失败: %v", err)
				}
				return d, s, clock
			},
			act:  func(t *testing.T) *rcsv1.DeviceAction { return action(t, ActionStart, "AGV-1", "CHG-1", "FORK") },
			want: ErrOwnedByOther,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, sender, _ := c.setup(t)
			err := d.Send("CMD-1", c.act(t))
			if !errors.Is(err, c.want) {
				t.Fatalf("应拒绝为 %v，得到 %v", c.want, err)
			}
			if sender.count() != 0 {
				t.Fatalf("拒绝路径必须零物理写，实际写出 %d 帧", sender.count())
			}
			if d.Query("CMD-1") != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
				t.Fatalf("被拒绝的命令不得登记执行证据")
			}
		})
	}
}

// TestStartIdempotentAndConflict 断言同 commandId 幂等、改参拒绝、单桩单未决动作（P-06）。
func TestStartIdempotentAndConflict(t *testing.T) {
	d, sender, clock := newTouchDriver(t, touchConfig())
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, ActuatorHome: true}), "test", clock.Now())

	if err := d.Send("CMD-1", action(t, ActionStart, "AGV-1", "CHG-1", "FORK")); err != nil {
		t.Fatalf("首次启充失败: %v", err)
	}
	if sender.count() != 1 {
		t.Fatalf("首次启充应写出 1 帧，得到 %d", sender.count())
	}
	if err := d.Send("CMD-1", action(t, ActionStart, "AGV-1", "CHG-1", "FORK")); err != nil {
		t.Fatalf("同命令重发应幂等: %v", err)
	}
	if sender.count() != 1 {
		t.Fatalf("同命令重发不得再次物理写，得到 %d 帧", sender.count())
	}
	if err := d.Send("CMD-1", action(t, ActionStart, "AGV-1", "CHG-9", "FORK")); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("同 ID 改参应拒绝，得到 %v", err)
	}
	if err := d.Send("CMD-2", action(t, ActionStop, "AGV-1", "CHG-1", "FORK")); !errors.Is(err, ErrBusy) {
		t.Fatalf("在途动作期间新命令应拒绝，得到 %v", err)
	}
	if sender.count() != 1 {
		t.Fatalf("冲突路径必须零物理写，得到 %d 帧", sender.count())
	}
}

// TestChargingChainAndRelease 断言在位→START→充电→STOP→回零→离桩→释放全链证据（P-12）。
func TestChargingChainAndRelease(t *testing.T) {
	d, sender, clock := newTouchDriver(t, touchConfig())
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, ActuatorHome: true}), "test", clock.Now())

	if err := d.Send("CMD-1", action(t, ActionStart, "AGV-1", "CHG-1", "FORK")); err != nil {
		t.Fatalf("启充失败: %v", err)
	}
	if d.Query("CMD-1") != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Fatalf("启充帧已发应为 RUNNING")
	}
	clock.Advance(time.Second)
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, Charging: true}), "test", clock.Now())
	if d.Query("CMD-1") != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("充电位有效后启充应成功，得到 %v", d.Query("CMD-1"))
	}
	if d.Phase() != PhaseCharging {
		t.Fatalf("阶段应为 CHARGING，得到 %s", d.Phase())
	}

	if err := d.Send("CMD-2", action(t, ActionStop, "AGV-1", "CHG-1", "FORK")); err != nil {
		t.Fatalf("停充失败: %v", err)
	}
	if sender.count() != 2 || !isStopFrame(sender.last()) {
		t.Fatalf("停充应写出 STOP 帧，当前 %d 帧", sender.count())
	}
	clock.Advance(time.Second)
	// 回包成功但充电位仍为 1：保持 STOPPING，命令不得成功（P-13）。
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, Charging: true}), "test", clock.Now())
	if d.Phase() != PhaseStopping {
		t.Fatalf("charging=1 应保持 STOPPING，得到 %s", d.Phase())
	}
	if d.Query("CMD-2") != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Fatalf("未取得停充证据前命令应保持 RUNNING")
	}
	clock.Advance(time.Second)
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, ActuatorHome: true}), "test", clock.Now())
	if d.Phase() != PhaseStopped || d.Query("CMD-2") != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("停充证据齐全应 STOPPED/SUCCEEDED，得到 %s/%v", d.Phase(), d.Query("CMD-2"))
	}

	// 车辆仍在位：释放非法且零写（P-15）。
	if err := d.Send("CMD-3", action(t, ActionRelease, "AGV-1", "CHG-1", "FORK")); !errors.Is(err, ErrStillOnDock) {
		t.Fatalf("在位时释放应拒绝，得到 %v", err)
	}
	if sender.count() != 2 {
		t.Fatalf("非法释放必须零物理写，得到 %d 帧", sender.count())
	}

	clock.Advance(time.Second)
	d.ingest(EncodeStatus(Status{ActuatorHome: true}), "test", clock.Now())
	if d.Phase() != PhaseUndocking {
		t.Fatalf("离桩后应为 UNDOCKING，得到 %s", d.Phase())
	}
	if err := d.Send("CMD-3", action(t, ActionRelease, "AGV-1", "CHG-1", "FORK")); err != nil {
		t.Fatalf("离桩后释放应成功: %v", err)
	}
	if d.Phase() != PhaseReleased {
		t.Fatalf("释放后应为 RELEASED，得到 %s", d.Phase())
	}
	if obs := d.Observe(); obs.Owner != "" || obs.SessionID != "" {
		t.Fatalf("释放后应清空持有者: %+v", obs)
	}
	if d.Query("CMD-3") != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("释放命令应为 SUCCEEDED")
	}
}

// isStopFrame 判断一帧是否为停止充电帧。
func isStopFrame(frame []byte) bool {
	want, err := EncodeCommand(CommandStop)
	if err != nil {
		return false
	}
	return string(frame) == string(want)
}

// TestStopWrongOwnerZeroWrite 断言 owner 不匹配的 stop/release 零写（P-15）。
func TestStopWrongOwnerZeroWrite(t *testing.T) {
	d, sender, clock := newTouchDriver(t, touchConfig())
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, ActuatorHome: true}), "test", clock.Now())
	if err := d.Send("CMD-1", action(t, ActionStart, "AGV-1", "CHG-1", "FORK")); err != nil {
		t.Fatalf("启充失败: %v", err)
	}
	clock.Advance(time.Second)
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, Charging: true}), "test", clock.Now())
	if d.Query("CMD-1") != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("准备条件失败: %v", d.Query("CMD-1"))
	}
	if err := d.Send("CMD-2", action(t, ActionStop, "AGV-2", "CHG-2", "FORK")); !errors.Is(err, ErrWrongOwner) {
		t.Fatalf("wrong owner 停充应拒绝，得到 %v", err)
	}
	if err := d.Send("CMD-3", action(t, ActionRelease, "AGV-2", "CHG-2", "FORK")); !errors.Is(err, ErrWrongOwner) {
		t.Fatalf("wrong owner 释放应拒绝，得到 %v", err)
	}
	if sender.count() != 1 {
		t.Fatalf("wrong owner 必须零物理写，得到 %d 帧", sender.count())
	}
}

// TestVirtualDriverOnlySoftwareFlag 断言虚拟桩启停不产生实体帧，且无车端证据不得成功（P-14）。
func TestVirtualDriverOnlySoftwareFlag(t *testing.T) {
	clock := &fakeClock{at: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	sender := &countingSender{}
	d, err := newDriver(virtualConfig(), clock.Now, sender)
	if err != nil {
		t.Fatalf("构造虚拟桩驱动失败: %v", err)
	}
	if err := d.Open(context.Background()); err != nil {
		t.Fatalf("虚拟桩 Open 失败: %v", err)
	}
	if err := d.Send("CMD-1", action(t, ActionStart, "AGV-1", "CHG-1", "")); err != nil {
		t.Fatalf("虚拟桩启充失败: %v", err)
	}
	if sender.count() != 0 {
		t.Fatalf("虚拟桩不得产生实体帧，得到 %d 帧", sender.count())
	}
	clock.Advance(time.Second)
	d.Observe()
	if d.Query("CMD-1") != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Fatalf("无车端证据时虚拟桩启充不得成功")
	}
	if err := d.ReportVehicleCharge("AGV-1", true, clock.Now()); err != nil {
		t.Fatalf("上报车端充电证据失败: %v", err)
	}
	if d.Query("CMD-1") != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("车端充电证据应使启充成功，得到 %v", d.Query("CMD-1"))
	}
	if err := d.Send("CMD-2", action(t, ActionStop, "AGV-1", "CHG-1", "")); err != nil {
		t.Fatalf("虚拟桩停充失败: %v", err)
	}
	if sender.count() != 0 {
		t.Fatalf("虚拟桩停充不得产生实体帧")
	}
	clock.Advance(time.Second)
	if err := d.ReportVehicleCharge("AGV-1", false, clock.Now()); err != nil {
		t.Fatalf("上报车端停充证据失败: %v", err)
	}
	if d.Phase() != PhaseStopped || d.Query("CMD-2") != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("车端充电终态应 STOPPED/SUCCEEDED，得到 %s/%v", d.Phase(), d.Query("CMD-2"))
	}
}

// TestResetRequiresAuthorization 断言维护复位未授权零写、授权后需读回无故障（P-15）。
func TestResetRequiresAuthorization(t *testing.T) {
	d, sender, clock := newTouchDriver(t, touchConfig())
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, Fault: true}), "test", clock.Now())
	if d.Phase() != PhaseFaulted {
		t.Fatalf("故障帧应进入 FAULTED，得到 %s", d.Phase())
	}
	if err := d.Reset(context.Background(), ResetRequest{Operator: "op-1"}); !errors.Is(err, ErrMaintenanceRequired) {
		t.Fatalf("未授权复位应拒绝，得到 %v", err)
	}
	if sender.count() != 0 {
		t.Fatalf("未授权复位必须零物理写，得到 %d 帧", sender.count())
	}

	clock.Advance(time.Second)
	if err := d.Reset(context.Background(), ResetRequest{
		Operator: "op-1", MaintenanceAuthorized: true, Reason: "现场排除故障",
	}); err != nil {
		t.Fatalf("授权复位失败: %v", err)
	}
	if sender.count() != 1 || !isStopFrame(sender.last()) {
		t.Fatalf("实体桩复位应发停止帧，得到 %d 帧", sender.count())
	}
	clock.Advance(time.Second)
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, Fault: true}), "test", clock.Now())
	if d.Phase() != PhaseFaulted {
		t.Fatalf("复位后仍报故障应保持 FAULTED，得到 %s", d.Phase())
	}
	clock.Advance(time.Second)
	d.ingest(EncodeStatus(Status{RobotOnPlace: true}), "test", clock.Now())
	if d.Phase() != PhaseUnknown {
		t.Fatalf("读回无故障应转 UNKNOWN 待对账，得到 %s", d.Phase())
	}
}

// TestIngestDropsBadFrames 断言坏帧与倒序采样都不刷新状态（P-10/P-05 同口径）。
func TestIngestDropsBadFrames(t *testing.T) {
	d, _, clock := newTouchDriver(t, touchConfig())
	good := EncodeStatus(Status{RobotOnPlace: true, ActuatorHome: true})
	d.ingest(good, "test", clock.Now())
	first := d.Observe()
	if first.ObservedAt.IsZero() || first.BadFrames != 0 {
		t.Fatalf("合法帧应刷新状态: %+v", first)
	}

	bad := append([]byte(nil), good...)
	bad[16] ^= 0xFF
	clock.Advance(time.Second)
	d.ingest(bad, "test", clock.Now())
	afterBad := d.Observe()
	if afterBad.BadFrames != 1 {
		t.Fatalf("坏帧应计数为 1，得到 %d", afterBad.BadFrames)
	}
	if !afterBad.ObservedAt.Equal(first.ObservedAt) {
		t.Fatalf("坏帧不得刷新采集时间: %v → %v", first.ObservedAt, afterBad.ObservedAt)
	}

	// 倒序采样（充电位=1）不得推进命令或状态位。
	clock.Advance(time.Second)
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, Charging: true}), "test", clock.Now())
	clock.Advance(-2 * time.Second)
	d.ingest(EncodeStatus(Status{}), "test", clock.Now())
	if obs := d.Observe(); obs.Status == nil || !obs.Status.Charging {
		t.Fatalf("倒序采样不得覆盖较新状态: %+v", obs.Status)
	}
}

// TestReserveIdempotentKeepsPhase 断言重复预约（同车同会话）不把已推进的实物阶段回退。
func TestReserveIdempotentKeepsPhase(t *testing.T) {
	d, _, clock := newTouchDriver(t, touchConfig())
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, ActuatorHome: true}), "test", clock.Now())
	if err := d.Reserve("AGV-1", "CHG-1"); err != nil {
		t.Fatalf("预约失败: %v", err)
	}
	if d.Phase() != PhaseReserved {
		t.Fatalf("预约后应为 RESERVED，得到 %s", d.Phase())
	}
	if err := d.Send("CMD-1", action(t, ActionStart, "AGV-1", "CHG-1", "FORK")); err != nil {
		t.Fatalf("启充失败: %v", err)
	}
	clock.Advance(time.Second)
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, Charging: true}), "test", clock.Now())
	if err := d.Reserve("AGV-1", "CHG-1"); err != nil {
		t.Fatalf("重复预约应幂等: %v", err)
	}
	if d.Phase() != PhaseCharging {
		t.Fatalf("重复预约不得回退阶段，得到 %s", d.Phase())
	}
	if err := d.Reserve("AGV-2", "CHG-2"); !errors.Is(err, ErrOwnedByOther) {
		t.Fatalf("他人预约应拒绝，得到 %v", err)
	}
}

// TestSendRequiresOpen 断言未 Open 的实体桩驱动拒绝下发且零写。
func TestSendRequiresOpen(t *testing.T) {
	clock := &fakeClock{at: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	d, err := newDriver(touchConfig(), clock.Now, nil)
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, ActuatorHome: true}), "test", clock.Now())
	if err := d.Send("CMD-1", action(t, ActionStart, "AGV-1", "CHG-1", "FORK")); !errors.Is(err, ErrNotOpen) {
		t.Fatalf("未连接应拒绝，得到 %v", err)
	}
}

// TestSendRejectsForeignAction 断言非充电桩动作被拒绝且零写。
func TestSendRejectsForeignAction(t *testing.T) {
	d, sender, clock := newTouchDriver(t, touchConfig())
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, ActuatorHome: true}), "test", clock.Now())
	err := d.Send("CMD-1", action(t, "gate.request_passage", "AGV-1", "CHG-1", "FORK"))
	if err == nil {
		t.Fatalf("非充电桩动作应拒绝")
	}
	if sender.count() != 0 {
		t.Fatalf("拒绝路径必须零物理写")
	}
}

// TestSendFailureKeepsNoEvidence 断言发送失败不登记执行证据（允许按 P-08 对账重试）。
func TestSendFailureKeepsNoEvidence(t *testing.T) {
	d, sender, clock := newTouchDriver(t, touchConfig())
	d.ingest(EncodeStatus(Status{RobotOnPlace: true, ActuatorHome: true}), "test", clock.Now())
	sender.err = errors.New("网络不可达")
	if err := d.Send("CMD-1", action(t, ActionStart, "AGV-1", "CHG-1", "FORK")); !errors.Is(err, ErrSendFailed) {
		t.Fatalf("发送失败应返回 ErrSendFailed，得到 %v", err)
	}
	if d.Query("CMD-1") != rcsv1.ExecutionState_EXECUTION_UNKNOWN {
		t.Fatalf("发送失败不得登记命令证据")
	}
	if obs := d.Observe(); obs.Owner != "" {
		t.Fatalf("发送失败不得占用桩位，得到 %q", obs.Owner)
	}
}
