package modbus

// D12-P2 传输层：单端点 Modbus TCP 客户端（24WCS §2.3/§2.4/§3.2）。
//
// 与 pdu.go 的分工：pdu.go 只做无连接的帧编解码与响应关联；本文件负责把请求
// 真正发到 PLC 上，并保证：
//   - 同一端点（一台 PLC）的所有请求由唯一调度协程串行发出，不交叉读写（P-04）；
//   - 写请求（FC06/FC16）优先于读请求（FC03）出队，避免轮询饿死控制命令；
//   - 队列有界，满时按调用方 ctx 阻塞形成背压，不在断线时无界堆积；
//   - 建链失败按 Backoff 退避重连，任一请求成功后重置退避；
//   - 半包、坏帧、关联错误、超时一律丢弃连接重建：Modbus TCP 没有帧头同步机制，
//     残留字节会把后续响应整体错位，宁可重连后整轮重取快照。
//
// 采集层（poller.go）在重连后按 PlanReads 的完整块计划重新读取，不会把重连前后的
// 样本拼成一份快照。

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// 传输层错误。调用方既可用 errors.Is 精确判断，也可交给 Classify 归类。
var (
	// ErrClientClosed 客户端已关闭，不再受理请求。
	ErrClientClosed = errors.New("modbus: 客户端已关闭")
	// ErrEmptyEndpoint 端点为空，无法建链。
	ErrEmptyEndpoint = errors.New("modbus: 端点为空")
	// ErrStaleSample 采样时间早于上次成功时间（时钟倒序），不推进快照。
	ErrStaleSample = errors.New("modbus: 采样时间倒序")
)

// 传输层默认参数：队列深度与建链上限。
const (
	defaultQueueDepth     = 64
	defaultConnectTimeout = 3 * time.Second
)

// Options 是单端点连接的传输参数；零值字段在 NewClient 中取默认值。
type Options struct {
	// DialTimeout 是单次 TCP 建链超时，默认 2 s。
	DialTimeout time.Duration
	// ConnectTimeout 是一次请求用于建链与退避重连的总预算，默认 3 s；
	// 超过预算返回错误，保证故障端点不会永久占住自身队列。
	ConnectTimeout time.Duration
	// CommTimeout 是单次请求写+读的通信超时，默认取 DefaultTiming().CommTimeout（3 s）。
	CommTimeout time.Duration
	// MinInterval 是同一连接相邻两次请求的最小间隔（限流），默认 0 表示不限。
	MinInterval time.Duration
	// QueueDepth 是读、写队列各自的上限，默认 64；满时阻塞形成背压。
	QueueDepth int
	// Backoff 返回第 attempt 次（从 1 开始）建链失败后的退避时长，默认 Backoff。
	Backoff func(attempt int) time.Duration
	// Dial 可替换底层建链逻辑，测试用于注入拒绝连接等场景；默认 net.Dialer。
	Dial func(ctx context.Context, endpoint string) (net.Conn, error)
}

// withDefaults 补齐零值并返回副本。
func (o Options) withDefaults() Options {
	if o.DialTimeout <= 0 {
		o.DialTimeout = 2 * time.Second
	}
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = defaultConnectTimeout
	}
	if o.CommTimeout <= 0 {
		o.CommTimeout = DefaultTiming().CommTimeout
	}
	if o.QueueDepth <= 0 {
		o.QueueDepth = defaultQueueDepth
	}
	if o.Backoff == nil {
		o.Backoff = Backoff
	}
	if o.Dial == nil {
		dialer := &net.Dialer{}
		o.Dial = func(ctx context.Context, endpoint string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", endpoint)
		}
	}
	return o
}

// ClientStats 是单端点连接的累计观测值，供诊断与容量断言使用。
type ClientStats struct {
	Requests     uint64 // 实际尝试发送的请求数
	Reads        uint64 // FC03 请求数
	Writes       uint64 // FC06/FC16 请求数
	Failures     uint64 // 失败请求数（含异常响应）
	Timeouts     uint64 // 通信超时数
	DialFailures uint64 // 建链失败次数（含退避重试）
	Reconnects   uint64 // 建链成功次数（首次连接计 1）
	Backpressure uint64 // 队列满导致调用方等待的次数
	Abandoned    uint64 // 调用方在响应前放弃的次数
	Generation   uint64 // 连接代次，每次建链成功递增
}

// Request 是可在连接上发送的请求：编码为完整报文并给出响应关联期望。
// pdu.go 的 ReadHolding/WriteSingle/WriteMultiple 均满足该接口。
type Request interface {
	Encode() ([]byte, error)
	Expect() Expectation
}

// Client 是一台 PLC（一个 endpoint）的 Modbus TCP 客户端。可被多 goroutine
// 并发调用，请求由内部唯一调度协程串行发出。
type Client struct {
	endpoint string
	opts     Options

	writes chan *call
	reads  chan *call
	done   chan struct{}

	mu     sync.Mutex
	conn   net.Conn
	closed bool

	closeOnce sync.Once
	wg        sync.WaitGroup

	txID atomic.Uint32

	requests     atomic.Uint64
	readsCount   atomic.Uint64
	writesCount  atomic.Uint64
	failures     atomic.Uint64
	timeouts     atomic.Uint64
	dialFailures atomic.Uint64
	reconnects   atomic.Uint64
	backpressure atomic.Uint64
	abandoned    atomic.Uint64
	generation   atomic.Uint64
}

// call 是一次待发送请求及其响应通道。
type call struct {
	ctx    context.Context
	raw    []byte
	exp    Expectation
	write  bool
	result chan callResult
}

// callResult 是调度协程回传的响应或错误。
type callResult struct {
	resp Response
	err  error
}

// NewClient 构造单端点客户端并启动调度协程；此时尚未建立 TCP 连接，
// 首次请求才建链，便于配置阶段零网络写。
func NewClient(endpoint string, opts Options) (*Client, error) {
	if endpoint == "" {
		return nil, ErrEmptyEndpoint
	}
	opts = opts.withDefaults()
	c := &Client{
		endpoint: endpoint,
		opts:     opts,
		writes:   make(chan *call, opts.QueueDepth),
		reads:    make(chan *call, opts.QueueDepth),
		done:     make(chan struct{}),
	}
	c.wg.Add(1)
	go c.loop()
	return c, nil
}

// Endpoint 返回端点地址。
func (c *Client) Endpoint() string { return c.endpoint }

// Generation 返回连接代次：每次建链成功递增，供上层判断是否需要整轮重取快照。
func (c *Client) Generation() uint64 { return c.generation.Load() }

// Stats 返回累计观测值副本。
func (c *Client) Stats() ClientStats {
	return ClientStats{
		Requests:     c.requests.Load(),
		Reads:        c.readsCount.Load(),
		Writes:       c.writesCount.Load(),
		Failures:     c.failures.Load(),
		Timeouts:     c.timeouts.Load(),
		DialFailures: c.dialFailures.Load(),
		Reconnects:   c.reconnects.Load(),
		Backpressure: c.backpressure.Load(),
		Abandoned:    c.abandoned.Load(),
		Generation:   c.generation.Load(),
	}
}

// ReadHolding 读保持寄存器（FC03）。返回校验过的寄存器值。
func (c *Client) ReadHolding(ctx context.Context, unitID uint8, start, quantity uint16) ([]uint16, error) {
	req := ReadHolding{TransactionID: c.nextTxID(), UnitID: unitID, Start: start, Quantity: quantity}
	resp, err := c.Execute(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp.Values, nil
}

// WriteSingle 写单个保持寄存器（FC06）。
func (c *Client) WriteSingle(ctx context.Context, unitID uint8, address, value uint16) error {
	req := WriteSingle{TransactionID: c.nextTxID(), UnitID: unitID, Address: address, Value: value}
	_, err := c.Execute(ctx, req)
	return err
}

// WriteMultiple 写多个保持寄存器（FC16）。
func (c *Client) WriteMultiple(ctx context.Context, unitID uint8, start uint16, values []uint16) error {
	req := WriteMultiple{TransactionID: c.nextTxID(), UnitID: unitID, Start: start, Values: values}
	_, err := c.Execute(ctx, req)
	return err
}

// Execute 发送请求并等待关联响应；写请求走优先队列。
func (c *Client) Execute(ctx context.Context, req Request) (Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	raw, err := req.Encode()
	if err != nil {
		return Response{}, err
	}
	exp := req.Expect()
	cl := &call{
		ctx:    ctx,
		raw:    raw,
		exp:    exp,
		write:  exp.Function != FCReadHoldingRegisters,
		result: make(chan callResult, 1),
	}
	if err := c.enqueue(ctx, cl); err != nil {
		return Response{}, err
	}
	select {
	case res := <-cl.result:
		return res.resp, res.err
	case <-ctx.Done():
		c.abandoned.Add(1)
		return Response{}, ctx.Err()
	case <-c.done:
		return Response{}, ErrClientClosed
	}
}

// enqueue 把请求放入对应优先级的队列；队列满时阻塞等待，形成背压。
func (c *Client) enqueue(ctx context.Context, cl *call) error {
	queue := c.reads
	if cl.write {
		queue = c.writes
	}
	select {
	case queue <- cl:
		return nil
	default:
		c.backpressure.Add(1)
	}
	select {
	case queue <- cl:
		return nil
	case <-ctx.Done():
		c.abandoned.Add(1)
		return ctx.Err()
	case <-c.done:
		return ErrClientClosed
	}
}

// nextTxID 分配事务号；串行发送下允许回绕，响应仍按 Expectation 精确关联。
func (c *Client) nextTxID() uint16 { return uint16(c.txID.Add(1)) }

// loop 是唯一调度协程：优先取写请求，否则在读请求与关闭信号之间等待。
func (c *Client) loop() {
	defer c.wg.Done()
	var lastRequest time.Time
	for {
		var cl *call
		select {
		case cl = <-c.writes:
		default:
			select {
			case cl = <-c.writes:
			case cl = <-c.reads:
			case <-c.done:
				return
			}
		}
		if cl == nil {
			continue
		}
		c.dispatch(cl, &lastRequest)
	}
}

// dispatch 执行一次请求并回传结果；调用方已放弃的请求直接跳过，不做无谓物理写。
func (c *Client) dispatch(cl *call, lastRequest *time.Time) {
	if err := cl.ctx.Err(); err != nil {
		c.reply(cl, Response{}, err)
		return
	}
	c.requests.Add(1)
	if cl.write {
		c.writesCount.Add(1)
	} else {
		c.readsCount.Add(1)
	}
	resp, err := c.roundTrip(cl, lastRequest)
	if err != nil {
		c.failures.Add(1)
		if Classify(err) == FailureTimeout {
			c.timeouts.Add(1)
		}
	}
	c.reply(cl, resp, err)
}

// reply 把结果写入缓冲通道；调用方已离开时不会阻塞。
func (c *Client) reply(cl *call, resp Response, err error) {
	cl.result <- callResult{resp: resp, err: err}
}

// roundTrip 完成一次建链、限流、写帧、读帧与响应关联。
func (c *Client) roundTrip(cl *call, lastRequest *time.Time) (Response, error) {
	conn, err := c.ensureConn(cl.ctx)
	if err != nil {
		return Response{}, err
	}
	if err := c.waitInterval(cl.ctx, lastRequest); err != nil {
		return Response{}, err
	}
	timeout := c.opts.CommTimeout
	if deadline, ok := cl.ctx.Deadline(); ok {
		if remain := time.Until(deadline); remain < timeout {
			timeout = remain
		}
	}
	if timeout <= 0 {
		return Response{}, context.DeadlineExceeded
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		c.dropConn(conn)
		return Response{}, err
	}
	if err := writeFull(conn, cl.raw); err != nil {
		c.dropConn(conn)
		return Response{}, err
	}
	raw, err := readFrame(conn)
	if err != nil {
		c.dropConn(conn)
		return Response{}, err
	}
	*lastRequest = time.Now()
	resp, err := DecodeResponse(raw)
	if err != nil {
		c.dropConn(conn)
		return Response{}, err
	}
	if err := resp.Check(cl.exp); err != nil {
		var exc *ExceptionError
		if !errors.As(err, &exc) {
			// 事务号/unitId/功能码/字数不匹配说明流可能错位，关闭连接重建。
			c.dropConn(conn)
		}
		return Response{}, err
	}
	return resp, nil
}

// waitInterval 执行连接级限流：相邻请求间隔不足 MinInterval 时等待。
func (c *Client) waitInterval(ctx context.Context, lastRequest *time.Time) error {
	if c.opts.MinInterval <= 0 || lastRequest.IsZero() {
		return nil
	}
	wait := c.opts.MinInterval - time.Since(*lastRequest)
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return ErrClientClosed
	}
}

// ensureConn 返回可用连接，必要时建链（含退避重连）。
func (c *Client) ensureConn(ctx context.Context) (net.Conn, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClientClosed
	}
	if conn := c.conn; conn != nil {
		c.mu.Unlock()
		return conn, nil
	}
	c.mu.Unlock()
	return c.connect(ctx)
}

// connect 在 ConnectTimeout 预算内按 Backoff 反复建链，成功后提升连接代次。
// 首次建链不等待退避；预算耗尽返回最后一次错误，故障端点只占用自己的队列。
func (c *Client) connect(ctx context.Context) (net.Conn, error) {
	connectCtx, cancel := context.WithTimeout(ctx, c.opts.ConnectTimeout)
	defer cancel()
	var lastErr error
	for attempt := 1; ; attempt++ {
		select {
		case <-c.done:
			return nil, ErrClientClosed
		default:
		}
		dialCtx, dialCancel := context.WithTimeout(connectCtx, c.opts.DialTimeout)
		conn, err := c.opts.Dial(dialCtx, c.endpoint)
		dialCancel()
		if err == nil {
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				_ = conn.Close()
				return nil, ErrClientClosed
			}
			c.conn = conn
			c.mu.Unlock()
			c.reconnects.Add(1)
			c.generation.Add(1)
			return conn, nil
		}
		lastErr = err
		c.dialFailures.Add(1)
		if err := sleepCtx(connectCtx, c.opts.Backoff(attempt)); err != nil {
			return nil, lastErr
		}
	}
}

// dropConn 关闭并摘除当前连接，下一次请求重新建链。
func (c *Client) dropConn(conn net.Conn) {
	c.mu.Lock()
	if c.conn == conn {
		c.conn = nil
	}
	c.mu.Unlock()
	_ = conn.Close()
}

// Close 停止调度协程并关闭连接；已排队的调用方返回 ErrClientClosed。
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		conn := c.conn
		c.conn = nil
		c.mu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
		close(c.done)
	})
	c.wg.Wait()
	return nil
}

// writeFull 完整写出报文，处理短写。
func writeFull(conn net.Conn, raw []byte) error {
	for len(raw) > 0 {
		n, err := conn.Write(raw)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		raw = raw[n:]
	}
	return nil
}

// readFrame 读取一条完整 MBAP 报文：先读 7 字节头，再按长度字段读剩余部分。
// 长度字段越界直接判坏帧并关闭连接，防止把错位字节当成下一条响应。
func readFrame(conn net.Conn) ([]byte, error) {
	head := make([]byte, 7)
	if _, err := io.ReadFull(conn, head); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint16(head[4:6])
	if length < 2 || int(length) > maxPDU+1 {
		return nil, fmt.Errorf("%w: MBAP 长度 %d 越界", ErrLengthMismatch, length)
	}
	body := make([]byte, int(length)-1)
	if _, err := io.ReadFull(conn, body); err != nil {
		return nil, err
	}
	return append(head, body...), nil
}

// sleepCtx 在 ctx 内等待时长；ctx 结束返回其错误。
func sleepCtx(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
