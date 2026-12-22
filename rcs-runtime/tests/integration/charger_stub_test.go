package integration

// D12-P3 充电桩集成测试的真实 socket 夹具：UDP 上报/控制回环桩替身与 TCP 轮询桩替身。
// 只使用 127.0.0.1 与随机端口，不替换传输层——来源隔离、拆包粘包、回显重同步和断连
// 恢复只有走真实 socket 才有验证意义（24 §4.1、§11「不得用 mock 绕过传输」）。

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"rcs.local/runtime/internal/periph/charger"
)

// chargerSite 是充电桩集成用例统一站点标识。
const chargerSite = "site-a"

// chargerTestPort 申请回环空闲端口（复用 PG 夹具的 freePort）。
func chargerTestPort(t *testing.T) int {
	t.Helper()
	port, err := freePort()
	if err != nil {
		t.Fatalf("申请回环空闲端口失败: %v", err)
	}
	return port
}

// chargerStatus 构造 17 字节状态帧（官方夹具构造函数，生产路径只有解码）。
func chargerStatus(st charger.Status) []byte { return charger.EncodeStatus(st) }

// udpChargerStub 是 UDP 实体桩替身：绑定独立端口作为"设备端"，既接收驱动发往
// Endpoint 的控制帧，又从同一端口向驱动监听端口上报状态帧，因此驱动的来源白名单
// 校验与字节级控制断言都在真实数据报上完成。
type udpChargerStub struct {
	t      *testing.T
	conn   *net.UDPConn
	port   int
	frames chan []byte

	mu     sync.Mutex
	driver *net.UDPAddr
	closed bool
}

// newUDPChargerStub 在回环随机端口建立桩替身并启动控制帧接收循环。
func newUDPChargerStub(t *testing.T) *udpChargerStub {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("充电桩替身绑定 UDP 失败: %v", err)
	}
	s := &udpChargerStub{
		t: t, conn: conn, port: conn.LocalAddr().(*net.UDPAddr).Port,
		frames: make(chan []byte, 64),
	}
	go s.readLoop()
	t.Cleanup(s.close)
	return s
}

// readLoop 持续接收驱动控制帧并送入断言通道（不解释帧内容，保持原始字节）。
func (s *udpChargerStub) readLoop() {
	buf := make([]byte, 512)
	for {
		n, _, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			return // 已关闭：由 close 收尾。
		}
		frame := make([]byte, n)
		copy(frame, buf[:n])
		select {
		case s.frames <- frame:
		default: // 断言通道满时丢弃，避免桩替身阻塞驱动读取。
		}
	}
}

// pointAt 记录驱动 UDP 监听端口，后续状态帧发往该地址。
func (s *udpChargerStub) pointAt(t *testing.T, listenPort int) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.driver = &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: listenPort}
}

// send 从桩替身端口（即配置的上报来源）发送一帧原始状态报文。
func (s *udpChargerStub) send(t *testing.T, frame []byte) {
	t.Helper()
	s.mu.Lock()
	target := s.driver
	s.mu.Unlock()
	if target == nil {
		t.Fatal("桩替身尚未指向驱动监听端口")
	}
	if _, err := s.conn.WriteToUDP(frame, target); err != nil {
		t.Fatalf("桩替身上报状态失败: %v", err)
	}
}

// nextControl 读取下一条驱动控制帧；超时即失败。
func (s *udpChargerStub) nextControl(t *testing.T, timeout time.Duration) []byte {
	t.Helper()
	select {
	case frame := <-s.frames:
		return frame
	case <-time.After(timeout):
		t.Fatalf("等待驱动控制帧超时（%s）", timeout)
		return nil
	}
}

// assertNoControl 断言窗口期内驱动没有产生任何物理写（零字节）。
func (s *udpChargerStub) assertNoControl(t *testing.T, wait time.Duration) {
	t.Helper()
	select {
	case frame := <-s.frames:
		t.Fatalf("期望零物理写，实际收到控制帧 % X", frame)
	case <-time.After(wait):
	}
}

// close 关闭桩替身 socket（重复调用安全）。
func (s *udpChargerStub) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	_ = s.conn.Close()
}

// rogueUDP 是白名单外来源：用另一个回环端口发送合法状态帧，验证来源隔离。
type rogueUDP struct{ conn *net.UDPConn }

// newRogueUDP 建立白名单外的上报来源。
func newRogueUDP(t *testing.T) *rogueUDP {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("未知来源 socket 建立失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &rogueUDP{conn: conn}
}

// sendTo 从白名单外端口向驱动监听端口发送一帧合法状态报文。
func (r *rogueUDP) sendTo(t *testing.T, frame []byte, listenPort int) {
	t.Helper()
	target := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: listenPort}
	if _, err := r.conn.WriteToUDP(frame, target); err != nil {
		t.Fatalf("未知来源上报失败: %v", err)
	}
}

// tcpQuery 是 TCP 桩替身记录的一次查询（含连接序号，用于断言断连后重新查询）。
type tcpQuery struct {
	ConnNo  int
	QueryNo int
	Frame   []byte
}

// tcpChargerStub 是 TCP 实体桩替身：监听回环端口并接受驱动的轮询连接，
// 每次收到 8 字节查询帧后按用例脚本回写原始字节（可拆包、粘包、夹带回显）。
type tcpChargerStub struct {
	t       *testing.T
	ln      net.Listener
	port    int
	queries chan tcpQuery

	mu      sync.Mutex
	respond func(conn net.Conn, connNo, queryNo int)
	conns   map[net.Conn]struct{}
	seq     int
	closed  bool
}

// newTCPChargerStub 建立 TCP 桩替身并启动 accept 循环。
func newTCPChargerStub(t *testing.T) *tcpChargerStub {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("充电桩替身监听 TCP 失败: %v", err)
	}
	s := &tcpChargerStub{
		t: t, ln: ln, port: ln.Addr().(*net.TCPAddr).Port,
		queries: make(chan tcpQuery, 64), conns: make(map[net.Conn]struct{}),
	}
	go s.serve()
	t.Cleanup(s.close)
	return s
}

// setRespond 注册查询应答脚本；脚本在每连接 goroutine 内执行，不得调用 t.Fatalf。
func (s *tcpChargerStub) setRespond(fn func(conn net.Conn, connNo, queryNo int)) {
	s.mu.Lock()
	s.respond = fn
	s.mu.Unlock()
}

// serve 接受连接并为每条连接串行读取 8 字节查询帧。
func (s *tcpChargerStub) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return // 监听已关闭。
		}
		s.mu.Lock()
		s.seq++
		connNo := s.seq - 1
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		go s.handle(conn, connNo)
	}
}

// handle 读取查询帧并按当前脚本应答；连接断开即退出。
func (s *tcpChargerStub) handle(conn net.Conn, connNo int) {
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		_ = conn.Close()
	}()
	buf := make([]byte, 8)
	for queryNo := 0; ; queryNo++ {
		if _, err := io.ReadFull(conn, buf); err != nil {
			return
		}
		frame := make([]byte, len(buf))
		copy(frame, buf)
		select {
		case s.queries <- tcpQuery{ConnNo: connNo, QueryNo: queryNo, Frame: frame}:
		default:
		}
		s.mu.Lock()
		fn := s.respond
		s.mu.Unlock()
		if fn != nil {
			fn(conn, connNo, queryNo)
		}
	}
}

// dropConns 断开当前所有连接（模拟现场断链），监听保持以接受重连。
func (s *tcpChargerStub) dropConns() {
	s.mu.Lock()
	conns := make([]net.Conn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

// nextQuery 读取下一条查询帧；超时即失败。
func (s *tcpChargerStub) nextQuery(t *testing.T, timeout time.Duration) tcpQuery {
	t.Helper()
	select {
	case q := <-s.queries:
		return q
	case <-time.After(timeout):
		t.Fatalf("等待驱动查询帧超时（%s）", timeout)
		return tcpQuery{}
	}
}

// close 关闭监听与在途连接（重复调用安全）。
func (s *tcpChargerStub) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	conns := make([]net.Conn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()
	_ = s.ln.Close()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

// newUDPChargerDriver 建立走真实 UDP 回环的实体桩驱动；mutate 用于按用例覆盖配置。
func newUDPChargerDriver(t *testing.T, stub *udpChargerStub,
	mutate func(*charger.Config)) *charger.Driver {
	t.Helper()
	listenPort := chargerTestPort(t)
	cfg := charger.Config{
		SiteID: chargerSite, DeviceID: "charge-01", ProfileID: "charger.legacyUdp.v1",
		Enabled: true, Transport: charger.TransportUDP, ChargingType: charger.ChargingTypeTouch,
		Endpoint: charger.Endpoint{Host: "127.0.0.1", Port: stub.port},
		Listen: &charger.UDPListen{
			Host: "127.0.0.1", Port: listenPort,
			AllowedSources: []charger.Endpoint{{Host: "127.0.0.1", Port: stub.port}},
		},
		StaleAfter: 5 * time.Second, IOTimeout: 500 * time.Millisecond,
		StartTimeout: 2 * time.Second, StopTimeout: 2 * time.Second,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	d, err := charger.New(cfg)
	if err != nil {
		t.Fatalf("构造充电桩驱动失败: %v", err)
	}
	if err := d.Open(context.Background()); err != nil {
		t.Fatalf("打开充电桩 UDP 传输失败: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	stub.pointAt(t, listenPort)
	return d
}

// newTCPChargerDriver 建立走真实 TCP 回环的实体桩驱动（轮询连接由驱动主动建立）。
func newTCPChargerDriver(t *testing.T, stub *tcpChargerStub,
	mutate func(*charger.Config)) *charger.Driver {
	t.Helper()
	cfg := charger.Config{
		SiteID: chargerSite, DeviceID: "charge-01", ProfileID: "charger.legacyTcp.v1",
		Enabled: true, Transport: charger.TransportTCP, ChargingType: charger.ChargingTypeTouch,
		Endpoint:   charger.Endpoint{Host: "127.0.0.1", Port: stub.port},
		StaleAfter: 5 * time.Second, IOTimeout: 400 * time.Millisecond,
		PollInterval: 40 * time.Millisecond,
		StartTimeout: 2 * time.Second, StopTimeout: 2 * time.Second,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	d, err := charger.New(cfg)
	if err != nil {
		t.Fatalf("构造充电桩驱动失败: %v", err)
	}
	if err := d.Open(context.Background()); err != nil {
		t.Fatalf("打开充电桩 TCP 传输失败: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// waitChargerObs 轮询驱动观测直到条件成立；超时报告最后一次观测。
func waitChargerObs(t *testing.T, d *charger.Driver, desc string,
	cond func(charger.Observation) bool) charger.Observation {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if obs := d.Observe(); cond(obs) {
			return obs
		}
		time.Sleep(5 * time.Millisecond)
	}
	obs := d.Observe()
	status := "nil"
	if obs.Status != nil {
		status = "present"
	}
	t.Fatalf("%s 超时：阶段=%s 质量=%s 帧=%v 坏帧=%d 观测时间=%s 状态=%s",
		desc, obs.Phase, obs.Quality, obs.LastBadFrame, obs.BadFrames,
		obs.ObservedAt.Format(time.RFC3339Nano), status)
	return obs
}
