// Q01 六服务进程级闭环端到端：以独立二进制启动 rcs-core/rcs-lua/rcs-vda5050/
// rcs-periph/rcs-api/rcs-simulator 六进程 + 真 PostgreSQL + 嵌入式 MQTT broker，
// WMS 发布 load→wait→unload 任务，断言任务终态、车辆物理动作计数、预约释放、
// WMS 回调 finished 与车辆解绑（禁止用测试夹具替代进程内真实装配）。
//
// 运行前提：真 PG（RCS_TEST_PG_URL），test-e2e.sh 在依赖健康后设置该变量。

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

// e2eProcess 是 startBinary 启动的子进程句柄：保留日志路径、stderr 尾部与退出状态，
// 让就绪等待在子进程已退出时立即失败并带出现场证据，而不是干等满超时。
type e2eProcess struct {
	name       string
	cmd        *exec.Cmd
	stdoutPath string
	stderrPath string
	stderrTail *tailBuffer
	done       chan struct{}
	waitErr    error
}

// tailBuffer 只保留最近 limit 字节的写入内容，用于失败时回显子进程 stderr 尾部。
type tailBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

// newTailBuffer 构造保留最近 limit 字节的环形截断缓冲。
func newTailBuffer(limit int) *tailBuffer { return &tailBuffer{limit: limit} }

// Write 追加内容并裁剪到 limit 字节。
func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.limit {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.limit:]...)
	}
	return len(p), nil
}

// String 返回当前保留的内容。
func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// exited 返回子进程是否已退出及其退出错误（关闭 done 之前不读 waitErr，避免竞态）。
func (p *e2eProcess) exited() (bool, error) {
	select {
	case <-p.done:
		return true, p.waitErr
	default:
		return false, nil
	}
}

// detail 返回失败定位信息：进程状态、日志路径与 stderr 尾部。
func (p *e2eProcess) detail() string {
	state := "仍在运行"
	if ok, err := p.exited(); ok {
		state = fmt.Sprintf("已退出（%v）", err)
	}
	out := fmt.Sprintf("子进程 %s %s；stdout=%s stderr=%s", p.name, state, p.stdoutPath, p.stderrPath)
	if tail := strings.TrimSpace(p.stderrTail.String()); tail != "" {
		out += fmt.Sprintf("\n--- %s stderr 尾部 ---\n%s", p.name, tail)
	}
	return out
}

// startBinaryWithLines 构建并启动 cmd/<target> 二进制（环境变量透传 + 覆盖），测试结束
// SIGTERM；onLine 非空时逐行旁路读取 stdout（服务据此打印实际监听地址），stdout 同时
// 照常写入日志文件。进程日志写回 /tmp/rcs-e2e-logs（失败定位用，CI 作为工件上传）。
//
// 同名环境变量以先出现者为准（Go 在 Linux 上取 environ 首个匹配），调用方不要重复设置。
func startBinaryWithLines(t *testing.T, target string, env []string, onLine func(string)) *e2eProcess {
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
	p := &e2eProcess{
		name:       target,
		cmd:        cmd,
		stdoutPath: filepath.Join(logDir, target+".out.log"),
		stderrPath: filepath.Join(logDir, target+".err.log"),
		stderrTail: newTailBuffer(8 << 10),
		done:       make(chan struct{}),
	}
	logOut, err := os.Create(p.stdoutPath)
	if err != nil {
		t.Fatalf("创建日志文件失败: %v", err)
	}
	logErr, err := os.Create(p.stderrPath)
	if err != nil {
		t.Fatalf("创建日志文件失败: %v", err)
	}
	var pipeW *os.File
	if onLine != nil {
		pipeR, pipeWr, perr := os.Pipe()
		if perr != nil {
			t.Fatalf("创建标准输出管道失败: %v", perr)
		}
		pipeW = pipeWr
		cmd.Stdout = pipeWr
		go func() {
			defer pipeR.Close()
			scanner := bufio.NewScanner(pipeR)
			for scanner.Scan() {
				line := scanner.Text()
				_, _ = fmt.Fprintln(logOut, line)
				onLine(line)
			}
		}()
	} else {
		cmd.Stdout = logOut
	}
	cmd.Stderr = io.MultiWriter(logErr, p.stderrTail)
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 %s 失败: %v", target, err)
	}
	if pipeW != nil {
		_ = pipeW.Close() // 父进程只留读端，子进程退出后扫描器收到 EOF。
	}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		stopE2EProcess(p)
		_ = logOut.Close()
		_ = logErr.Close()
	})
	return p
}

// stopE2EProcess 发送 SIGTERM 并等待进程干净退出（等待由启动时的 goroutine 统一负责）。
func stopE2EProcess(p *e2eProcess) {
	if p.cmd.Process == nil {
		return
	}
	if ok, _ := p.exited(); ok {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// startServicePrinted 以 RCS_PRINT_ADDRS=1 启动 cmd/<target> 二进制，并从它的
// 地址打印行读回内核实际分配的监听地址（addrNames 是打印行名，如 "api-http"）。
//
// 服务端口一律用 127.0.0.1:0 交给内核在子进程 bind 瞬间分配：freePort 式预分配
// （listen→取地址→close）不构成端口保留，到子进程真正 bind 之间仍可能被本机其它
// 监听或出向连接占用，晚启动的进程 bind 失败即退出（#38 仿真器同款根因）。
func startServicePrinted(t *testing.T, target string, env []string,
	addrNames ...string) (map[string]string, *e2eProcess) {
	t.Helper()
	chans := make(map[string]chan string, len(addrNames))
	for _, name := range addrNames {
		chans[name] = make(chan string, 1)
	}
	full := append(append([]string(nil), env...), "RCS_PRINT_ADDRS=1")
	p := startBinaryWithLines(t, target, full, func(line string) {
		for name, ch := range chans {
			if v, ok := strings.CutPrefix(line, name+"-addr="); ok {
				select {
				case ch <- v:
				default:
				}
			}
		}
	})
	addrs := make(map[string]string, len(addrNames))
	for _, name := range addrNames {
		addrs[name] = waitPrintedAddr(t, chans[name], target+" "+name+" 监听地址", p)
	}
	return addrs, p
}

// tcpRelay 是测试进程持有的 TCP 转发端口，用来打断“服务互相需要对方动态地址”的
// 启动环：core 要 vda5050 地址、vda5050 要 core 地址；simulator 要 api 地址、
// api 又要仿真器真实回调地址。转发端口在 bind 时就确定且到测试结束都不关闭，
// 所以把“尚未启动的对端地址”先指向它是安全的（没有 freePort 的 listen→close
// 窗口），对端打印出真实地址后再用 SetTarget 接上真实目标。
type tcpRelay struct {
	name    string
	ln      net.Listener
	mu      sync.Mutex
	target  string
	lastErr error
	ready   chan struct{}
	once    sync.Once
}

// newTCPRelay 在 127.0.0.1:0 上监听并后台转发，返回可安全引用的地址。
func newTCPRelay(t *testing.T, name string) *tcpRelay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("分配 %s 转发端口失败: %v", name, err)
	}
	r := &tcpRelay{name: name, ln: ln, ready: make(chan struct{})}
	go r.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.lastErr != nil {
			t.Logf("%s 转发最后一次错误：%v", name, r.lastErr)
		}
	})
	return r
}

// Addr 返回转发端口地址（host:port）。
func (r *tcpRelay) Addr() string { return r.ln.Addr().String() }

// SetTarget 设置真实目标地址；目标出现前的连接会在就绪后自动接通（客户端按需重试）。
func (r *tcpRelay) SetTarget(addr string) {
	r.mu.Lock()
	r.target = addr
	r.mu.Unlock()
	r.once.Do(func() { close(r.ready) })
}

// noteErr 记录最后一次转发错误，由 Cleanup 在主协程回显（避免测试结束后打日志）。
func (r *tcpRelay) noteErr(err error) {
	r.mu.Lock()
	r.lastErr = err
	r.mu.Unlock()
}

// serve 接受连接，每条连接单独转发。
func (r *tcpRelay) serve() {
	for {
		conn, err := r.ln.Accept()
		if err != nil {
			return
		}
		go r.forward(conn)
	}
}

// forward 在目标地址就绪后建立上行连接并双向拷贝。
func (r *tcpRelay) forward(conn net.Conn) {
	defer conn.Close()
	select {
	case <-r.ready:
	case <-time.After(30 * time.Second):
		r.noteErr(fmt.Errorf("等待目标地址超时"))
		return
	}
	r.mu.Lock()
	target := r.target
	r.mu.Unlock()
	upstream, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		r.noteErr(fmt.Errorf("连接 %s 失败: %w", target, err))
		return
	}
	defer upstream.Close()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(upstream, conn); done <- struct{}{} }()
	go func() { _, _ = io.Copy(conn, upstream); done <- struct{}{} }()
	<-done
}

// startSimulatorPrinted 以 127.0.0.1:0 启动仿真器，返回其打印的实际控制/回调地址。
//
// 仿真器控制端口不能用 freePort 预分配：预分配（listen→close）与子进程实际 bind
// 之间存在 TOCTOU 窗口，而仿真器是六/七进程里最晚启动的一个（前面还有地图发布与
// 激活），窗口最大；端口一旦被本机其它监听或出向连接占用，子进程 bind 失败即退出，
// 就绪等待只能干等到超时（#32 run 50959665799）。让内核在 bind 瞬间分配并从
// RCS_SIM_PRINT_ADDRS=1 的打印行读回真实地址，可彻底消除该竞态。
func startSimulatorPrinted(t *testing.T, env []string) (controlAddr, callbackAddr string, p *e2eProcess) {
	t.Helper()
	controlCh := make(chan string, 1)
	callbackCh := make(chan string, 1)
	full := append(append([]string(nil), env...),
		"RCS_SIM_HTTP_ADDR=127.0.0.1:0",
		"RCS_SIM_CB_ADDR=127.0.0.1:0",
		"RCS_SIM_PRINT_ADDRS=1",
	)
	p = startBinaryWithLines(t, "rcs-simulator", full, func(line string) {
		if v, ok := strings.CutPrefix(line, "simulator-control-addr="); ok {
			select {
			case controlCh <- v:
			default:
			}
		}
		if v, ok := strings.CutPrefix(line, "simulator-callback-addr="); ok {
			select {
			case callbackCh <- v:
			default:
			}
		}
	})
	controlAddr = waitPrintedAddr(t, controlCh, "rcs-simulator 控制地址", p)
	// 打印行是完整 URL（含 scheme），统一成 host:port 与调用方拼接方式一致。
	callbackAddr = strings.TrimPrefix(waitPrintedAddr(t, callbackCh, "rcs-simulator 回调地址", p), "http://")
	return controlAddr, callbackAddr, p
}

// waitPrintedAddr 等待子进程打印的监听地址行；子进程退出或超时立即失败并带出证据。
// 超时预算与 waitTCP 一致（30s）：core/map 在打印前要先连库，慢机器上留出余量，
// 但进程已退出时仍然立即失败，不会静默等满。
func waitPrintedAddr(t *testing.T, ch <-chan string, what string, p *e2eProcess) string {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case v := <-ch:
			if v == "" {
				t.Fatalf("子进程未打印 %s：%s", what, p.detail())
			}
			return v
		case <-p.done:
			// 打印行可能已就绪但退出更快，先取一次再判定失败。
			select {
			case v := <-ch:
				if v != "" {
					return v
				}
			default:
			}
			t.Fatalf("等待 %s 失败：%s", what, p.detail())
		case <-timeout:
			t.Fatalf("等待 %s 超时：%s", what, p.detail())
		}
	}
}

// waitTCP 轮询 TCP 端口可连（进程监听就绪）；被监视的子进程已退出时立即失败。
func waitTCP(t *testing.T, addr, what string, watch ...*e2eProcess) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if detail := watchExitedDetail(watch); detail != "" {
			t.Fatalf("等待 %s 监听就绪失败（%s）：%s", what, addr, detail)
		}
		conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			conn.Close()
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("等待 %s 监听就绪超时: %s\n%s", what, addr, watchDetail(watch))
}

// watchExitedDetail 返回第一个已退出的被监视子进程证据（无则空串）。
func watchExitedDetail(watch []*e2eProcess) string {
	for _, p := range watch {
		if ok, _ := p.exited(); ok {
			return p.detail()
		}
	}
	return ""
}

// watchDetail 汇总被监视子进程的现场信息（无监视时为空串）。
func watchDetail(watch []*e2eProcess) string {
	var b strings.Builder
	for _, p := range watch {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(p.detail())
	}
	return b.String()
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
			 ON CONFLICT (site_id, activation_id, map_id, node_id) DO UPDATE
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
	// D+A 多订单续段：首段只到 B（P-01），B 点再申请 P-01→Q-01（C）授权；业务动作
	// 只挂在真正到达 C 的续段订单上。unload 目标 D-01 需要 Q-01→D-01 的授权边。
	// 段末等待点按核心口径必须与边终点同 ID（wait_point_id == end_node），否则
	// N1→P-01→Q-01 会被并成同一段，B 点续段（iteration=2）永远不会创建。
	seedGraphEdgeE2E(t, conn, siteID, "e1", "N1", "P-01", 2, "R-N1P01", "cg1", "P-01", 1)
	seedResourceAuthE2E(t, conn, siteID, "R-N1P01", 1, "cg1")
	seedGraphEdgeE2E(t, conn, siteID, "e2", "P-01", "Q-01", 2, "R-P01Q01", "cg2", "Q-01", 1)
	seedResourceAuthE2E(t, conn, siteID, "R-P01Q01", 1, "cg2")
	seedGraphEdgeE2E(t, conn, siteID, "e3", "Q-01", "D-01", 2, "R-Q01D01", "cg3", "D-01", 1)
	seedResourceAuthE2E(t, conn, siteID, "R-Q01D01", 1, "cg3")
	// D+A：订单 targetPose 与多跳续段都要求激活版本的地图几何（map-sim 与仿真一致）；
	// 地图版本用 16 位内容哈希（23Q0 §11.5：mapRevision 是内容指纹，不是序号），
	// 同时声明在激活清单与仿真车状态 maps[] 中（R02）。
	const mapRevision = "a1b2c3d4e5f60718"
	seedMapGeometryE2E(t, conn, siteID, mapRevision, map[string][2]float64{
		"N1": {1, 1}, "P-01": {3, 1}, "Q-01": {5, 1}, "D-01": {7, 1},
	})

	// 嵌入式 MQTT broker（车辆/适配器共用）。
	broker := startE2EBroker(t)

	// 七进程的入站端口一律交给内核在 bind 瞬间分配（127.0.0.1:0），再从各自
	// RCS_PRINT_ADDRS 打印行读回真实地址：预分配端口不构成保留，晚启动的进程
	// 仍可能被本机其它监听或出向连接抢走（#38 仿真器同款 TOCTOU）。
	//
	// 启动次序按“谁需要谁的真实地址”排列，并用测试持有的转发端口打断两处互为
	// 依赖的地址环（端口 bind 后全程不关闭，无 listen→close 窗口）：
	//   lua / periph 无依赖 → vda5050（需要 core 地址，core 尚未启动 → 转发端口）
	//   → core（需要 lua/vda5050/periph 已打印地址）→ map（需要 core）→ simulator
	//   （需要 api 地址，api 尚未启动 → 转发端口）→ api（需要 core 与仿真器真实
	//   回调地址）。
	coreRelay := newTCPRelay(t, "vda5050→core")
	apiRelay := newTCPRelay(t, "simulator→api")

	luaAddrs, luaProc := startServicePrinted(t, "rcs-lua", []string{
		"RCS_SITE_ID=" + siteID,
		"RCS_GRPC_ADDR=127.0.0.1:0",
		"RCS_LUA_ALLOWED_SITES=" + siteID,
	}, "lua-grpc")
	periphAddrs, periphProc := startServicePrinted(t, "rcs-periph", []string{
		"RCS_PERIPH_SITE_ID=" + siteID,
		"RCS_PERIPH_GRPC_ADDR=127.0.0.1:0",
		"RCS_PERIPH_DEVICES=door-01:gate",
	}, "periph-grpc")
	vdaAddrs, vdaProc := startServicePrinted(t, "rcs-vda5050", []string{
		"RCS_VDA_SITE_ID=" + siteID,
		"RCS_VDA_GRPC_ADDR=127.0.0.1:0",
		"RCS_VDA_MQTT_ADDR=" + broker,
		"RCS_VDA_NS=rcs/sim",
		"RCS_VDA_VEHICLES=sim-agv-21:2.1.0",
		// 显式声明夹具车型 SIM-01：地图版本能力来自 profile，未声明会落到
		// fallback（能力 NONE），带 revision 的类型化订单被能力门禁拒绝。
		"RCS_VDA_VEHICLE_TYPES=sim-agv-21=SIM-01",
		"RCS_CORE_ADDR=" + coreRelay.Addr(),
	}, "vda5050-grpc")
	coreAddrs, coreProc := startServicePrinted(t, "rcs-core", []string{
		"RCS_SITE_ID=" + siteID,
		"RCS_GRPC_ADDR=127.0.0.1:0",
		"RCS_PG_URL=" + testURL,
		"RCS_LUA_ADDR=" + luaAddrs["lua-grpc"],
		"RCS_ROBOT_ADDR=" + vdaAddrs["vda5050-grpc"],
		"RCS_PERIPH_ADDR=" + periphAddrs["periph-grpc"],
		"RCS_WORKER_INTERVAL_MS=200",
	}, "core-grpc")
	coreAddr := coreAddrs["core-grpc"]
	coreRelay.SetTarget(coreAddr)
	// 7 进程（23P0 v4.1）：api/core/map/lua/vda5050/periph + simulator；map 是独立
	// 服务，不能由仿真器顶替（地图编辑/发布/投影链必须真实存在）。
	mapAddrs, mapProc := startServicePrinted(t, "rcs-map", []string{
		"RCS_SITE_ID=" + siteID,
		"RCS_PG_URL=" + testURL,
		"RCS_MAP_HTTP_ADDR=127.0.0.1:0",
		"RCS_MAP_GRPC_ADDR=127.0.0.1:0",
	}, "map-http", "map-grpc")
	simCtrlAddr, simCBAddr, simProc := startSimulatorPrinted(t, []string{
		"RCS_SIM_SITE_ID=" + siteID,
		"RCS_SIM_WMS_CLIENT_ID=sim-wms-01",
		"RCS_SIM_API_ADDR=http://" + apiRelay.Addr(),
		"RCS_SIM_MQTT_ADDR=" + broker,
		"RCS_SIM_NS=rcs/sim",
		"RCS_SIM_VEHICLES=sim-agv-21:2.1.0",
		// R02：仿真车显式声明已装载地图版本（与激活清单 mapRevision 一致）。
		"RCS_SIM_MAP_VERSION=" + mapRevision,
	})
	apiAddrs, apiProc := startServicePrinted(t, "rcs-api", []string{
		"RCS_SITE_ID=" + siteID,
		"RCS_WMS_CLIENT_ID=sim-wms-01",
		"RCS_CORE_ADDR=" + coreAddr,
		"RCS_HTTP_ADDR=127.0.0.1:0",
		"RCS_WMS_CALLBACK_STATUS_URL=http://" + simCBAddr + "/external/v2.0/task/status",
		"RCS_WMS_CALLBACK_CLIENT_ID=RCS-01",
	}, "api-http")
	apiAddr := apiAddrs["api-http"]
	apiRelay.SetTarget(apiAddr)

	// 就绪等待：全部监听端口可连，且每个探针都带上对应子进程句柄——进程一旦退出
	// 立即失败并回显日志路径与 stderr 尾部，不再静默等满超时。
	for _, probe := range []struct {
		addr, what string
		proc       *e2eProcess
	}{
		{luaAddrs["lua-grpc"], "rcs-lua", luaProc},
		{periphAddrs["periph-grpc"], "rcs-periph", periphProc},
		{vdaAddrs["vda5050-grpc"], "rcs-vda5050", vdaProc},
		{coreAddr, "rcs-core", coreProc},
		{mapAddrs["map-grpc"], "rcs-map gRPC", mapProc},
		{mapAddrs["map-http"], "rcs-map HTTP", mapProc},
	} {
		waitTCP(t, probe.addr, probe.what, probe.proc)
	}
	waitTCP(t, apiAddr, "rcs-api", apiProc)
	waitTCP(t, simCtrlAddr, "rcs-simulator 控制", simProc)
	waitReady(t, "http://"+apiAddr+"/readyz", "rcs-api 就绪", apiProc)
	waitReady(t, "http://"+simCtrlAddr+"/readyz", "rcs-simulator 就绪", simProc)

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
		return n == 1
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
	waitCond(t, 90*time.Second, "任务终态 SUCCEEDED", func() bool {
		var state int32
		var wms string
		err := conn.QueryRow(ctx,
			`SELECT state, wms_state FROM rcs_core.tasks WHERE site_id=$1 AND external_task_id='E2E-T-1'`,
			siteID).Scan(&state, &wms)
		return err == nil && state == 9 && wms == "finished"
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

// waitReady 轮询健康探针直到 200；被监视的子进程已退出时立即失败。
func waitReady(t *testing.T, url, what string, watch ...*e2eProcess) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if detail := watchExitedDetail(watch); detail != "" {
			t.Fatalf("等待 %s 失败（%s）：%s", what, url, detail)
		}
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
	t.Fatalf("等待 %s 超时（%s）\n%s", what, url, watchDetail(watch))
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
