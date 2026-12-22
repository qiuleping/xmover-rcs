package integration

// P-12 充电业务全链集成用例（真实 UDP 回环 socket + 实体桩状态帧）：
// 在位帧 → 预约/对接 → START（真实字节）→ 充电帧（唯一成功证据）→ STOP →
// 停充且杆回零 → 在位即释放被拒 → 车辆离桩 → 释放桩位。
// 断言口径来自 24 §4.2：START 回执不算成功，只有新鲜 charging=true 才算开始；
// 停充未确认前禁止释放/离桩；尾部在位位未清空时释放必须被拒。

import (
	"errors"
	"testing"
	"time"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph/charger"
)

// TestChargerP12ChargingLifecycle 覆盖从在位到释放的完整充电链与关键拒绝点。
func TestChargerP12ChargingLifecycle(t *testing.T) {
	stub := newUDPChargerStub(t)
	driver := newUDPChargerDriver(t, stub, nil)

	// 1. 在位帧：机器人在位、未充电、杆回零。
	stub.send(t, chargerStatus(charger.Status{RobotOnPlace: true, ActuatorHome: true}))
	placed := waitChargerObs(t, driver, "在位帧入库", func(o charger.Observation) bool {
		return o.Status != nil && o.Status.RobotOnPlace && o.Quality == charger.QualityFresh
	})
	if placed.Status.Charging || placed.Status.ChargeDone {
		t.Fatalf("在位初始状态不应为充电/完成: %+v", *placed.Status)
	}

	// 2. 预约并进入对接阶段。
	if err := driver.Reserve("AGV-1", "S1"); err != nil {
		t.Fatalf("预约桩位失败: %v", err)
	}
	if err := driver.Dock(); err != nil {
		t.Fatalf("进入对接失败: %v", err)
	}

	// 3. 发 START：只接受 24 §4.1 冻结字节，命令保持 RUNNING 等待真实充电位。
	if err := driver.Send("CMD-START", chargerAction(t, charger.ActionStart, "AGV-1", "S1", "MT-1")); err != nil {
		t.Fatalf("启动充电失败: %v", err)
	}
	startFrame := stub.nextControl(t, time.Second)
	if string(startFrame) != string(chargerStartFrame) {
		t.Fatalf("启充帧不符：期望 % X，实际 % X", chargerStartFrame, startFrame)
	}
	if st := driver.Query("CMD-START"); st != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Fatalf("START 未取得充电位前应保持 RUNNING，实际 %s", st)
	}
	if phase := driver.Phase(); phase != charger.PhaseStarting {
		t.Fatalf("发 START 后阶段应为 STARTING，实际 %s", phase)
	}

	// 4. 充电帧：charging=true 是开始充电的唯一证据，START 此时才成功。
	stub.send(t, chargerStatus(charger.Status{
		RobotOnPlace: true, Charging: true, ActuatorCharging: true,
	}))
	charging := waitChargerObs(t, driver, "充电中阶段", func(o charger.Observation) bool {
		return o.Phase == charger.PhaseCharging
	})
	if !charging.Status.Charging || charging.Status.ActuatorHome {
		t.Fatalf("充电中状态位不符: %+v", *charging.Status)
	}
	if st := driver.Query("CMD-START"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("观察到充电位后 START 应成功，实际 %s", st)
	}

	// 5. 充电中释放：停充未确认，禁止释放且零写（停充后才能离桩）。
	if err := driver.Send("CMD-REL-TOO-EARLY", chargerAction(t, charger.ActionRelease, "AGV-1", "S1", "MT-1")); !errors.Is(err, charger.ErrReleaseNotStopped) {
		t.Fatalf("充电中释放应 ErrReleaseNotStopped，实际 %v", err)
	}
	stub.assertNoControl(t, 100*time.Millisecond)

	// 6. 发 STOP：字节冻结，阶段进入 STOPPING。
	if err := driver.Send("CMD-STOP", chargerAction(t, charger.ActionStop, "AGV-1", "S1", "MT-1")); err != nil {
		t.Fatalf("停止充电失败: %v", err)
	}
	stopFrame := stub.nextControl(t, time.Second)
	if string(stopFrame) != string(chargerStopFrame) {
		t.Fatalf("停充帧不符：期望 % X，实际 % X", chargerStopFrame, stopFrame)
	}
	if phase := driver.Phase(); phase != charger.PhaseStopping {
		t.Fatalf("发 STOP 后阶段应为 STOPPING，实际 %s", phase)
	}
	if st := driver.Query("CMD-STOP"); st != rcsv1.ExecutionState_EXECUTION_RUNNING {
		t.Fatalf("未取得停充证据前 STOP 应保持 RUNNING，实际 %s", st)
	}

	// 7. 结束帧：charging=false 且杆回零，车仍在位 → 允许离桩但桩位仍受保护。
	stub.send(t, chargerStatus(charger.Status{
		RobotOnPlace: true, ChargeDone: true, ActuatorHome: true,
	}))
	waitChargerObs(t, driver, "停充确认", func(o charger.Observation) bool {
		return o.Phase == charger.PhaseStopped
	})
	if st := driver.Query("CMD-STOP"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("停充证据齐备后 STOP 应成功，实际 %s", st)
	}

	// 8. 在位即释放：尾部未清空，释放被拒且零写。
	if err := driver.Send("CMD-REL", chargerAction(t, charger.ActionRelease, "AGV-1", "S1", "MT-1")); !errors.Is(err, charger.ErrStillOnDock) {
		t.Fatalf("在位释放应 ErrStillOnDock，实际 %v", err)
	}
	stub.assertNoControl(t, 100*time.Millisecond)
	if phase := driver.Phase(); phase != charger.PhaseStopped {
		t.Fatalf("释放被拒后阶段应保持 STOPPED，实际 %s", phase)
	}

	// 9. 机器人退出：在位位清空后进入 UNDOCKING，桩位仍不自动释放。
	stub.send(t, chargerStatus(charger.Status{ChargeDone: true, ActuatorHome: true}))
	waitChargerObs(t, driver, "车辆离桩", func(o charger.Observation) bool {
		return o.Phase == charger.PhaseUndocking
	})

	// 10. 释放桩位：纯软件状态推进，不产生任何物理写。
	if err := driver.Send("CMD-REL", chargerAction(t, charger.ActionRelease, "AGV-1", "S1", "MT-1")); err != nil {
		t.Fatalf("离桩后释放应成功: %v", err)
	}
	released := waitChargerObs(t, driver, "桩位释放", func(o charger.Observation) bool {
		return o.Phase == charger.PhaseReleased
	})
	if released.Owner != "" || released.SessionID != "" {
		t.Fatalf("释放后应清空持有者与会话，实际 %q/%q", released.Owner, released.SessionID)
	}
	if st := driver.Query("CMD-REL"); st != rcsv1.ExecutionState_EXECUTION_SUCCEEDED {
		t.Fatalf("释放命令应成功，实际 %s", st)
	}
	stub.assertNoControl(t, 150*time.Millisecond)

	// 11. 释放保留最后状态供诊断（不得把未知当 false）。
	if released.Status == nil || !released.Status.ActuatorHome || released.Status.Charging {
		t.Fatalf("释放后应保留最后的停充状态: %+v", released.Status)
	}
}
