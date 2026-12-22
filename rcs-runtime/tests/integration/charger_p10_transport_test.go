package integration

// P-10 充电桩传输集成用例（真实 UDP/TCP 回环 socket，不用 mock 绕过传输）：
// 坏帧不刷新采集时间、未知来源隔离、TCP 17 字节拆包/粘包重组、控制回显重同步，
// 以及断连后证据过期并重连重取全量快照（24 §4.1、§11 P-10）。

import (
	"net"
	"reflect"
	"testing"
	"time"

	"rcs.local/runtime/internal/periph/charger"
)

// TestChargerP10UDPBadFrameAndSourceIsolation 验证 UDP 下坏帧与未知来源都不刷新采集
// 证据：16/18 字节、错 CRC、错设备地址、错功能码逐条丢弃并计数；白名单外来源的
// 合法帧被整包丢弃且不计坏帧。合法帧到达后才推进采集时间。
func TestChargerP10UDPBadFrameAndSourceIsolation(t *testing.T) {
	stub := newUDPChargerStub(t)
	var listenPort int
	driver := newUDPChargerDriver(t, stub, func(cfg *charger.Config) {
		listenPort = cfg.Listen.Port
	})

	// 24 §4.1 文档帧：机器人在位、未充电、杆回零（独立于编解码的字节级样本）。
	valid := []byte{
		0x01, 0x01, 0x0C, 0x10, 0x10, 0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x8D, 0x05,
	}
	stub.send(t, valid)
	base := waitChargerObs(t, driver, "合法状态帧入库", func(o charger.Observation) bool {
		return o.Status != nil
	})
	if !base.Status.RobotOnPlace || base.Status.Charging || base.Status.ChargeDone ||
		!base.Status.ActuatorHome || base.Status.ActuatorCharging {
		t.Fatalf("文档状态帧解码不符: %+v", *base.Status)
	}
	if len(base.Status.Reserved) == 0 || base.Status.Reserved[0] != 0x0C {
		t.Fatalf("索引 2 应保留原值 0x0C，实际 % X", base.Status.Reserved)
	}
	if base.Quality != charger.QualityFresh {
		t.Fatalf("合法帧后证据应为 FRESH，实际 %s", base.Quality)
	}

	badCRC := append([]byte(nil), valid...)
	badCRC[15] ^= 0xFF // 破坏 CRC 高字节。
	badAddress := append([]byte(nil), valid...)
	badAddress[0] = 0x02 // 非本站设备地址。
	badFunction := append([]byte(nil), valid...)
	badFunction[1] = 0x04 // 非状态功能码。
	tooLong := append(append([]byte(nil), valid...), 0x00)

	cases := []struct {
		name  string
		frame []byte
	}{
		{name: "16 字节过短", frame: append([]byte(nil), valid[:16]...)},
		{name: "18 字节过长", frame: tooLong},
		{name: "CRC 不符", frame: badCRC},
		{name: "设备地址不符", frame: badAddress},
		{name: "功能码不支持", frame: badFunction},
	}
	prevFrame := base.Status
	observedAt := base.ObservedAt
	badFrames := base.BadFrames
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub.send(t, tc.frame)
			next := badFrames + 1
			obs := waitChargerObs(t, driver, "坏帧计数递增", func(o charger.Observation) bool {
				return o.BadFrames == next
			})
			if !obs.ObservedAt.Equal(observedAt) {
				t.Fatalf("坏帧不得刷新采集时间：前 %s 后 %s",
					observedAt.Format(time.RFC3339Nano), obs.ObservedAt.Format(time.RFC3339Nano))
			}
			if obs.Status == nil || !reflect.DeepEqual(*obs.Status, *prevFrame) {
				t.Fatalf("坏帧不得改写状态：前 %+v 后 %+v", *prevFrame, obs.Status)
			}
			if obs.LastBadFrame == "" {
				t.Fatal("坏帧应记录最近原因供诊断")
			}
			badFrames = next
		})
	}

	// 未知来源：白名单外端口发来完全合法的"充电中"帧，必须整包丢弃且不计坏帧。
	rogue := newRogueUDP(t)
	rogue.sendTo(t, chargerStatus(charger.Status{RobotOnPlace: true, Charging: true}), listenPort)
	time.Sleep(200 * time.Millisecond)
	isolated := driver.Observe()
	if !isolated.ObservedAt.Equal(observedAt) {
		t.Fatalf("未知来源不得刷新采集时间：前 %s 后 %s",
			observedAt.Format(time.RFC3339Nano), isolated.ObservedAt.Format(time.RFC3339Nano))
	}
	if isolated.BadFrames != badFrames {
		t.Fatalf("未知来源应在来源层丢弃，坏帧计数不得变化：前 %d 后 %d",
			badFrames, isolated.BadFrames)
	}
	if isolated.Status == nil || isolated.Status.Charging {
		t.Fatalf("未知来源不得写入状态：%+v", isolated.Status)
	}

	// 合法来源再发同一帧：此时才允许推进采集时间与状态。
	stub.send(t, chargerStatus(charger.Status{RobotOnPlace: true, Charging: true}))
	recovered := waitChargerObs(t, driver, "合法来源恢复采集", func(o charger.Observation) bool {
		return o.Status != nil && o.Status.Charging
	})
	if !recovered.ObservedAt.After(observedAt) {
		t.Fatalf("合法帧应推进采集时间：前 %s 后 %s",
			observedAt.Format(time.RFC3339Nano), recovered.ObservedAt.Format(time.RFC3339Nano))
	}
	if !recovered.Status.RobotOnPlace {
		t.Fatalf("合法帧字段应完整更新: %+v", *recovered.Status)
	}
}

// TestChargerP10TCPFramingAndReconnect 验证 TCP 轮询下的分帧与恢复：
// 17 字节分 3 次返回可准确重组、两帧同包不丢帧、控制回显不会误判为状态，
// 断连后证据过期、重连后重新查询并取得全量快照。
func TestChargerP10TCPFramingAndReconnect(t *testing.T) {
	t.Run("17 字节分 3 次返回", func(t *testing.T) {
		stub := newTCPChargerStub(t)
		frame := chargerStatus(charger.Status{
			RobotOnPlace: true, Charging: true, ActuatorCharging: true,
		})
		stub.setRespond(func(conn net.Conn, _, queryNo int) {
			if queryNo != 0 {
				return
			}
			for _, chunk := range [][]byte{frame[:5], frame[5:11], frame[11:]} {
				_, _ = conn.Write(chunk)
				time.Sleep(15 * time.Millisecond)
			}
		})
		driver := newTCPChargerDriver(t, stub, nil)
		obs := waitChargerObs(t, driver, "拆包重组", func(o charger.Observation) bool {
			return o.Status != nil && o.Status.Charging
		})
		if !obs.Status.RobotOnPlace || !obs.Status.ActuatorCharging || obs.Status.ActuatorHome {
			t.Fatalf("拆包重组后状态位不完整: %+v", *obs.Status)
		}
		if obs.BadFrames != 0 {
			t.Fatalf("合法拆帧不得计入坏帧，实际 %d（%s）", obs.BadFrames, obs.LastBadFrame)
		}
	})

	t.Run("粘包两帧同包", func(t *testing.T) {
		stub := newTCPChargerStub(t)
		first := chargerStatus(charger.Status{RobotOnPlace: true, ActuatorHome: true})
		second := chargerStatus(charger.Status{
			RobotOnPlace: true, Charging: true, ChargeDone: true, ActuatorCharging: true,
		})
		stub.setRespond(func(conn net.Conn, _, queryNo int) {
			if queryNo != 0 {
				return
			}
			_, _ = conn.Write(append(append([]byte(nil), first...), second...))
		})
		driver := newTCPChargerDriver(t, stub, nil)
		obs := waitChargerObs(t, driver, "粘包第二帧入库", func(o charger.Observation) bool {
			return o.Status != nil && o.Status.ChargeDone
		})
		if !obs.Status.Charging || !obs.Status.RobotOnPlace {
			t.Fatalf("粘包第二帧状态位不完整: %+v", *obs.Status)
		}
		if obs.BadFrames != 0 {
			t.Fatalf("粘包不得计入坏帧，实际 %d（%s）", obs.BadFrames, obs.LastBadFrame)
		}
	})

	t.Run("控制回显重同步", func(t *testing.T) {
		stub := newTCPChargerStub(t)
		// 厂商控制回显与 START 帧同字节，紧随其后才是 17 字节状态帧。
		echo := []byte{0x01, 0x05, 0x00, 0x04, 0x00, 0x01, 0xCB, 0x4D}
		frame := chargerStatus(charger.Status{
			RobotOnPlace: true, Charging: true, ActuatorCharging: true,
		})
		payload := append(append([]byte(nil), echo...), frame...)
		stub.setRespond(func(conn net.Conn, _, queryNo int) {
			if queryNo != 0 {
				return
			}
			_, _ = conn.Write(payload)
		})
		driver := newTCPChargerDriver(t, stub, nil)
		obs := waitChargerObs(t, driver, "回显后重同步取状态", func(o charger.Observation) bool {
			return o.Status != nil && o.Status.Charging
		})
		if !obs.Status.RobotOnPlace || !obs.Status.ActuatorCharging {
			t.Fatalf("回显重同步后状态位不完整: %+v", *obs.Status)
		}
		if obs.BadFrames != 0 {
			t.Fatalf("回显应按窗口重同步丢弃，不得计入坏帧，实际 %d", obs.BadFrames)
		}
	})

	t.Run("断连后重取快照", func(t *testing.T) {
		stub := newTCPChargerStub(t)
		firstFrame := chargerStatus(charger.Status{RobotOnPlace: true, ActuatorHome: true})
		secondFrame := chargerStatus(charger.Status{
			RobotOnPlace: true, Charging: true, ChargeDone: true, ActuatorCharging: true,
		})
		stub.setRespond(func(conn net.Conn, connNo, queryNo int) {
			if queryNo != 0 {
				return
			}
			if connNo == 0 {
				_, _ = conn.Write(firstFrame)
				return
			}
			_, _ = conn.Write(secondFrame)
		})
		// 证据有效期压到 100 ms，便于在 500 ms 重连退避窗口内观察到 STALE。
		driver := newTCPChargerDriver(t, stub, func(cfg *charger.Config) {
			cfg.StaleAfter = 100 * time.Millisecond
		})
		first := waitChargerObs(t, driver, "首连快照", func(o charger.Observation) bool {
			return o.Status != nil && o.Quality == charger.QualityFresh
		})
		if first.Status.Charging || !first.Status.RobotOnPlace {
			t.Fatalf("首连快照不符: %+v", *first.Status)
		}

		stub.dropConns()
		waitChargerObs(t, driver, "断连后证据过期", func(o charger.Observation) bool {
			return o.Quality == charger.QualityStale
		})

		// 重连后驱动必须重新查询；桩替身只在新的连接上回全量快照。
		recovered := waitChargerObs(t, driver, "重连后全量快照", func(o charger.Observation) bool {
			return o.Quality == charger.QualityFresh && o.Status != nil && o.Status.ChargeDone
		})
		if !recovered.Status.Charging || !recovered.Status.RobotOnPlace ||
			!recovered.Status.ActuatorCharging || recovered.Status.ActuatorHome {
			t.Fatalf("重连后应按全量快照更新状态位: %+v", *recovered.Status)
		}
		if !recovered.ObservedAt.After(first.ObservedAt) {
			t.Fatalf("重连后采集时间应推进：前 %s 后 %s",
				first.ObservedAt.Format(time.RFC3339Nano),
				recovered.ObservedAt.Format(time.RFC3339Nano))
		}
	})
}
