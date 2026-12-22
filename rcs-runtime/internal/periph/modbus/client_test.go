package modbus

// D12-P2 传输层单测：用回环测试 PLC（testplc）验证真实 socket 上的报文往返（P-02）、
// 写优先、单连接串行、限流背压、超时/坏帧后的重连与恢复。测试只连 127.0.0.1 随机端口，
// 不依赖外部 PLC；-race 由 CI 执行（本机无 cgo 工具链）。

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"rcs.local/runtime/internal/periph/modbus/testplc"
)

// newTestPLC 启动回环测试 PLC 并在用例结束时关闭。
func newTestPLC(t *testing.T) *testplc.PLC {
	t.Helper()
	plc, err := testplc.New()
	if err != nil {
		t.Fatalf("启动测试 PLC: %v", err)
	}
	t.Cleanup(func() { _ = plc.Close() })
	return plc
}

// newTestClient 构造客户端并在用例结束时关闭。
func newTestClient(t *testing.T, endpoint string, opts Options) *Client {
	t.Helper()
	client, err := NewClient(endpoint, opts)
	if err != nil {
		t.Fatalf("构造客户端: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// fastOptions 是单测用的短超时参数：回环网络无需长等待，队列留出余量。
func fastOptions() Options {
	return Options{
		DialTimeout:    200 * time.Millisecond,
		ConnectTimeout: 500 * time.Millisecond,
		CommTimeout:    300 * time.Millisecond,
		QueueDepth:     32,
	}
}

// waitFor 在超时内等待条件成立，避免用固定 sleep 造成偶发。
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("等待条件超时（%s）", timeout)
}

// TestClientFrameRoundTripP02 覆盖 P-02：§3.3 报文经真实 socket 往返，发送字节与
// 协议层编码逐字节一致，非 1 unitId、FC06/FC16 单字写与 RemoteIO FC16 两字写
// 都落到正确从站与地址。
func TestClientFrameRoundTripP02(t *testing.T) {
	plc := newTestPLC(t)
	const unitID uint8 = 7 // 非 1 unitId：验证 unitId 不被写死
	plc.SetRegisters(unitID, 0x001A, []uint16{0x0004, 0x0001})
	plc.SetRegisters(unitID, 0x0001, []uint16{0x0024, 0x0001, 0x0000, 0x0001, 0x0001})
	client := newTestClient(t, plc.Addr(), fastOptions())
	if client.Endpoint() != plc.Addr() {
		t.Fatalf("客户端端点 %q，期望 %q", client.Endpoint(), plc.Addr())
	}
	ctx := context.Background()

	gate, err := client.ReadHolding(ctx, unitID, 0x001A, 2)
	if err != nil {
		t.Fatalf("门1读状态: %v", err)
	}
	if !slices.Equal(gate, []uint16{0x0004, 0x0001}) {
		t.Fatalf("门1状态 %v", gate)
	}
	if err := client.WriteSingle(ctx, unitID, 0x001B, CmdBit0); err != nil {
		t.Fatalf("门1开门 FC06: %v", err)
	}
	if err := client.WriteSingle(ctx, unitID, 0x001B, CmdBit1); err != nil {
		t.Fatalf("门1关门 FC06: %v", err)
	}
	if err := client.WriteMultiple(ctx, unitID, RemoteIOOutputStart, []uint16{1, 0}); err != nil {
		t.Fatalf("RemoteIO FC16: %v", err)
	}
	if err := client.WriteMultiple(ctx, unitID, 0x003C, []uint16{CmdBit0}); err != nil {
		t.Fatalf("输送线单字 FC16: %v", err)
	}
	lift, err := client.ReadHolding(ctx, unitID, 0x0001, 5)
	if err != nil {
		t.Fatalf("电梯1读取: %v", err)
	}
	if !slices.Equal(lift, []uint16{0x0024, 0x0001, 0x0000, 0x0001, 0x0001}) {
		t.Fatalf("电梯1状态 %v", lift)
	}

	// 逐字节复核：按 PLC 实收事务号重编码，应与收到的原始字节完全一致。
	want := []struct {
		name string
		req  Request
	}{
		{"门1读状态", ReadHolding{UnitID: unitID, Start: 0x001A, Quantity: 2}},
		{"门1开门", WriteSingle{UnitID: unitID, Address: 0x001B, Value: CmdBit0}},
		{"门1关门", WriteSingle{UnitID: unitID, Address: 0x001B, Value: CmdBit1}},
		{"RemoteIO 写开门", WriteMultiple{UnitID: unitID, Start: RemoteIOOutputStart, Values: []uint16{1, 0}}},
		{"输送线取货", WriteMultiple{UnitID: unitID, Start: 0x003C, Values: []uint16{CmdBit0}}},
		{"电梯1读5字", ReadHolding{UnitID: unitID, Start: 0x0001, Quantity: 5}},
	}
	records := plc.Requests()
	if len(records) != len(want) {
		t.Fatalf("PLC 收到 %d 条请求，期望 %d 条", len(records), len(want))
	}
	for i, tc := range want {
		rec := records[i]
		if rec.UnitID != unitID {
			t.Fatalf("%s unitId=%d，期望 %d", tc.name, rec.UnitID, unitID)
		}
		if rec.Function != tc.req.Expect().Function {
			t.Fatalf("%s 功能码 0x%02X，期望 0x%02X", tc.name, rec.Function, tc.req.Expect().Function)
		}
		switch req := tc.req.(type) {
		case ReadHolding:
			req.TransactionID = rec.TransactionID
			expect, err := req.Encode()
			if err != nil {
				t.Fatalf("%s 重编码: %v", tc.name, err)
			}
			if !bytes.Equal(rec.Raw, expect) {
				t.Fatalf("%s 发送字节\n得到 %x\n期望 %x", tc.name, rec.Raw, expect)
			}
		case WriteSingle:
			req.TransactionID = rec.TransactionID
			expect, err := req.Encode()
			if err != nil {
				t.Fatalf("%s 重编码: %v", tc.name, err)
			}
			if !bytes.Equal(rec.Raw, expect) {
				t.Fatalf("%s 发送字节\n得到 %x\n期望 %x", tc.name, rec.Raw, expect)
			}
		case WriteMultiple:
			req.TransactionID = rec.TransactionID
			expect, err := req.Encode()
			if err != nil {
				t.Fatalf("%s 重编码: %v", tc.name, err)
			}
			if !bytes.Equal(rec.Raw, expect) {
				t.Fatalf("%s 发送字节\n得到 %x\n期望 %x", tc.name, rec.Raw, expect)
			}
		}
	}
	if got := plc.Get(unitID, 0x001B); got != CmdBit1 {
		t.Fatalf("门1命令字 %d，期望 %d", got, CmdBit1)
	}
	if got := plc.Get(unitID, RemoteIOOutputStart); got != 1 {
		t.Fatalf("RemoteIO 输出首字 %d，期望 1", got)
	}
	if got := plc.Get(unitID, RemoteIOOutputStart+1); got != 0 {
		t.Fatalf("RemoteIO 输出次字 %d，期望 0", got)
	}
	if got := plc.Get(unitID, 0x003C); got != CmdBit0 {
		t.Fatalf("输送线握手字 %d", got)
	}
	if got := len(plc.Writes()); got != 4 {
		t.Fatalf("PLC 写入请求 %d 条，期望 4 条", got)
	}
	if got := client.Generation(); got != 1 {
		t.Fatalf("连接代次 %d，期望首次建链为 1", got)
	}
}

// TestClientRateLimit 覆盖连接级限流：相邻请求间隔不小于 MinInterval。
func TestClientRateLimit(t *testing.T) {
	plc := newTestPLC(t)
	opts := fastOptions()
	opts.MinInterval = 20 * time.Millisecond
	client := newTestClient(t, plc.Addr(), opts)
	ctx := context.Background()
	start := time.Now()
	for i := 0; i < 3; i++ {
		if _, err := client.ReadHolding(ctx, 1, 0x001A, 2); err != nil {
			t.Fatalf("第 %d 次读取: %v", i, err)
		}
	}
	if elapsed := time.Since(start); elapsed < 2*opts.MinInterval {
		t.Fatalf("3 次读取耗时 %s，未体现 %s 的限流间隔", elapsed, opts.MinInterval)
	}
	if got := client.Stats().Requests; got != 3 {
		t.Fatalf("请求计数 %d，期望 3", got)
	}
}

// TestClientWritePriority 覆盖写优先：一个慢读在途时排入多个读与一个写，
// 写必须在下一个回合优先出队，不能排在一串轮询读之后。
func TestClientWritePriority(t *testing.T) {
	plc := newTestPLC(t)
	plc.SetLatency(80 * time.Millisecond)
	client := newTestClient(t, plc.Addr(), fastOptions())
	ctx := context.Background()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := client.ReadHolding(ctx, 1, 0x001A, 2); err != nil {
			t.Errorf("首个读失败: %v", err)
		}
	}()
	waitFor(t, time.Second, func() bool { return plc.Stats().Requests == 1 })

	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := client.ReadHolding(ctx, 1, 0x001A, 2); err != nil {
				t.Errorf("轮询读失败: %v", err)
			}
		}()
	}
	// 给读请求足够时间入队，确保写是“后来者”而不是本来就排在队首。
	time.Sleep(15 * time.Millisecond)
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := client.WriteSingle(ctx, 1, 0x001B, CmdBit0); err != nil {
			t.Errorf("写请求失败: %v", err)
		}
	}()
	wg.Wait()

	records := plc.Requests()
	if len(records) != 10 {
		t.Fatalf("PLC 收到 %d 条请求，期望 10 条", len(records))
	}
	writeIndex := -1
	for i, rec := range records {
		if rec.Function == FCWriteSingleRegister {
			writeIndex = i
			break
		}
	}
	if writeIndex != 1 {
		t.Fatalf("写请求排在第 %d 位，期望在首个在途读之后立即发送", writeIndex)
	}
}

// TestClientSerialSingleConnection 覆盖单连接串行：并发调用只建立一条 TCP 连接，
// 测试 PLC 侧观察不到请求重叠。
func TestClientSerialSingleConnection(t *testing.T) {
	plc := newTestPLC(t)
	plc.SetLatency(3 * time.Millisecond)
	client := newTestClient(t, plc.Addr(), fastOptions())
	ctx := context.Background()

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := client.ReadHolding(ctx, 1, 0x001A, 2); err != nil {
				t.Errorf("并发读失败: %v", err)
			}
		}()
	}
	wg.Wait()

	stats := plc.Stats()
	if stats.Connections != 1 {
		t.Fatalf("PLC 接受 %d 条连接，期望 1 条", stats.Connections)
	}
	if stats.MaxConcurrent != 1 {
		t.Fatalf("PLC 观察到 %d 个并发请求，期望串行为 1", stats.MaxConcurrent)
	}
	if got := client.Stats().Requests; got != 12 {
		t.Fatalf("客户端请求计数 %d，期望 12", got)
	}
}

// TestClientTimeoutReconnect 覆盖读超时：超时归类为 TIMEOUT，连接被丢弃重建，
// 后续请求恢复；测试 PLC 的寄存器不被误读成成功。
func TestClientTimeoutReconnect(t *testing.T) {
	plc := newTestPLC(t)
	plc.SetRegisters(1, 0x001A, []uint16{0x0004, 0x0001})
	opts := fastOptions()
	opts.CommTimeout = 80 * time.Millisecond
	client := newTestClient(t, plc.Addr(), opts)
	ctx := context.Background()

	if _, err := client.ReadHolding(ctx, 1, 0x001A, 2); err != nil {
		t.Fatalf("预热读失败: %v", err)
	}
	plc.SetDropReplies(1)
	if _, err := client.ReadHolding(ctx, 1, 0x001A, 2); err == nil {
		t.Fatalf("丢回应答后读取应超时失败")
	} else if Classify(err) != FailureTimeout {
		t.Fatalf("超时被归类为 %s（%v）", Classify(err), err)
	}
	values, err := client.ReadHolding(ctx, 1, 0x001A, 2)
	if err != nil {
		t.Fatalf("重连后读取失败: %v", err)
	}
	if !slices.Equal(values, []uint16{0x0004, 0x0001}) {
		t.Fatalf("重连后读取 %v", values)
	}
	stats := client.Stats()
	if stats.Timeouts != 1 {
		t.Fatalf("超时计数 %d，期望 1", stats.Timeouts)
	}
	if stats.Reconnects < 2 {
		t.Fatalf("建链次数 %d，期望至少 2（首次 + 重连）", stats.Reconnects)
	}
	if conns := plc.Stats().Connections; conns < 2 {
		t.Fatalf("PLC 接受连接 %d，期望至少 2", conns)
	}
}

// TestClientDialBackoff 覆盖建链失败退避：端点不可达时按 Backoff 序列重试，
// 预算耗尽后返回错误而不是永久阻塞。
func TestClientDialBackoff(t *testing.T) {
	plc := newTestPLC(t)
	endpoint := plc.Addr()
	if err := plc.Close(); err != nil {
		t.Fatalf("关闭测试 PLC: %v", err)
	}
	var mu sync.Mutex
	var delays []time.Duration
	opts := Options{
		DialTimeout:    20 * time.Millisecond,
		ConnectTimeout: 120 * time.Millisecond,
		CommTimeout:    100 * time.Millisecond,
		Backoff: func(attempt int) time.Duration {
			mu.Lock()
			delays = append(delays, time.Duration(attempt))
			mu.Unlock()
			return 15 * time.Millisecond
		},
	}
	client := newTestClient(t, endpoint, opts)
	_, err := client.ReadHolding(context.Background(), 1, 0x001A, 2)
	if err == nil {
		t.Fatalf("不可达端点应失败")
	}
	stats := client.Stats()
	if stats.DialFailures < 3 {
		t.Fatalf("建链失败 %d 次，期望至少 3 次退避重试", stats.DialFailures)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(delays) < 3 {
		t.Fatalf("退避次数 %d，期望至少 3", len(delays))
	}
	for i, attempt := range delays {
		if int(attempt) != i+1 {
			t.Fatalf("第 %d 次退避 attempt=%d，期望递增序号", i, attempt)
		}
	}
}

// TestClientBackpressure 覆盖限流背压：队列满后新请求按 ctx 等待，超时返回，
// 不会无界堆积；清空后客户端仍可继续服务。
func TestClientBackpressure(t *testing.T) {
	plc := newTestPLC(t)
	plc.SetLatency(150 * time.Millisecond)
	opts := fastOptions()
	opts.QueueDepth = 1
	opts.CommTimeout = 150 * time.Millisecond
	client := newTestClient(t, plc.Addr(), opts)

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	failed := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := client.ReadHolding(ctx, 1, 0x001A, 2); err != nil {
				failed <- err
			}
		}()
	}
	wg.Wait()
	close(failed)
	if len(failed) == 0 {
		t.Fatalf("队列深度 1 时并发 6 个请求应出现背压失败")
	}
	for err := range failed {
		// 排队中的请求按 ctx 放弃；已在途的请求按网络 deadline 超时。
		if !errors.Is(err, context.DeadlineExceeded) && Classify(err) != FailureTimeout {
			t.Fatalf("背压错误 %v，期望 ctx 超时或通信超时", err)
		}
	}
	if stats := client.Stats(); stats.Backpressure == 0 {
		t.Fatalf("背压计数为 0")
	}
	plc.SetLatency(0)
	waitFor(t, 2*time.Second, func() bool {
		readCtx, cancelRead := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancelRead()
		_, err := client.ReadHolding(readCtx, 1, 0x001A, 2)
		return err == nil
	})
}

// TestClientCorruptResponseRecovers 覆盖坏帧：协议号错误与 unitId 不匹配都归类为
// CORRUPT，连接被重建，后续请求恢复；异常响应属于合法帧，不重建连接。
func TestClientCorruptResponseRecovers(t *testing.T) {
	plc := newTestPLC(t)
	plc.SetRegisters(1, 0x001A, []uint16{1, 0})
	client := newTestClient(t, plc.Addr(), fastOptions())
	ctx := context.Background()

	plc.SetBadProtocolReplies(1)
	if _, err := client.ReadHolding(ctx, 1, 0x001A, 2); !errors.Is(err, ErrProtocolID) {
		t.Fatalf("坏协议号应报 ErrProtocolID，得到 %v", err)
	}
	plc.SetWrongUnitReplies(1)
	if _, err := client.ReadHolding(ctx, 1, 0x001A, 2); !errors.Is(err, ErrUnitIDMismatch) {
		t.Fatalf("错 unitId 应报 ErrUnitIDMismatch，得到 %v", err)
	}
	if _, err := client.ReadHolding(ctx, 1, 0x001A, 2); err != nil {
		t.Fatalf("坏帧后恢复失败: %v", err)
	}

	before := plc.Stats().Connections
	plc.SetException(1, byte(ExcServerDeviceFailure))
	if _, err := client.ReadHolding(ctx, 1, 0x001A, 2); !errors.Is(err, ErrExceptionResponse) {
		t.Fatalf("异常响应应报 ErrExceptionResponse，得到 %v", err)
	}
	plc.SetException(1, 0)
	if _, err := client.ReadHolding(ctx, 1, 0x001A, 2); err != nil {
		t.Fatalf("异常响应后读取失败: %v", err)
	}
	if after := plc.Stats().Connections; after != before {
		t.Fatalf("异常响应不应重建连接：前 %d 后 %d", before, after)
	}
}

// TestClientClosed 覆盖关闭后拒绝服务。
func TestClientClosed(t *testing.T) {
	plc := newTestPLC(t)
	client, err := NewClient(plc.Addr(), fastOptions())
	if err != nil {
		t.Fatalf("构造客户端: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("关闭客户端: %v", err)
	}
	if _, err := client.ReadHolding(context.Background(), 1, 0x001A, 2); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("关闭后应报 ErrClientClosed，得到 %v", err)
	}
	if _, err := NewClient("", fastOptions()); !errors.Is(err, ErrEmptyEndpoint) {
		t.Fatalf("空端点应报 ErrEmptyEndpoint，得到 %v", err)
	}
}
