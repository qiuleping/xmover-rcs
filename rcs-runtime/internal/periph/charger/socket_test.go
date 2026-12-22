package charger

// 传输层单测（P-10 的设备侧判据）：UDP 数据报边界与来源白名单、坏帧不刷新状态、
// TCP 17 字节拆包重组与断连恢复。真实回环 socket，不经过 Modbus。

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"
)

// frameCollector 收集传输层上报的状态帧（来源 + 时间）。
type frameCollector struct {
	mu     sync.Mutex
	frames [][]byte
	source []string
}

// collect 记录一条上报帧。
func (c *frameCollector) collect(frame []byte, source string, _ time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frames = append(c.frames, append([]byte(nil), frame...))
	c.source = append(c.source, source)
}

// snapshot 返回已收集帧的副本。
func (c *frameCollector) snapshot() ([][]byte, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	frames := make([][]byte, len(c.frames))
	copy(frames, c.frames)
	sources := make([]string, len(c.source))
	copy(sources, c.source)
	return frames, sources
}

// waitFrames 等待收集到期望数量的帧。
func (c *frameCollector) waitFrames(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		frames, _ := c.snapshot()
		if len(frames) >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	frames, _ := c.snapshot()
	t.Fatalf("等待 %d 帧超时，实际 %d 帧", want, len(frames))
}

// freeUDPPort 申请一个空闲 UDP 端口。
func freeUDPPort(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("申请端口失败: %v", err)
	}
	port := conn.LocalAddr().(*net.UDPAddr).Port
	_ = conn.Close()
	return port
}

// TestUDPFiltersBadFramesAndSources 断言 16/18 字节、错 CRC 都被驱动丢弃且不刷新
// 采集时间，未知来源的合法帧被来源白名单隔离（P-10）。
func TestUDPFiltersBadFramesAndSources(t *testing.T) {
	listenPort := freeUDPPort(t)
	cfg := touchConfig()
	cfg.Listen = &UDPListen{Host: "127.0.0.1", Port: listenPort}
	cfg.Endpoint = Endpoint{Host: "127.0.0.1", Port: freeUDPPort(t)}

	// 先绑定来源 socket 取得固定端口，再写入白名单（模拟现场确认固定来源端口）。
	allowed, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("绑定白名单来源失败: %v", err)
	}
	defer allowed.Close()
	allowedPort := allowed.LocalAddr().(*net.UDPAddr).Port
	cfg.Listen.AllowedSources = []Endpoint{{Host: "127.0.0.1", Port: allowedPort}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("配置校验失败: %v", err)
	}

	d, err := New(cfg)
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}
	if err := d.Open(context.Background()); err != nil {
		t.Fatalf("打开 UDP 驱动失败: %v", err)
	}
	defer d.Close()

	target := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: listenPort}
	valid := EncodeStatus(Status{RobotOnPlace: true, ActuatorHome: true})

	// 坏帧：16 字节、18 字节、错 CRC 均不得刷新状态。
	badCRC := append([]byte(nil), valid...)
	badCRC[16] ^= 0xFF
	for _, frame := range [][]byte{valid[:FrameLenStatus-1], append(append([]byte{}, valid...), 0x00), badCRC} {
		if _, err := allowed.WriteToUDP(frame, target); err != nil {
			t.Fatalf("发送坏帧失败: %v", err)
		}
	}
	// 未知来源发合法帧：来源隔离丢弃，不计数也不刷新。
	unknown, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("绑定未知来源失败: %v", err)
	}
	defer unknown.Close()
	if _, err := unknown.WriteToUDP(valid, target); err != nil {
		t.Fatalf("发送未知来源帧失败: %v", err)
	}

	// 白名单来源发合法帧：只有这一帧应刷新状态。
	if _, err := allowed.WriteToUDP(valid, target); err != nil {
		t.Fatalf("发送合法帧失败: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		obs := d.Observe()
		if obs.Quality == QualityFresh && obs.BadFrames >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	obs := d.Observe()
	if obs.Quality != QualityFresh || obs.Status == nil {
		t.Fatalf("合法帧应刷新状态: %+v", obs)
	}
	if !obs.Status.RobotOnPlace || !obs.Status.ActuatorHome {
		t.Fatalf("状态位错误: %+v", obs.Status)
	}
	if obs.BadFrames != 3 {
		t.Fatalf("应有 3 条坏帧被丢弃，实际 %d", obs.BadFrames)
	}
	if obs.Phase != PhaseIdle {
		t.Fatalf("未授权前不应推进阶段，得到 %s", obs.Phase)
	}
}

// TestUDPRejectsDuplicateSourceBeforeBind 断言来源重复即使监听端口可用也拒绝启用（零 socket）。
func TestUDPRejectsDuplicateSourceBeforeBind(t *testing.T) {
	cfg := touchConfig()
	cfg.Listen = &UDPListen{
		Host: "127.0.0.1", Port: freeUDPPort(t),
		AllowedSources: []Endpoint{
			{Host: "127.0.0.1", Port: 8091},
			{Host: "127.0.0.1", Port: 8091},
		},
	}
	cfg.Endpoint = Endpoint{Host: "127.0.0.1", Port: 8091}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("来源重复应拒绝配置")
	}
	if _, err := startUDP(cfg, func([]byte, string, time.Time) {}); err == nil {
		t.Fatalf("非法配置不得建立 socket")
	}
}

// TestTCPReassemblesSplitFrame 断言 17 字节状态帧分三次返回仍能准确重组，
// 控制回显噪声不会污染帧边界（P-10）。
func TestTCPReassemblesSplitFrame(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	valid := EncodeStatus(Status{RobotOnPlace: true, ActuatorHome: true})
	serverErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		query := make([]byte, FrameLenCommand)
		if _, err := readFull(conn, query); err != nil {
			serverErr <- err
			return
		}
		// 先回一个非状态回显（噪声），再分三段发送 17 字节状态帧。
		if _, err := conn.Write([]byte{0x01, 0x05}); err != nil {
			serverErr <- err
			return
		}
		for _, part := range [][]byte{valid[:5], valid[5:12], valid[12:]} {
			if _, err := conn.Write(part); err != nil {
				serverErr <- err
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		serverErr <- nil
		// 保持连接：等待客户端关闭。
		time.Sleep(200 * time.Millisecond)
	}()

	cfg := touchConfig()
	cfg.Transport = TransportTCP
	cfg.Endpoint = Endpoint{Host: "127.0.0.1", Port: port}
	cfg.PollInterval = 20 * time.Millisecond
	cfg.IOTimeout = time.Second
	collector := &frameCollector{}
	client, err := startTCP(cfg, collector.collect)
	if err != nil {
		t.Fatalf("启动 TCP 客户端失败: %v", err)
	}
	defer client.Close()
	collector.waitFrames(t, 1)
	if err := <-serverErr; err != nil {
		t.Fatalf("服务端交互失败: %v", err)
	}
	frames, sources := collector.snapshot()
	if len(frames) != 1 {
		t.Fatalf("应重组出 1 帧，实际 %d 帧", len(frames))
	}
	st, err := DecodeStatus(frames[0])
	if err != nil {
		t.Fatalf("重组帧解码失败: %v", err)
	}
	if !st.RobotOnPlace || !st.ActuatorHome {
		t.Fatalf("重组帧状态位错误: %+v", st)
	}
	if sources[0] != net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) {
		t.Fatalf("来源记录不一致: %s", sources[0])
	}
}

// TestTCPReconnectsAfterDisconnect 断言断连后自动重连并重新取得全量快照（P-10）。
func TestTCPReconnectsAfterDisconnect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	first := EncodeStatus(Status{RobotOnPlace: true, Charging: true})
	second := EncodeStatus(Status{RobotOnPlace: true, ActuatorHome: true})
	serve := func(status []byte, closeAfter bool) error {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		defer conn.Close()
		query := make([]byte, FrameLenCommand)
		if _, err := readFull(conn, query); err != nil {
			return err
		}
		if _, err := conn.Write(status); err != nil {
			return err
		}
		if closeAfter {
			return nil // 主动断开：触发客户端重连。
		}
		time.Sleep(200 * time.Millisecond)
		return nil
	}
	errCh := make(chan error, 2)
	go func() { errCh <- serve(first, true) }()
	go func() {
		time.Sleep(300 * time.Millisecond) // 等客户端退避重连。
		errCh <- serve(second, false)
	}()

	cfg := touchConfig()
	cfg.Transport = TransportTCP
	cfg.Endpoint = Endpoint{Host: "127.0.0.1", Port: port}
	cfg.PollInterval = 20 * time.Millisecond
	cfg.IOTimeout = time.Second
	collector := &frameCollector{}
	client, err := startTCP(cfg, collector.collect)
	if err != nil {
		t.Fatalf("启动 TCP 客户端失败: %v", err)
	}
	defer client.Close()
	collector.waitFrames(t, 2)
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("服务端交互失败: %v", err)
		}
	}
	frames, _ := collector.snapshot()
	if len(frames) < 2 {
		t.Fatalf("重连后应再次取得快照，实际 %d 帧", len(frames))
	}
	firstStatus, err := DecodeStatus(frames[0])
	if err != nil {
		t.Fatalf("首帧解码失败: %v", err)
	}
	lastStatus, err := DecodeStatus(frames[len(frames)-1])
	if err != nil {
		t.Fatalf("末帧解码失败: %v", err)
	}
	if !firstStatus.Charging || !lastStatus.ActuatorHome || lastStatus.Charging {
		t.Fatalf("重连前后状态不符: first=%+v last=%+v", firstStatus, lastStatus)
	}
}

// TestTCPSendControlWithoutConnection 断言未连接时控制帧明确失败（不伪造成功）。
func TestTCPSendControlWithoutConnection(t *testing.T) {
	cfg := touchConfig()
	cfg.Transport = TransportTCP
	cfg.Endpoint = Endpoint{Host: "127.0.0.1", Port: freeUDPPort(t)} // 无监听方，连接必然失败。
	cfg.IOTimeout = 50 * time.Millisecond
	client, err := startTCP(cfg, func([]byte, string, time.Time) {})
	if err != nil {
		t.Fatalf("启动 TCP 客户端失败: %v", err)
	}
	defer client.Close()
	frame, err := EncodeCommand(CommandStart)
	if err != nil {
		t.Fatalf("编码失败: %v", err)
	}
	if err := client.SendControl(context.Background(), frame); err == nil {
		t.Fatalf("未连接时必须返回错误")
	}
}

// readFull 读取固定长度字节（服务端夹具用）。
func readFull(conn net.Conn, buf []byte) (int, error) {
	read := 0
	for read < len(buf) {
		n, err := conn.Read(buf[read:])
		if err != nil {
			return read, err
		}
		read += n
	}
	return read, nil
}
