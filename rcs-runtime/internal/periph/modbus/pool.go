package modbus

// D12-P2 连接池：按端点复用 TCP 连接，按 unitId+端点复用连接句柄（P-04）。
//
// Modbus TCP 的 unitId 是 MBAP 头字段而不是独立的 TCP 连接，因此同一台 PLC 上
// 的多个从站/设备共用一条 socket 才能真正做到“同一 PLC 请求串行”；若按
// unitId 各开一条连接，同一 PLC 上会出现并发读写，违反 P-04 的串行要求。
//
// 本包因此采用两层身份：
//   - 端点（host:port）→ 唯一 Client/socket，负责串行、写优先、限流与重连；
//   - Key（端点 + unitId）→ Conn 句柄，负责设备身份隔离、统计与调用封装。
//
// 句柄按需创建并长期复用，数量由配置中的设备数决定；连接数恒等于实际建链过的
// 端点数量，不会随设备数增长（P-36 连接有界）。

import (
	"context"
	"errors"
	"sort"
	"sync"
)

// ErrPoolClosed 连接池已关闭。
var ErrPoolClosed = errors.New("modbus: 连接池已关闭")

// Key 是一台设备的连接身份：端点 + unitId。
type Key struct {
	Endpoint string
	UnitID   uint8
}

// Pool 是站点内的连接池；零值不可用，须经 NewPool 构造。
type Pool struct {
	opts Options

	mu      sync.Mutex
	clients map[string]*Client
	conns   map[Key]*Conn
	closed  bool
}

// Conn 是一台设备（端点 + unitId）的连接句柄，内部共享端点 socket。
type Conn struct {
	key    Key
	client *Client
}

// NewPool 构造连接池；Options 与单端点客户端一致，按端点各自生效。
func NewPool(opts Options) *Pool {
	return &Pool{
		opts:    opts.withDefaults(),
		clients: make(map[string]*Client),
		conns:   make(map[Key]*Conn),
	}
}

// Conn 返回设备连接句柄：同 Key 复用同一句柄，同端点复用同一 socket。
func (p *Pool) Conn(endpoint string, unitID uint8) (*Conn, error) {
	if endpoint == "" {
		return nil, ErrEmptyEndpoint
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, ErrPoolClosed
	}
	key := Key{Endpoint: endpoint, UnitID: unitID}
	if conn, ok := p.conns[key]; ok {
		return conn, nil
	}
	client, ok := p.clients[endpoint]
	if !ok {
		created, err := NewClient(endpoint, p.opts)
		if err != nil {
			return nil, err
		}
		client = created
		p.clients[endpoint] = client
	}
	conn := &Conn{key: key, client: client}
	p.conns[key] = conn
	return conn, nil
}

// Close 关闭池内所有端点连接；已发放的句柄后续调用返回 ErrClientClosed。
func (p *Pool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	clients := make([]*Client, 0, len(p.clients))
	for _, client := range p.clients {
		clients = append(clients, client)
	}
	p.mu.Unlock()
	for _, client := range clients {
		_ = client.Close()
	}
	return nil
}

// EndpointStats 是单个端点的连接与请求观测。
type EndpointStats struct {
	Endpoint string
	Stats    ClientStats
}

// Endpoints 返回按端点排序的观测快照；长度即实际建链的端点数量上界。
func (p *Pool) Endpoints() []EndpointStats {
	p.mu.Lock()
	out := make([]EndpointStats, 0, len(p.clients))
	for endpoint, client := range p.clients {
		out = append(out, EndpointStats{Endpoint: endpoint, Stats: client.Stats()})
	}
	p.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Endpoint < out[j].Endpoint })
	return out
}

// Key 返回设备连接身份。
func (c *Conn) Key() Key { return c.key }

// Stats 返回该句柄所属端点的累计观测（同端点多个句柄共享同一组计数）。
func (c *Conn) Stats() ClientStats { return c.client.Stats() }

// ReadHolding 读保持寄存器（FC03）。
func (c *Conn) ReadHolding(ctx context.Context, start, quantity uint16) ([]uint16, error) {
	return c.client.ReadHolding(ctx, c.key.UnitID, start, quantity)
}

// WriteSingle 写单个保持寄存器（FC06）。
func (c *Conn) WriteSingle(ctx context.Context, address, value uint16) error {
	return c.client.WriteSingle(ctx, c.key.UnitID, address, value)
}

// WriteMultiple 写多个保持寄存器（FC16）。
func (c *Conn) WriteMultiple(ctx context.Context, start uint16, values []uint16) error {
	return c.client.WriteMultiple(ctx, c.key.UnitID, start, values)
}

// Execute 发送任意已编码请求（与 pdu.go 的请求结构配合使用）。
func (c *Conn) Execute(ctx context.Context, req Request) (Response, error) {
	return c.client.Execute(ctx, req)
}
