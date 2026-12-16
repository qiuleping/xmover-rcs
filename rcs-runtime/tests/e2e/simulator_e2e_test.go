// Package e2e 进程级端到端测试：以独立二进制启动 rcs-simulator，
// 通过控制 API 与 MQTT 验证 WMS 驱动、回调接收端、车辆与设施仿真的可重放闭环。
//
// 本用例自包含（嵌入式 MQTT broker），不依赖外部服务；test-e2e.sh 在依赖健康门禁后运行。
package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	mochiserver "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
)

// moduleRoot 从包目录向上定位模块根（go.mod 所在目录）。
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("获取工作目录失败: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("未找到模块根 go.mod")
		}
		dir = parent
	}
}

// startE2EBroker 启动嵌入式 MQTT broker。
func startE2EBroker(t *testing.T) string {
	t.Helper()
	svr := mochiserver.New(&mochiserver.Options{Logger: discardLogger()})
	if err := svr.AddHook(new(auth.AllowHook), nil); err != nil {
		t.Fatalf("注册 AllowHook 失败: %v", err)
	}
	l := listeners.NewTCP(listeners.Config{ID: "e2e", Address: "127.0.0.1:0"})
	if err := svr.AddListener(l); err != nil {
		t.Fatalf("添加监听失败: %v", err)
	}
	go func() { _ = svr.Serve() }()
	t.Cleanup(func() { _ = svr.Close() })
	return "tcp://" + l.Address()
}

// startSimulator 构建并启动 rcs-simulator 二进制，返回控制地址。
func startSimulator(t *testing.T, broker string) string {
	t.Helper()
	root := moduleRoot(t)
	bin := filepath.Join(t.TempDir(), "rcs-simulator")
	build := exec.Command("go", "build", "-o", bin, "./cmd/rcs-simulator")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("构建 rcs-simulator 失败: %v\n%s", err, out)
	}

	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		"RCS_SIM_SITE_ID=sim-site",
		"RCS_SIM_WMS_CLIENT_ID=sim-wms-01",
		"RCS_SIM_MQTT_ADDR="+broker,
		"RCS_SIM_HTTP_ADDR=127.0.0.1:0",
		"RCS_SIM_CB_ADDR=127.0.0.1:0",
		"RCS_SIM_SEED=20261216",
		"RCS_SIM_PRINT_ADDRS=1",
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("读取标准输出失败: %v", err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 rcs-simulator 失败: %v", err)
	}
	t.Cleanup(func() { stopSimulator(cmd) })

	// 单扫描器解析 stdout 中打印的实际监听地址。
	controlCh := make(chan string, 1)
	cbCh := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Text()
			if v, ok := strings.CutPrefix(line, "simulator-control-addr="); ok {
				controlCh <- v
			}
			if v, ok := strings.CutPrefix(line, "simulator-callback-addr="); ok {
				cbCh <- v
			}
		}
	}()
	control := waitChannel(t, controlCh, "控制地址")
	waitChannel(t, cbCh, "回调地址")
	return control
}

// waitChannel 等待地址通道或超时。
func waitChannel(t *testing.T, ch <-chan string, what string) string {
	t.Helper()
	select {
	case v := <-ch:
		if v == "" {
			t.Fatalf("仿真器未打印 %s", what)
		}
		return v
	case <-time.After(15 * time.Second):
		t.Fatalf("等待仿真器 %s 超时", what)
		return ""
	}
}

// stopSimulator 发送 SIGTERM 并等待进程干净退出。
func stopSimulator(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
	}
}

// controlJSON 调用控制 API 并解析 JSON 响应。
func controlJSON(t *testing.T, method, url string, body any) map[string]any {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("调用控制 API 失败: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

// TestSimulatorBinaryE2E 进程级验证：车辆订单执行、统计与设施故障注入、干净退出。
func TestSimulatorBinaryE2E(t *testing.T) {
	broker := startE2EBroker(t)
	control := startSimulator(t, broker)

	// 就绪探针可用。
	var ready bool
	for i := 0; i < 50; i++ {
		resp, err := http.Get("http://" + control + "/readyz")
		if err == nil {
			resp.Body.Close()
			ready = resp.StatusCode == http.StatusOK
			if ready {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatal("仿真器未就绪")
	}

	// 等待仿真车辆在 broker 上线（异步连接），避免订单发布在订阅之前丢失。
	var vehicleOnline bool
	for i := 0; i < 100; i++ {
		stats := controlJSON(t, "GET", "http://"+control+"/api/v1/sim/stats", nil)
		if vehicles, ok := stats["vehicles"].([]any); ok && len(vehicles) > 0 {
			if connected, ok := vehicles[0].(map[string]any)["connected"].(bool); ok && connected {
				vehicleOnline = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !vehicleOnline {
		t.Fatal("仿真车辆未上线")
	}

	// 订阅车辆状态主题，发布订单并等待终态。
	capture := make(chan string, 64)
	opts := mqtt.NewClientOptions().AddBroker(broker).SetClientID("e2e-sub").SetConnectTimeout(5 * time.Second)
	sub := mqtt.NewClient(opts)
	if tok := sub.Connect(); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("订阅客户端连接失败: %v", tok.Error())
	}
	defer sub.Disconnect(50)
	if tok := sub.Subscribe("rcs/sim/state/+", 1, func(_ mqtt.Client, m mqtt.Message) {
		capture <- string(m.Payload())
	}); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("订阅状态主题失败: %v", tok.Error())
	}

	order := map[string]any{
		"headerId": 1, "timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"version": "2.1.0", "orderId": "E2E-ORD-1", "orderUpdateId": 1,
		"nodes": []map[string]any{
			{"nodeId": "N1", "sequenceId": 0, "released": true, "position": map[string]any{"x": 1, "y": 1, "theta": 0, "mapId": "map-sim"}},
		},
		"edges": []any{},
		"actions": []map[string]any{
			{"actionId": "a1", "actionType": "load", "blockingType": "HARD"},
		},
	}
	raw, _ := json.Marshal(order)
	pub := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(broker).SetClientID("e2e-pub").SetConnectTimeout(5 * time.Second))
	if tok := pub.Connect(); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("发布客户端连接失败: %v", tok.Error())
	}
	if tok := pub.Publish("rcs/sim/order/sim-agv-21", 1, false, raw); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("发布订单失败: %v", tok.Error())
	}
	pub.Disconnect(50)

	// 等待终态状态报文。
	deadline := time.Now().Add(10 * time.Second)
	finished := false
	for time.Now().Before(deadline) && !finished {
		select {
		case payload := <-capture:
			var st struct {
				OrderId       string `json:"orderId"`
				OrderUpdateId int    `json:"orderUpdateId"`
				Driving       bool   `json:"driving"`
				ActionStates  []struct {
					ActionStatus string `json:"actionStatus"`
				} `json:"actionStates"`
			}
			if json.Unmarshal([]byte(payload), &st) == nil && st.OrderId == "E2E-ORD-1" &&
				!st.Driving && len(st.ActionStates) == 1 && st.ActionStates[0].ActionStatus == "FINISHED" {
				finished = true
			}
		case <-time.After(2 * time.Second):
		}
	}
	if !finished {
		t.Fatal("未收到车辆终态状态报文")
	}

	// 控制 API 统计：动作计数为 1。
	stats := controlJSON(t, "GET", "http://"+control+"/api/v1/sim/stats", nil)
	actions := stats["actions"].(map[string]any)
	if n := actions["sim-agv-21"]; n != float64(1) {
		t.Errorf("车辆动作计数 %v，期望 1", n)
	}

	// 设施故障注入：电梯卡住后命令被拒（409），解除后恢复。
	_ = controlJSON(t, "POST", "http://"+control+"/api/v1/sim/facilities/elev-01/fault", map[string]any{"fault": "stuck"})
	req, _ := http.NewRequest("POST", "http://"+control+"/api/v1/sim/facilities/elev-01/command", bytes.NewBufferString(`{"action":"call"}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("电梯命令调用失败: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("电梯卡住后命令应返回 409，实际 %d", resp.StatusCode)
	}
	_ = controlJSON(t, "POST", "http://"+control+"/api/v1/sim/facilities/elev-01/fault", map[string]any{"fault": ""})
	resp, err = http.DefaultClient.Post("http://"+control+"/api/v1/sim/facilities/elev-01/command",
		"application/json", bytes.NewBufferString(`{"action":"call"}`))
	if err != nil {
		t.Fatalf("电梯恢复命令调用失败: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("电梯解除故障后命令应成功，实际 %d", resp.StatusCode)
	}

	// 场景重放：重复消息去重（此前已执行 E2E-ORD-1，重复订单只再执行一次）。
	sc := controlJSON(t, "POST", "http://"+control+"/api/v1/sim/scenario", map[string]any{"name": "repeat_order"})
	if _, ok := sc["error"]; ok {
		t.Fatalf("场景重放失败: %v", sc["error"])
	}
	stats = controlJSON(t, "GET", "http://"+control+"/api/v1/sim/stats", nil)
	if n := stats["actions"].(map[string]any)["sim-agv-21"]; n != float64(2) {
		t.Errorf("重复消息后动作计数 %v，期望 2（两个订单各一次）", n)
	}

	// 健康探针正常。
	resp, err = http.Get("http://" + control + "/healthz")
	if err != nil {
		t.Fatalf("健康探针失败: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("健康探针状态 %d，期望 200", resp.StatusCode)
	}
}

// discardLogger 返回丢弃日志的 slog.Logger。
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
