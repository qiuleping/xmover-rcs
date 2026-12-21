// Q01 六服务进程级闭环端到端：以独立二进制启动 rcs-core/rcs-lua/rcs-vda5050/
// rcs-periph/rcs-api/rcs-simulator 六进程 + 真 PostgreSQL + 嵌入式 MQTT broker，
// WMS 发布 load→wait→unload 任务，断言任务终态、车辆物理动作计数、预约释放、
// WMS 回调 finished 与车辆解绑（禁止用测试夹具替代进程内真实装配）。
//
// 运行前提：真 PG（RCS_TEST_PG_URL），test-e2e.sh 在依赖健康后设置该变量。

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// startBinary 构建并启动 cmd/<target> 二进制（环境变量透传 + 覆盖），测试结束 SIGTERM。
// 进程日志写回 t.TempDir（失败定位用，避免与测试输出交错）。
func startBinary(t *testing.T, target string, env []string) {
	t.Helper()
	root := moduleRoot(t)
	bin := filepath.Join(t.TempDir(), target)
	build := exec.Command("go", "build", "-o", bin, "./cmd/"+target)
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("构建 %s 失败: %v\n%s", target, err, out)
	}
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), env...)
	logDir := "/tmp/rcs-e2e-logs"
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatalf("创建日志目录失败: %v", err)
	}
	logOut, err := os.Create(filepath.Join(logDir, target+".out.log"))
	if err != nil {
		t.Fatalf("创建日志文件失败: %v", err)
	}
	logErr, err := os.Create(filepath.Join(logDir, target+".err.log"))
	if err != nil {
		t.Fatalf("创建日志文件失败: %v", err)
	}
	cmd.Stdout = logOut
	cmd.Stderr = logErr
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 %s 失败: %v", target, err)
	}
	t.Cleanup(func() {
		stopE2EProcess(cmd)
		_ = logOut.Close()
		_ = logErr.Close()
	})
}

// stopE2EProcess 发送 SIGTERM 并等待进程干净退出。
func stopE2EProcess(cmd *exec.Cmd) {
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

// freePort 预分配一个可用监听地址（host:port，供进程固定监听）。
func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("分配端口失败: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// waitTCP 轮询 TCP 端口可连（进程监听就绪）。
func waitTCP(t *testing.T, addr, what string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			conn.Close()
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("等待 %s 监听就绪超时: %s", what, addr)
}

// waitCond 轮询条件直到超时（失败时报告等待目标）。
func waitCond(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("等待 %s 超时（%v）", what, timeout)
}

// ---------- 种子（真 PG） ----------

func seedDomainE2E(t *testing.T, conn *pgx.Conn, siteID, domainID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.scheduling_domains (domain_id, site_id, state)
		 VALUES ($1,$2,'active') ON CONFLICT (domain_id) DO NOTHING`,
		domainID, siteID); err != nil {
		t.Fatalf("插入调度域失败: %v", err)
	}
}

func seedVehicleE2E(t *testing.T, conn *pgx.Conn, siteID, vehicleID, domainID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.vehicles (vehicle_id, site_id, current_domain_id)
		 VALUES ($1,$2,$3) ON CONFLICT (vehicle_id) DO UPDATE SET current_domain_id=$3`,
		vehicleID, siteID, domainID); err != nil {
		t.Fatalf("插入车辆失败: %v", err)
	}
}

func seedGraphEdgeE2E(t *testing.T, conn *pgx.Conn, siteID, edgeID, start, end string,
	costSec float64, resourceID, conflictGroup, waitPoint string, waitCap int32) {
	t.Helper()
	ctx := context.Background()
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.scheduling_graph
		 (site_id, graph_version, edge_id, start_node, end_node, cost_seconds,
		  resource_id, conflict_group_id, wait_point_id, wait_capacity)
		 VALUES ($1,'v1',$2,$3,$4,$5,$6,$7,$8,$9)
		 ON CONFLICT (site_id, graph_version, edge_id) DO NOTHING`,
		siteID, edgeID, start, end, costSec, resourceID, conflictGroup, waitPoint, waitCap); err != nil {
		t.Fatalf("插入调度图边失败: %v", err)
	}
}

func seedResourceAuthE2E(t *testing.T, conn *pgx.Conn, siteID, resourceID string, capacity int, conflictGroup string) {
	t.Helper()
	ctx := context.Background()
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.resource_authorizations
		 (site_id, physical_resource_id, authorization_version, state, capacity_unit, conflict_group_id)
		 VALUES ($1,$2,1,'RELEASED',$3,$4)
		 ON CONFLICT (site_id, physical_resource_id) DO UPDATE
		 SET capacity_unit=$3, conflict_group_id=$4, state='RELEASED'`,
		siteID, resourceID, capacity, conflictGroup); err != nil {
		t.Fatalf("插入资源父行失败: %v", err)
	}
}

// seedMapGeometryE2E 投影生效激活与节点真实几何（D+A：订单 targetPose 只来自
// map_node_poses；几何缺失时核心拒绝下发，不再用车辆位姿占位）。
// mapRevision 与位姿同源：来自激活清单 versions.mapRevision，订单声明它，车端
// 状态 maps[] 必须声明同版本（R02 ACC-R02-03）。
func seedMapGeometryE2E(t *testing.T, conn *pgx.Conn, siteID, mapRevision string,
	nodes map[string][2]float64) {
	t.Helper()
	ctx := context.Background()
	const activationID = "act-e2e"
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.active_activation (site_id, activation_id, release_id)
		 VALUES ($1,$2,'rel-e2e')
		 ON CONFLICT (site_id) DO UPDATE
		 SET activation_id=$2, release_id='rel-e2e', updated_at=now()`,
		siteID, activationID); err != nil {
		t.Fatalf("插入生效激活指针失败: %v", err)
	}
	// 任务受理时锁定激活版本；清单版本供订单声明地图版本（R02）。
	if _, err := conn.Exec(ctx,
		`INSERT INTO rcs_core.activations
		 (activation_id, site_id, release_id, manifest, state, requested_by)
		 VALUES ($1,$2,'rel-e2e',$3::jsonb,'active','e2e')
		 ON CONFLICT (activation_id) DO UPDATE SET manifest=$3::jsonb`,
		activationID, siteID,
		`{"versions":{"releaseId":"rel-e2e","mapRevision":"`+mapRevision+`"}}`); err != nil {
		t.Fatalf("插入激活清单失败: %v", err)
	}
	for nodeID, xy := range nodes {
		if _, err := conn.Exec(ctx,
			`INSERT INTO rcs_core.map_node_poses
			 (site_id, activation_id, map_id, node_id, frame_id, x_m, y_m, heading_rad,
			  map_revision)
			 VALUES ($1,$2,'map-sim',$3,$3,$4,$5,0,$6)
			 ON CONFLICT (site_id, activation_id, node_id) DO UPDATE
			 SET x_m=$4, y_m=$5, map_revision=$6`,
			siteID, activationID, nodeID, xy[0], xy[1], mapRevision); err != nil {
			t.Fatalf("插入节点位姿投影失败: %v", err)
		}
	}
}

// wmsPublish 以 V2.13 信封向 rcs-api 发布任务（载荷与协议契约一致）。
func wmsPublish(t *testing.T, apiAddr, clientID, id, priority string, tasks []map[string]any) map[string]any {
	t.Helper()
	body := map[string]any{
		"ReqId":    "E2E-" + id,
		"ClientId": clientID,
		"ReqTime":  time.Now().UTC().Format("2006-01-02T15:04:05.9999999"),
		"Data":     map[string]any{"Id": id, "Priority": priority, "Tasks": tasks},
	}
	raw, _ := json.Marshal(body)
	resp, err := http.Post("http://"+apiAddr+"/ep/rcs/v2.0/task", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("WMS 发布失败: %v", err)
	}
	defer resp.Body.Close()
	var env map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("解析发布响应失败: %v", err)
	}
	return env
}

// TestSixServiceClosedLoopE2E 六服务进程级闭环：WMS 发布 load→wait→unload，
// 断言任务 SUCCEEDED、车辆动作 load/unload 各一次、资源预约释放、
// WMS 回调收到 finished 与车辆解绑。
func TestSixServiceClosedLoopE2E(t *testing.T) {
	if os.Getenv("RCS_TEST_PG_URL") == "" {
		t.Skip("未设置 RCS_TEST_PG_URL，跳过六服务进程级端到端")
	}
	const siteID = "sim-site"
	ctx := context.Background()

	// 真 PG：一次性临时库 + 全量迁移 + 调度种子（车辆 sim-agv-21 初始图节点 N1）。
	testURL := newTestDB(t, testPGURL(t))
	conn := pgxE2EConn(t, testURL)
	applyE2EMigrations(t, conn)
	seedDomainE2E(t, conn, siteID, "domain-1")
	seedVehicleE2E(t, conn, siteID, "sim-agv-21", "domain-1")
	seedGraphEdgeE2E(t, conn, siteID, "e1", "N1", "P-01", 2, "R-N1P01", "cg1", "WP-P01", 1)
	seedResourceAuthE2E(t, conn, siteID, "R-N1P01", 1, "cg1")
	// D+A 多订单续段：首段只到 B（P-01），B 点再申请 P-01→Q-01（C）授权；业务动作
	// 只挂在真正到达 C 的续段订单上。unload 目标 D-01 需要 Q-01→D-01 的授权边。
	seedGraphEdgeE2E(t, conn, siteID, "e2", "P-01", "Q-01", 2, "R-P01Q01", "cg2", "WP-Q01", 1)
	seedResourceAuthE2E(t, conn, siteID, "R-P01Q01", 1, "cg2")
	seedGraphEdgeE2E(t, conn, siteID, "e3", "Q-01", "D-01", 2, "R-Q01D01", "cg3", "WP-D01", 1)
	seedResourceAuthE2E(t, conn, siteID, "R-Q01D01", 1, "cg3")
	// D+A：订单 targetPose 与多跳续段都要求激活版本的地图几何（map-sim 与仿真一致）；
	// 地图版本 sim-map-v1 同时声明在激活清单与仿真车状态 maps[] 中（R02）。
	const mapRevision = "sim-map-v1"
	seedMapGeometryE2E(t, conn, siteID, mapRevision, map[string][2]float64{
		"N1": {1, 1}, "P-01": {3, 1}, "Q-01": {5, 1}, "D-01": {7, 1},
	})

	// 嵌入式 MQTT broker（车辆/适配器共用）。
	broker := startE2EBroker(t)

	// 预分配全部监听端口（进程固定监听，避免日志解析依赖）。
	luaAddr := freePort(t)
	periphAddr := freePort(t)
	vdaAddr := freePort(t)
	coreAddr := freePort(t)
	apiAddr := freePort(t)
	simCtrlAddr := freePort(t)
	simCBAddr := freePort(t)

	// 六进程启动：lua → periph → core → vda5050 → simulator → api。
	// core 需要 lua/机器人/外设地址；vda5050 与 periph 通过 RCS_CORE_ADDR 上报；
	// api 需要 core 地址与仿真器回调接收端地址；仿真器 WMS 驱动指向 api。
	startBinary(t, "rcs-lua", []string{
		"RCS_SITE_ID=" + siteID,
		"RCS_GRPC_ADDR=" + luaAddr,
		"RCS_LUA_ALLOWED_SITES=" + siteID,
	})
	startBinary(t, "rcs-periph", []string{
		"RCS_PERIPH_SITE_ID=" + siteID,
		"RCS_PERIPH_GRPC_ADDR=" + periphAddr,
		"RCS_PERIPH_DEVICES=door-01:gate",
	})
	startBinary(t, "rcs-core", []string{
		"RCS_SITE_ID=" + siteID,
		"RCS_GRPC_ADDR=" + coreAddr,
		"RCS_PG_URL=" + testURL,
		"RCS_LUA_ADDR=" + luaAddr,
		"RCS_ROBOT_ADDR=" + vdaAddr,
		"RCS_PERIPH_ADDR=" + periphAddr,
		"RCS_WORKER_INTERVAL_MS=200",
	})
	startBinary(t, "rcs-vda5050", []string{
		"RCS_VDA_SITE_ID=" + siteID,
		"RCS_VDA_GRPC_ADDR=" + vdaAddr,
		"RCS_VDA_MQTT_ADDR=" + broker,
		"RCS_VDA_NS=rcs/sim",
		"RCS_VDA_VEHICLES=sim-agv-21:2.1.0",
		"RCS_CORE_ADDR=" + coreAddr,
	})
	startBinary(t, "rcs-simulator", []string{
		"RCS_SIM_SITE_ID=" + siteID,
		"RCS_SIM_WMS_CLIENT_ID=sim-wms-01",
		"RCS_SIM_API_ADDR=http://" + apiAddr,
		"RCS_SIM_CB_ADDR=" + simCBAddr,
		"RCS_SIM_HTTP_ADDR=" + simCtrlAddr,
		"RCS_SIM_MQTT_ADDR=" + broker,
		"RCS_SIM_NS=rcs/sim",
		"RCS_SIM_VEHICLES=sim-agv-21:2.1.0",
		// R02：仿真车显式声明已装载地图版本（与激活清单 mapRevision 一致）。
		"RCS_SIM_MAP_VERSION=" + mapRevision,
	})
	startBinary(t, "rcs-api", []string{
		"RCS_SITE_ID=" + siteID,
		"RCS_WMS_CLIENT_ID=sim-wms-01",
		"RCS_CORE_ADDR=" + coreAddr,
		"RCS_HTTP_ADDR=" + apiAddr,
		"RCS_WMS_CALLBACK_STATUS_URL=http://" + simCBAddr + "/external/v2.0/task/status",
		"RCS_WMS_CALLBACK_CLIENT_ID=RCS-01",
	})

	// 就绪等待：全部监听端口可连；api 与仿真器探针返回 200。
	for _, probe := range []struct{ addr, what string }{
		{luaAddr, "rcs-lua"}, {periphAddr, "rcs-periph"}, {coreAddr, "rcs-core"},
		{vdaAddr, "rcs-vda5050"}, {apiAddr, "rcs-api"}, {simCtrlAddr, "rcs-simulator 控制"},
	} {
		waitTCP(t, probe.addr, probe.what)
	}
	waitReady(t, "http://"+apiAddr+"/readyz", "rcs-api 就绪")
	waitReady(t, "http://"+simCtrlAddr+"/readyz", "rcs-simulator 就绪")

	// 核心闭环前置：仿真车上线并把位置图节点 N1 上报到核心 device_states，
	// 调度候选依赖车辆位置可达（Q01 验收前提，禁止夹具替代）。
	waitCond(t, 60*time.Second, "仿真车位置上报核心", func() bool {
		var frame string
		_ = conn.QueryRow(ctx,
			`SELECT snapshot::text FROM rcs_core.device_states WHERE site_id=$1 AND device_id='sim-agv-21'`,
			siteID).Scan(&frame)
		// protojson 输出带空格（"frameId": "N1"）。
		return strings.Contains(frame, `"frameId": "N1"`)
	})

	// WMS 发布 load→wait→unload：load 目标 C（Q-01）使路线拆成 A→B（段订单）与
	// B→C（续段订单），车辆必须在 B 点申请下一段授权后继续；unload 目标 D-01。
	env := wmsPublish(t, apiAddr, "sim-wms-01", "E2E-T-1", "normal", []map[string]any{
		{"Type": "load", "Station": "Q-01", "Layer": 1},
		{"Type": "wait", "Station": "Q-01", "Layer": 1},
		{"Type": "unload", "Station": "D-01", "Layer": 1},
	})
	if v, _ := env["IsSuccess"].(bool); !v {
		t.Fatalf("WMS 发布被拒: %+v", env)
	}

	// 断言 0（D+A 续段）：首段 A→B 到达后必须确认本段并为同一 WMS 步骤创建续段意图，
	// 且此刻任务仍是 RUNNING（段成功不等于任务成功）。
	var taskID string
	startedAt := time.Now()
	diagDumped := false
	waitCond(t, 90*time.Second, "B 点续段意图创建", func() bool {
		if err := conn.QueryRow(ctx,
			`SELECT task_id FROM rcs_core.tasks
			 WHERE site_id=$1 AND external_task_id='E2E-T-1'`, siteID).Scan(&taskID); err != nil {
			return false
		}
		var n int
		_ = conn.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.command_intents
			 WHERE site_id=$1 AND task_id=$2 AND step_key='load-1' AND iteration=2`,
			siteID, taskID).Scan(&n)
		if n == 1 {
			return true
		}
		if time.Since(startedAt) > 15*time.Second && !diagDumped {
			diagDumped = true
			dumpE2EDiag(t, conn, siteID, taskID)
		}
		return false
	})
	var runningState int32
	if err := conn.QueryRow(ctx,
		`SELECT state FROM rcs_core.tasks WHERE site_id=$1 AND task_id=$2`,
		siteID, taskID).Scan(&runningState); err != nil {
		t.Fatalf("查询任务状态失败: %v", err)
	}
	if rcsv1.TaskState(runningState) != rcsv1.TaskState_TASK_RUNNING {
		t.Errorf("D+A：首段成功与续段创建时任务必须保持 RUNNING，实际 %d", runningState)
	}

	// 断言 1：任务终态 SUCCEEDED（state=9）且 WMS 投影 finished。
	succStart := time.Now()
	diagDumped2 := false
	waitCond(t, 90*time.Second, "任务终态 SUCCEEDED", func() bool {
		var state int32
		var wms string
		err := conn.QueryRow(ctx,
			`SELECT state, wms_state FROM rcs_core.tasks WHERE site_id=$1 AND external_task_id='E2E-T-1'`,
			siteID).Scan(&state, &wms)
		if err == nil && state == 9 && wms == "finished" {
			return true
		}
		if time.Since(succStart) > 20*time.Second && !diagDumped2 {
			diagDumped2 = true
			t.Logf("DIAG task state=%d wms=%s", state, wms)
			dumpE2EDiag(t, conn, siteID, taskID)
		}
		return false
	})

	// 断言 1b（Q-08 段键）：同一 WMS 步骤恰好两段，第一段 A→B 为段订单且已确认，
	// 第二段 B→C 用新订单键（s2）并在到达目标后挂业务动作。
	seg1Key := "RO-" + taskID + "-load-1-s1"
	seg2Key := "RO-" + taskID + "-load-1-s2"
	assertSegmentRowE2E(t, conn, siteID, seg1Key, 1, "confirmed", true, "N1", "P-01")
	assertSegmentRowE2E(t, conn, siteID, seg2Key, 2, "confirmed", false, "P-01", "Q-01")
	if n := queryCountE2E(t, conn,
		`SELECT count(*) FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND task_id=$2 AND step_key='load-1'`, siteID, taskID); n != 2 {
		t.Errorf("Q-08：同一 WMS 步骤应恰好两段订单，实际 %d 段", n)
	}
	// 段键三处一致：order_authorization.order_key = order_sequence_state.robot_order_key
	// = send_attempts.protocol_ref.orderId。
	if n := queryCountE2E(t, conn,
		`SELECT count(*) FROM rcs_core.order_sequence_state
		 WHERE site_id=$1 AND robot_order_key IN ($2,$3)
		   AND last_confirmed_seq > 0`, siteID, seg1Key, seg2Key); n != 2 {
		t.Errorf("Q-08：两段订单序号状态都应确认，实际 %d 条", n)
	}

	// 断言 2：车辆物理动作 pick/drop 各一次（核心业务动作按车型能力映射）（records：kind=action）。
	waitCond(t, 30*time.Second, "车辆动作计数", func() bool {
		cnt := simActionCounts(t, simCtrlAddr)
		return cnt["pick"] == 1 && cnt["drop"] == 1
	})

	// 断言 3：车辆解绑（任务终态后 assigned_task_id 置空）。
	waitCond(t, 30*time.Second, "车辆解绑", func() bool {
		var assigned *string
		err := conn.QueryRow(ctx,
			`SELECT assigned_task_id FROM rcs_core.vehicles WHERE site_id=$1 AND vehicle_id='sim-agv-21'`,
			siteID).Scan(&assigned)
		return err == nil && (assigned == nil || *assigned == "")
	})

	// 断言 4：资源预约释放（无活跃预约残留）。
	waitCond(t, 30*time.Second, "资源预约释放", func() bool {
		var n int
		_ = conn.QueryRow(ctx,
			`SELECT count(*) FROM rcs_core.resource_reservations
			 WHERE site_id=$1 AND state IN ('RESERVED','ENTER_GRANTED','OCCUPIED','UNKNOWN')`,
			siteID).Scan(&n)
		return n == 0
	})

	// 断言 5：WMS 回调接收端收到 finished 状态回传并入账，且恰好一次。
	waitCond(t, 60*time.Second, "WMS 回调 finished", func() bool {
		stats := controlJSON(t, "GET", "http://"+simCtrlAddr+"/api/v1/sim/stats", nil)
		recv, ok := stats["receiver"].(map[string]any)
		if !ok {
			return false
		}
		return recv["received"].(float64) >= 1 && simBookingFinished(t, simCtrlAddr, "E2E-T-1")
	})
	if n := simBookingFinishedCount(t, simCtrlAddr, "E2E-T-1"); n != 1 {
		t.Errorf("业务断言：finished 回传必须恰好一次，实际 %d 次", n)
	}
}

// dumpE2EDiag 输出续段卡住时的关键证据（临时诊断用）。
func dumpE2EDiag(t *testing.T, conn *pgx.Conn, siteID, taskID string) {
	t.Helper()
	ctx := context.Background()
	var node, pose, faults []byte
	_ = conn.QueryRow(ctx,
		`SELECT snapshot->>'lastNodeId', snapshot->'pose', snapshot->'faults'
		 FROM rcs_core.device_states WHERE site_id=$1 AND device_id='sim-agv-21'`,
		siteID).Scan(&node, &pose, &faults)
	t.Logf("DIAG device lastNodeId=%s pose=%s faults=%s", node, pose, faults)
	rows, err := conn.Query(ctx,
		`SELECT order_key, segment_seq, segment_state, from_node_id, to_node_id,
		        target_pose->>'stepPartial'
		 FROM rcs_core.order_authorization WHERE site_id=$1 AND task_id=$2
		 ORDER BY segment_seq`, siteID, taskID)
	if err == nil {
		for rows.Next() {
			var key, state, from, to string
			var seq int
			var partial *string
			_ = rows.Scan(&key, &seq, &state, &from, &to, &partial)
			t.Logf("DIAG segment key=%s seq=%d state=%s %s->%s partial=%v",
				key, seq, state, from, to, partial)
		}
		rows.Close()
	}
	rows2, err := conn.Query(ctx,
		`SELECT command_id, attempt_no, disposition, protocol_ref->>'orderId'
		 FROM rcs_core.send_attempts WHERE site_id=$1 AND device_id='sim-agv-21'
		 ORDER BY command_id, attempt_no`, siteID)
	if err == nil {
		for rows2.Next() {
			var cmd, disp, orderID string
			var attempt int
			_ = rows2.Scan(&cmd, &attempt, &disp, &orderID)
			t.Logf("DIAG attempt cmd=%s n=%d disp=%s order=%s", cmd, attempt, disp, orderID)
		}
		rows2.Close()
	}
	rows3, err := conn.Query(ctx,
		`SELECT iteration, state, result_state, command_id FROM rcs_core.command_intents
		 WHERE site_id=$1 AND task_id=$2 AND step_key='load-1' ORDER BY iteration`,
		siteID, taskID)
	if err == nil {
		for rows3.Next() {
			var iteration int
			var state, result, cmd string
			_ = rows3.Scan(&iteration, &state, &result, &cmd)
			t.Logf("DIAG intent iter=%d state=%s result=%s cmd=%s", iteration, state, result, cmd)
		}
		rows3.Close()
	}
}

// assertSegmentRowE2E 断言订单授权段行的段序、状态、段语义与进出口节点。
func assertSegmentRowE2E(t *testing.T, conn *pgx.Conn, siteID, orderKey string,
	wantSeq int, wantState string, wantPartial bool, wantFrom, wantTo string) {
	t.Helper()
	var seq int
	var state, fromNode, toNode string
	var partial *bool
	if err := conn.QueryRow(context.Background(),
		`SELECT segment_seq, segment_state, from_node_id, to_node_id,
		        (target_pose->>'stepPartial')::boolean
		 FROM rcs_core.order_authorization
		 WHERE site_id=$1 AND order_key=$2`, siteID, orderKey).
		Scan(&seq, &state, &fromNode, &toNode, &partial); err != nil {
		t.Fatalf("读取续段行失败(%s): %v", orderKey, err)
	}
	if seq != wantSeq || state != wantState {
		t.Errorf("%s：段序/状态应为 %d/%s，实际 %d/%s", orderKey, wantSeq, wantState, seq, state)
	}
	if partial == nil || *partial != wantPartial {
		t.Errorf("%s：stepPartial 应为 %v，实际 %v", orderKey, wantPartial, partial)
	}
	if fromNode != wantFrom || toNode != wantTo {
		t.Errorf("%s：进出口应为 %s→%s，实际 %s→%s", orderKey, wantFrom, wantTo, fromNode, toNode)
	}
}

// queryCountE2E 返回计数查询结果（失败返回 -1，便于断言直接失败）。
func queryCountE2E(t *testing.T, conn *pgx.Conn, query string, args ...any) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("计数查询失败: %v", err)
	}
	return n
}

// simBookingFinishedCount 返回回调接收端入账的 finished 次数（业务断言“恰好一次”）。
func simBookingFinishedCount(t *testing.T, ctrlAddr, taskID string) int {
	t.Helper()
	var payload struct {
		Records []struct {
			Kind    string `json:"kind"`
			Subject string `json:"subject"`
			Detail  string `json:"detail"`
		} `json:"records"`
	}
	resp, err := http.Get("http://" + ctrlAddr + "/api/v1/sim/records")
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	n := 0
	for _, r := range payload.Records {
		if r.Kind == "booking" && r.Subject == "status:"+taskID && strings.HasPrefix(r.Detail, "finished ") {
			n++
		}
	}
	return n
}

// waitReady 轮询健康探针直到 200。
func waitReady(t *testing.T, url, what string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && strings.Contains(string(body), "ready") {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("等待 %s 超时", what)
}

// simActionCounts 从仿真器 records 统计车辆物理动作类型计数（kind=action）。
func simActionCounts(t *testing.T, ctrlAddr string) map[string]int {
	t.Helper()
	out := map[string]int{}
	var payload struct {
		Records []struct {
			Kind    string `json:"kind"`
			Subject string `json:"subject"`
			Detail  string `json:"detail"`
		} `json:"records"`
	}
	resp, err := http.Get("http://" + ctrlAddr + "/api/v1/sim/records")
	if err != nil {
		return out
	}
	defer resp.Body.Close()
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	for _, r := range payload.Records {
		if r.Kind == "action" && r.Subject == "sim-agv-21" {
			out[r.Detail]++
		}
	}
	return out
}

// simBookingFinished 判断回调接收端已入账 finished 状态（booking 记录）。
func simBookingFinished(t *testing.T, ctrlAddr, taskID string) bool {
	t.Helper()
	var payload struct {
		Records []struct {
			Kind    string `json:"kind"`
			Subject string `json:"subject"`
			Detail  string `json:"detail"`
		} `json:"records"`
	}
	resp, err := http.Get("http://" + ctrlAddr + "/api/v1/sim/records")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	for _, r := range payload.Records {
		if r.Kind == "booking" && r.Subject == "status:"+taskID && strings.HasPrefix(r.Detail, "finished ") {
			return true
		}
	}
	return false
}
