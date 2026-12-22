// D13-1 四车型并发仿真回归：每个车型独立启动一个 rcs-simulator 进程，
// 使用独立主题命名空间、独立 profile 与固定种子，并发覆盖取货、卸货、充电、
// 取消、结束握手、断线重连、丢回执、重复状态与乱序旧帧。
//
// 依赖：Go 与嵌入式 MQTT broker（mochi-mqtt），不需要外部 PostgreSQL/MQTT。
// 夹具来自 rcs-architecture/testdata/vda5050-gateway，经离线垫片转换为仿真器
// 可消费形态；垫片不替代网关编码，网关缺口见回归报告缺陷清单。
package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"rcs.local/runtime/internal/simulator"
)

// d13SimProcess 是一台车型仿真器进程及其控制地址。
type d13SimProcess struct {
	profile modelProfile
	control string
	proc    *e2eProcess
}

// d13Capture 收集订阅到的 MQTT 报文（主题与载荷）。
type d13Capture struct {
	mu       sync.Mutex
	topics   []string
	payloads []string
}

// add 记录一条报文。
func (c *d13Capture) add(topic string, payload []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.topics = append(c.topics, topic)
	c.payloads = append(c.payloads, string(payload))
}

// snapshot 返回主题与载荷副本。
func (c *d13Capture) snapshot() ([]string, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	topics := make([]string, len(c.topics))
	payloads := make([]string, len(c.payloads))
	copy(topics, c.topics)
	copy(payloads, c.payloads)
	return topics, payloads
}

// d13Record 是仿真器事件记录。
type d13Record struct {
	Seq     uint64 `json:"seq"`
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	Detail  string `json:"detail"`
}

// buildD13SimulatorBinary 构建一次 rcs-simulator 二进制供四车型复用。
func buildD13SimulatorBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "rcs-simulator")
	build := exec.Command("go", "build", "-o", bin, "./cmd/rcs-simulator")
	build.Dir = moduleRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("构建 rcs-simulator 失败: %v\n%s", err, out)
	}
	return bin
}

// startD13Simulator 以车型 profile 的环境变量启动独立仿真器进程。
func startD13Simulator(t *testing.T, bin, broker string, p modelProfile) *d13SimProcess {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		"RCS_SIM_SITE_ID=d13-"+p.Model,
		"RCS_SIM_WMS_CLIENT_ID=d13-wms-"+p.Model,
		"RCS_SIM_MQTT_ADDR="+broker,
		"RCS_SIM_HTTP_ADDR=127.0.0.1:0",
		"RCS_SIM_CB_ADDR=127.0.0.1:0",
		"RCS_SIM_NS="+p.SimNamespace,
		"RCS_SIM_SEED="+fmt.Sprint(fourVehicleSeed),
		"RCS_SIM_VEHICLES="+p.DeviceID+":"+p.SimVersion,
		"RCS_SIM_FACILITIES=charge-01:charger",
		"RCS_SIM_PRINT_ADDRS=1",
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("读取 %s 标准输出失败: %v", p.Model, err)
	}
	// 进程输出落 /tmp/rcs-e2e-logs（每车型一份）：仿真器“没反应”时必须能查原始日志，
	// 不能像以前那样 io.Discard 丢掉，否则失败只剩空证据。
	logDir := "/tmp/rcs-e2e-logs"
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatalf("创建日志目录失败: %v", err)
	}
	logOut, err := os.Create(filepath.Join(logDir, "rcs-simulator-"+p.Model+".out.log"))
	if err != nil {
		t.Fatalf("创建 %s 日志失败: %v", p.Model, err)
	}
	logErr, err := os.Create(filepath.Join(logDir, "rcs-simulator-"+p.Model+".err.log"))
	if err != nil {
		t.Fatalf("创建 %s 日志失败: %v", p.Model, err)
	}
	stderrTail := newTailBuffer(8 << 10)
	cmd.Stderr = io.MultiWriter(logErr, stderrTail)
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 %s 仿真器失败: %v", p.Model, err)
	}
	handle := &e2eProcess{
		name: p.Model + " 仿真器", cmd: cmd,
		stdoutPath: filepath.Join(logDir, "rcs-simulator-"+p.Model+".out.log"),
		stderrPath: filepath.Join(logDir, "rcs-simulator-"+p.Model+".err.log"),
		stderrTail: stderrTail, done: make(chan struct{}),
	}
	go func() {
		handle.waitErr = cmd.Wait()
		close(handle.done)
	}()
	t.Cleanup(func() {
		stopE2EProcess(handle)
		_ = logOut.Close()
		_ = logErr.Close()
	})

	controlCh := make(chan string, 1)
	cbCh := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Text()
			_, _ = fmt.Fprintln(logOut, line)
			if v, ok := strings.CutPrefix(line, "simulator-control-addr="); ok {
				controlCh <- v
			}
			if v, ok := strings.CutPrefix(line, "simulator-callback-addr="); ok {
				cbCh <- v
			}
		}
	}()
	control := waitChannel(t, controlCh, p.Model+" 控制地址")
	waitChannel(t, cbCh, p.Model+" 回调地址")
	return &d13SimProcess{profile: p, control: control, proc: handle}
}

// d13Wait 轮询条件直到超时或满足；仿真器进程已退出时立即失败并带出 stderr 尾部。
func d13Wait(t *testing.T, proc *d13SimProcess, timeout time.Duration, what string, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if proc != nil {
			if ok, err := proc.proc.exited(); ok {
				t.Fatalf("%s：%s 已退出（%v）；%s", what, proc.profile.Model, err, proc.proc.detail())
			}
		}
		if cond() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	if proc != nil {
		t.Logf("%s 超时，现场：%s", what, proc.proc.detail())
	}
	return cond()
}

// d13WaitOnline 等待车辆在仿真器内连接上线。
func d13WaitOnline(t *testing.T, proc *d13SimProcess) {
	t.Helper()
	ok := d13Wait(t, proc, 20*time.Second, "仿真车连接上线", func() bool {
		stats := controlJSON(t, "GET", "http://"+proc.control+"/api/v1/sim/stats", nil)
		vehicles, ok := stats["vehicles"].([]any)
		if !ok || len(vehicles) == 0 {
			return false
		}
		vehicle, ok := vehicles[0].(map[string]any)
		return ok && vehicle["connected"] == true
	})
	if !ok {
		t.Fatalf("%s 仿真车辆未上线", proc.profile.Model)
	}
}

// d13ActionCount 返回车辆物理动作计数。
func d13ActionCount(t *testing.T, control, deviceID string) int {
	t.Helper()
	stats := controlJSON(t, "GET", "http://"+control+"/api/v1/sim/stats", nil)
	actions, ok := stats["actions"].(map[string]any)
	if !ok {
		return 0
	}
	n, _ := actions[deviceID].(float64)
	return int(n)
}

// d13Records 读取仿真器事件记录。
func d13Records(t *testing.T, control string) []d13Record {
	t.Helper()
	resp, err := http.Get("http://" + control + "/api/v1/sim/records")
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var payload struct {
		Records []d13Record `json:"records"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil
	}
	return payload.Records
}

// d13CountRecords 统计指定 kind/subject/detail 前缀的记录数。
func d13CountRecords(t *testing.T, control, kind, subject, detailPrefix string) int {
	t.Helper()
	n := 0
	for _, r := range d13Records(t, control) {
		if r.Kind == kind && r.Subject == subject && strings.HasPrefix(r.Detail, detailPrefix) {
			n++
		}
	}
	return n
}

// d13SetFault 注入或清除车辆故障。
func d13SetFault(t *testing.T, control, deviceID, fault string) {
	t.Helper()
	body := controlJSON(t, "POST",
		"http://"+control+"/api/v1/sim/vehicles/"+deviceID+"/fault", map[string]any{"fault": fault})
	if msg, ok := body["error"]; ok {
		t.Fatalf("设置车辆故障 %q 失败: %v", fault, msg)
	}
}

// d13Subscribe 订阅车型命名空间下的全部主题，返回捕获器与发布客户端。
func d13Subscribe(t *testing.T, broker string, p modelProfile) (*d13Capture, mqtt.Client) {
	t.Helper()
	cap := &d13Capture{}
	opts := mqtt.NewClientOptions().AddBroker(broker).
		SetClientID("d13-" + p.Model + "-sub").SetConnectTimeout(5 * time.Second)
	cl := mqtt.NewClient(opts)
	if tok := cl.Connect(); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("%s 订阅客户端连接失败: %v", p.Model, tok.Error())
	}
	// 只订阅车辆出站主题（state/connection），避免把测试自己发布的
	// order/instantActions 混入捕获，主题隔离校验才有意义。
	topics := map[string]byte{
		p.simTopic("state"):      1,
		p.simTopic("connection"): 1,
	}
	if tok := cl.SubscribeMultiple(topics, func(_ mqtt.Client, m mqtt.Message) {
		cap.add(m.Topic(), m.Payload())
	}); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("%s 订阅 %v 失败: %v", p.Model, topics, tok.Error())
	}
	// 发布客户端独立于订阅客户端，避免同客户端自订阅时序影响。
	pubOpts := mqtt.NewClientOptions().AddBroker(broker).
		SetClientID("d13-" + p.Model + "-pub").SetConnectTimeout(5 * time.Second)
	pub := mqtt.NewClient(pubOpts)
	if tok := pub.Connect(); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("%s 发布客户端连接失败: %v", p.Model, tok.Error())
	}
	t.Cleanup(func() {
		pub.Disconnect(50)
		cl.Disconnect(50)
	})
	return cap, pub
}

// d13Publish 发布 JSON 报文（QoS 1，不 retain）。
func d13Publish(t *testing.T, cl mqtt.Client, topic string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("序列化 %s 报文失败: %v", topic, err)
	}
	tok := cl.Publish(topic, 1, false, raw)
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("发布 %s 失败: %v", topic, tok.Error())
	}
}

// d13StatePayloads 解析捕获器中指定订单的状态报文（按到达顺序）。
func d13StatePayloads(t *testing.T, cap *d13Capture, stateTopic, orderID string) []simulator.StatePayload {
	t.Helper()
	topics, payloads := cap.snapshot()
	out := make([]simulator.StatePayload, 0, len(payloads))
	for i, topic := range topics {
		if topic != stateTopic {
			continue
		}
		var st simulator.StatePayload
		if err := json.Unmarshal([]byte(payloads[i]), &st); err != nil {
			continue
		}
		if orderID == "" || st.OrderId == orderID {
			out = append(out, st)
		}
	}
	return out
}

// d13AllStates 解析捕获器中的全部状态报文。
func d13AllStates(t *testing.T, cap *d13Capture, stateTopic string) []simulator.StatePayload {
	t.Helper()
	return d13StatePayloads(t, cap, stateTopic, "")
}

// d13WaitTerminal 等待指定订单的全动作 FINISHED 终态。
func d13WaitTerminal(t *testing.T, proc *d13SimProcess, cap *d13Capture, stateTopic, orderID string) simulator.StatePayload {
	t.Helper()
	var got simulator.StatePayload
	ok := d13Wait(t, proc, 15*time.Second, "订单终态报文", func() bool {
		for _, st := range d13StatePayloads(t, cap, stateTopic, orderID) {
			if st.Finished() {
				got = st
				return true
			}
		}
		return false
	})
	if !ok {
		t.Fatalf("%s 订单 %s 未收到终态报文", t.Name(), orderID)
	}
	return got
}

// d13WaitActionFinished 等待指定即时动作回执 FINISHED。
func d13WaitActionFinished(t *testing.T, proc *d13SimProcess, cap *d13Capture, stateTopic, actionID string) simulator.StatePayload {
	t.Helper()
	var got simulator.StatePayload
	ok := d13Wait(t, proc, 10*time.Second, "即时动作 FINISHED 回执", func() bool {
		for _, st := range d13AllStates(t, cap, stateTopic) {
			for _, a := range st.ActionStates {
				if a.ActionId == actionID && a.ActionStatus == "FINISHED" {
					got = st
					return true
				}
			}
		}
		return false
	})
	if !ok {
		t.Fatalf("%s 即时动作 %s 未回执 FINISHED", t.Name(), actionID)
	}
	return got
}

// d13RunOrder 发布订单并断言物理动作只执行一次/按动作数执行。
func d13RunOrder(t *testing.T, proc *d13SimProcess, cap *d13Capture, pub mqtt.Client,
	p modelProfile, env fixtureEnvelope, orderID string, updateID int,
	actions []fixtureAction) simulator.StatePayload {
	t.Helper()
	before := d13ActionCount(t, proc.control, p.DeviceID)
	order := toSimOrder(t, p, env, orderID, updateID, actions)
	d13Publish(t, pub, p.simTopic("order"), order)
	term := d13WaitTerminal(t, proc, cap, p.simTopic("state"), orderID)
	if got, want := d13ActionCount(t, proc.control, p.DeviceID), before+len(order.Actions); got != want {
		t.Errorf("%s 订单 %s 物理动作计数 %d，期望 %d", p.Model, orderID, got, want)
	}
	return term
}

// TestFourVehicleConcurrentScenarios 四车型并发跑同一场景矩阵（车型内顺序、
// 车型间并行），断言各车型只在自身主题发布且物理动作计数正确。
func TestFourVehicleConcurrentScenarios(t *testing.T) {
	broker := startE2EBroker(t)
	bin := buildD13SimulatorBinary(t)

	for _, p := range fourVehicleProfiles {
		p := p
		t.Run(p.Model, func(t *testing.T) {
			t.Parallel()
			proc := startD13Simulator(t, bin, broker, p)
			d13WaitOnline(t, proc)
			cap, pub := d13Subscribe(t, broker, p)

			orderEnv := loadFixture(t, p.OrderFixture)
			pickFrame := findAction(t, loadFixture(t, "xqe201-order.json"), "pick")
			dropFrame := findAction(t, loadFixture(t, "xna151-order.json"), "drop")
			chargeFrame := findAction(t, loadFixture(t, "xs1-order.json"), "startCharging")
			cancelFrame := loadFixture(t, "xmover-xna151-cancel.json").Actions[0]
			finishFrame := loadFixture(t, "xmover-xqe201ce-finish-response.json").Actions[0]

			// 1) 车型主业务场景：直接使用本车型夹具订单（节点+endnode 同 actionId 去重）。
			t.Run("业务-"+p.BusinessScenario, func(t *testing.T) {
				term := d13RunOrder(t, proc, cap, pub, p, orderEnv, orderEnv.OrderID, 1, nil)
				if term.Version != p.SimVersion {
					t.Errorf("终态版本 %q，期望 %q", term.Version, p.SimVersion)
				}
				if len(term.ActionStates) != 1 || term.ActionStates[0].ActionStatus != "FINISHED" {
					t.Errorf("终态动作状态异常: %+v", term.ActionStates)
				}
			})

			// 2-4) 跨车型动作帧兼容：同一份动作夹具在四车型均只执行一次。
			compat := []struct {
				name  string
				frame fixtureAction
			}{
				{scenarioPick, pickFrame},
				{scenarioDrop, dropFrame},
				{scenarioCharge, chargeFrame},
			}
			for _, item := range compat {
				item := item
				t.Run(item.name, func(t *testing.T) {
					orderID := p.Model + "-" + item.frame.ActionType
					d13RunOrder(t, proc, cap, pub, p, orderEnv, orderID, 1, []fixtureAction{item.frame})
				})
			}

			// 5) 取消：单数主题夹具转仿真主题后执行，重复下发不重复执行。
			t.Run(scenarioCancel, func(t *testing.T) {
				before := d13ActionCount(t, proc.control, p.DeviceID)
				im := toSimInstant(t, p, cancelFrame)
				d13Publish(t, pub, p.simTopic("instantActions"), im)
				d13WaitActionFinished(t, proc, cap, p.simTopic("state"), im.ActionID)
				d13Publish(t, pub, p.simTopic("instantActions"), im)
				if !d13Wait(t, proc, 5*time.Second, "重复取消帧去重", func() bool {
					return d13CountRecords(t, proc.control, "duplicate", p.DeviceID, "action:"+im.ActionID) >= 1
				}) {
					t.Errorf("重复取消帧未被去重")
				}
				if got, want := d13ActionCount(t, proc.control, p.DeviceID), before+1; got != want {
					t.Errorf("取消动作计数 %d，期望 %d", got, want)
				}
			})

			// 6) 结束握手：target 字符串数组，重复帧不重复执行。
			t.Run(scenarioFinish, func(t *testing.T) {
				before := d13ActionCount(t, proc.control, p.DeviceID)
				im := toSimInstant(t, p, finishFrame)
				d13Publish(t, pub, p.simTopic("instantActions"), im)
				d13WaitActionFinished(t, proc, cap, p.simTopic("state"), im.ActionID)
				d13Publish(t, pub, p.simTopic("instantActions"), im)
				if !d13Wait(t, proc, 5*time.Second, "重复结束握手帧去重", func() bool {
					return d13CountRecords(t, proc.control, "duplicate", p.DeviceID, "action:"+im.ActionID) >= 1
				}) {
					t.Errorf("重复结束握手帧未被去重")
				}
				if got, want := d13ActionCount(t, proc.control, p.DeviceID), before+1; got != want {
					t.Errorf("结束握手动动作计数 %d，期望 %d", got, want)
				}
			})

			// 7) 断线重连：执行后 OFFLINE，再自动重连发布第二次 ONLINE。
			t.Run(scenarioReconnect, func(t *testing.T) {
				d13SetFault(t, proc.control, p.DeviceID, "disconnect")
				before := d13ActionCount(t, proc.control, p.DeviceID)
				orderID := p.Model + "-RECONNECT"
				d13Publish(t, pub, p.simTopic("order"),
					toSimOrder(t, p, orderEnv, orderID, 1, []fixtureAction{pickFrame}))
				if !d13Wait(t, proc, 10*time.Second, "断线场景动作执行", func() bool {
					return d13ActionCount(t, proc.control, p.DeviceID) >= before+1
				}) {
					t.Fatalf("断线场景动作未执行")
				}
				if !d13Wait(t, proc, 10*time.Second, "断线场景 OFFLINE", func() bool {
					return d13CountRecords(t, proc.control, "connection", p.DeviceID, "OFFLINE") >= 1
				}) {
					t.Errorf("断线场景未发布 OFFLINE")
				}
				if !d13Wait(t, proc, 15*time.Second, "断线场景重连 ONLINE", func() bool {
					return d13CountRecords(t, proc.control, "connection", p.DeviceID, "ONLINE") >= 2
				}) {
					t.Errorf("断线场景重连后未再次发布 ONLINE")
				}
				d13SetFault(t, proc.control, p.DeviceID, "")
			})

			// 8) 丢回执：动作已执行但不回执终态（无两动作全 FINISHED 报文）。
			t.Run(scenarioDropReceipt, func(t *testing.T) {
				d13SetFault(t, proc.control, p.DeviceID, "drop_receipt")
				before := d13ActionCount(t, proc.control, p.DeviceID)
				orderID := p.Model + "-DROP-RECEIPT"
				frames := []fixtureAction{pickFrame, dropFrame}
				d13Publish(t, pub, p.simTopic("order"), toSimOrder(t, p, orderEnv, orderID, 1, frames))
				if !d13Wait(t, proc, 10*time.Second, "丢回执场景动作执行", func() bool {
					return d13ActionCount(t, proc.control, p.DeviceID) >= before+2
				}) {
					t.Fatalf("丢回执场景动作未执行")
				}
				time.Sleep(300 * time.Millisecond)
				for _, st := range d13StatePayloads(t, cap, p.simTopic("state"), orderID) {
					if len(st.ActionStates) == 2 && st.Finished() {
						t.Errorf("丢回执场景仍发布了两动作终态: %+v", st.ActionStates)
					}
				}
				d13SetFault(t, proc.control, p.DeviceID, "")
			})

			// 9) 重复状态：每个状态报文重复发布，订单逻辑状态 5 条应为 10 条。
			t.Run(scenarioDuplicateState, func(t *testing.T) {
				d13SetFault(t, proc.control, p.DeviceID, "duplicate_state")
				orderID := p.Model + "-DUP-STATE"
				d13Publish(t, pub, p.simTopic("order"),
					toSimOrder(t, p, orderEnv, orderID, 1, []fixtureAction{pickFrame}))
				if !d13Wait(t, proc, 10*time.Second, "重复状态报文翻倍", func() bool {
					return len(d13StatePayloads(t, cap, p.simTopic("state"), orderID)) >= 10
				}) {
					t.Fatalf("重复状态未按预期翻倍: %d 条",
						len(d13StatePayloads(t, cap, p.simTopic("state"), orderID)))
				}
				time.Sleep(200 * time.Millisecond)
				if got := len(d13StatePayloads(t, cap, p.simTopic("state"), orderID)); got != 10 {
					t.Errorf("重复状态报文数 %d，期望 10", got)
				}
				d13SetFault(t, proc.control, p.DeviceID, "")
			})

			// 10) 乱序旧帧：终态后补发旧更新号状态，旧帧必须晚于终态到达。
			t.Run(scenarioOutOfOrder, func(t *testing.T) {
				d13SetFault(t, proc.control, p.DeviceID, "out_of_order")
				orderID := p.Model + "-OOO"
				d13Publish(t, pub, p.simTopic("order"),
					toSimOrder(t, p, orderEnv, orderID, 2, []fixtureAction{pickFrame}))
				// out_of_order 只递增计数、不写事件记录，按捕获到的旧更新号状态等待。
				if !d13Wait(t, proc, 10*time.Second, "乱序迟到状态", func() bool {
					for _, st := range d13StatePayloads(t, cap, p.simTopic("state"), orderID) {
						if st.OrderUpdateId == 1 {
							return true
						}
					}
					return false
				}) {
					t.Fatalf("乱序场景未产生迟到状态")
				}
				states := d13StatePayloads(t, cap, p.simTopic("state"), orderID)
				terminalIdx, staleIdx := -1, -1
				for i, st := range states {
					switch {
					case st.OrderUpdateId == 2 && st.Finished():
						terminalIdx = i
					case st.OrderUpdateId == 1:
						staleIdx = i
					}
				}
				if terminalIdx < 0 || staleIdx < 0 || staleIdx < terminalIdx {
					t.Errorf("乱序帧顺序异常: terminal=%d stale=%d states=%d", terminalIdx, staleIdx, len(states))
				}
				d13SetFault(t, proc.control, p.DeviceID, "")
			})

			// 主题隔离：本车型命名空间内只出现自身主题与自身订单前缀。
			topics, payloads := cap.snapshot()
			allowed := map[string]bool{
				p.simTopic("state"):      true,
				p.simTopic("connection"): true,
			}
			for i, topic := range topics {
				if !allowed[topic] {
					t.Errorf("车型 %s 收到非本车型主题 %q", p.Model, topic)
					continue
				}
				if topic != p.simTopic("state") {
					continue
				}
				var st simulator.StatePayload
				if err := json.Unmarshal([]byte(payloads[i]), &st); err != nil {
					continue
				}
				if st.OrderId != "" && !strings.HasPrefix(st.OrderId, p.Family) {
					t.Errorf("车型 %s 主题出现其他订单 %q", p.Model, st.OrderId)
				}
			}
		})
	}
}
