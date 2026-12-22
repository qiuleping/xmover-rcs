// Package testplc 是 D12-P2 的可编程内存 PLC：在回环地址监听 Modbus TCP，
// 独立实现 FC03/FC06/FC16 的报文解析与应答，用于逐字节校验客户端报文（P-02）、
// 连接与重连（P-04）、异常/丢包/坏帧注入（P-03）以及多从站规模轮询（P-36）。
//
// 本包刻意不依赖被测的 modbus 包：被测端的编解码如果出错，测试 PLC 仍按标准帧
// 语义应答，才能把“客户端发错字节”和“双方都错”区分开。寄存器按 unitId 隔离，
// 每个 unitId 拥有独立的地址空间。
package testplc

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// 测试 PLC 支持的功能码（与 24WCS §3.1 冻结 profile 一致）。
const (
	fcReadHolding     uint8 = 0x03
	fcWriteSingle     uint8 = 0x06
	fcWriteMultiple   uint8 = 0x10
	maxReadRegisters        = 125
	maxWriteRegisters       = 123
	maxPDU                  = 253
)

// Request 是一条收到的 Modbus TCP 请求快照。
type Request struct {
	Raw           []byte    // 收到的完整报文（不含任何重编码）
	TransactionID uint16    // MBAP 事务号
	UnitID        uint8     // MBAP unitId
	Function      uint8     // 功能码
	Start         uint16    // FC03/FC16 起始地址或 FC06 地址
	Quantity      uint16    // FC03/FC16 字数；FC06 固定 1
	Values        []uint16  // FC06/FC16 写入值
	At            time.Time // 收到时间
}

// Stats 是测试 PLC 的累计观测。
type Stats struct {
	Connections   int // 累计接受的 TCP 连接数
	Requests      int // 累计收到的请求数
	Writes        int // 累计写入请求数（FC06/FC16）
	MaxConcurrent int // 同时在处理的请求数峰值（串行断言用）
}

// addressException 是按 unitId + 地址区间注入的异常响应。
type addressException struct {
	unit  uint8
	start uint16
	end   uint16
	code  byte
}

// PLC 是一个可编程内存 PLC 服务端。
type PLC struct {
	ln net.Listener

	mu                sync.Mutex
	regs              map[uint8]map[uint16]uint16
	conns             map[net.Conn]struct{}
	latency           time.Duration
	exceptions        map[uint8]byte
	addressExceptions []addressException
	dropReplies       int
	badProtocol       int
	wrongUnit         int
	requests          []Request
	stats             Stats
	inflight          int
	closed            bool

	wg sync.WaitGroup
}

// New 在 127.0.0.1 的随机端口启动测试 PLC。
func New() (*PLC, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("testplc: 监听失败: %w", err)
	}
	p := &PLC{
		ln:         ln,
		regs:       make(map[uint8]map[uint16]uint16),
		conns:      make(map[net.Conn]struct{}),
		exceptions: make(map[uint8]byte),
	}
	p.wg.Add(1)
	go p.serve()
	return p, nil
}

// Addr 返回监听地址（host:port），可直接用于客户端端点。
func (p *PLC) Addr() string { return p.ln.Addr().String() }

// Close 关闭监听与所有连接，并等待处理协程退出。
// Accept 与 Close 竞争时可能还有刚建立的连接没被登记，这里循环补关，避免
// 处理协程卡在读取上导致 Close 永久等待。
func (p *PLC) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()
	err := p.ln.Close()
	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	for {
		select {
		case <-done:
			return err
		case <-time.After(5 * time.Millisecond):
			p.mu.Lock()
			conns := make([]net.Conn, 0, len(p.conns))
			for conn := range p.conns {
				conns = append(conns, conn)
			}
			p.mu.Unlock()
			for _, conn := range conns {
				_ = conn.Close()
			}
		}
	}
}

// DropConnections 断开当前所有连接但保留监听，用于模拟 PLC 侧掉线/重启。
func (p *PLC) DropConnections() {
	p.mu.Lock()
	conns := make([]net.Conn, 0, len(p.conns))
	for conn := range p.conns {
		conns = append(conns, conn)
	}
	p.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

// Set 写单个寄存器。
func (p *PLC) Set(unitID uint8, address, value uint16) {
	p.mu.Lock()
	defer p.mu.Unlock()
	regs, ok := p.regs[unitID]
	if !ok {
		regs = make(map[uint16]uint16)
		p.regs[unitID] = regs
	}
	regs[address] = value
}

// SetRegisters 从起始地址连续写入一组寄存器。
func (p *PLC) SetRegisters(unitID uint8, start uint16, values []uint16) {
	for i, value := range values {
		p.Set(unitID, start+uint16(i), value)
	}
}

// Get 读单个寄存器；未写入的地址为 0。
func (p *PLC) Get(unitID uint8, address uint16) uint16 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.regs[unitID][address]
}

// Registers 返回某从站寄存器表的副本。
func (p *PLC) Registers(unitID uint8) map[uint16]uint16 {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[uint16]uint16, len(p.regs[unitID]))
	for addr, value := range p.regs[unitID] {
		out[addr] = value
	}
	return out
}

// SetException 为该从站的全部功能码注入异常响应；code 为 0 表示清除。
func (p *PLC) SetException(unitID uint8, code byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if code == 0 {
		delete(p.exceptions, unitID)
		return
	}
	p.exceptions[unitID] = code
}

// SetAddressException 为指定地址区间注入异常响应；code 为 0 表示清除该区间。
func (p *PLC) SetAddressException(unitID uint8, start, end uint16, code byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if code == 0 {
		kept := p.addressExceptions[:0]
		for _, item := range p.addressExceptions {
			if item.unit == unitID && item.start == start && item.end == end {
				continue
			}
			kept = append(kept, item)
		}
		p.addressExceptions = kept
		return
	}
	p.addressExceptions = append(p.addressExceptions,
		addressException{unit: unitID, start: start, end: end, code: code})
}

// SetLatency 设置每个请求的处理延时，用于放大并发重叠与超时窗口。
func (p *PLC) SetLatency(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d < 0 {
		d = 0
	}
	p.latency = d
}

// SetDropReplies 吞掉接下来 n 个响应（客户端只能等到超时）。
func (p *PLC) SetDropReplies(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dropReplies = n
}

// SetBadProtocolReplies 让接下来 n 个响应的 MBAP 协议号变为 1（坏帧）。
func (p *PLC) SetBadProtocolReplies(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.badProtocol = n
}

// SetWrongUnitReplies 让接下来 n 个响应的 unitId 变为 unitId+1（关联错误）。
func (p *PLC) SetWrongUnitReplies(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wrongUnit = n
}

// Requests 返回已收到请求的副本。
func (p *PLC) Requests() []Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Request, len(p.requests))
	for i, req := range p.requests {
		out[i] = req
		out[i].Raw = append([]byte(nil), req.Raw...)
		out[i].Values = append([]uint16(nil), req.Values...)
	}
	return out
}

// Writes 返回写入请求（FC06/FC16）的副本。
func (p *PLC) Writes() []Request {
	all := p.Requests()
	out := make([]Request, 0, len(all))
	for _, req := range all {
		if req.Function == fcWriteSingle || req.Function == fcWriteMultiple {
			out = append(out, req)
		}
	}
	return out
}

// Stats 返回累计观测副本。
func (p *PLC) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

// serve 接受连接；监听关闭即退出。
func (p *PLC) serve() {
	defer p.wg.Done()
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = conn.Close()
			return
		}
		p.conns[conn] = struct{}{}
		p.stats.Connections++
		p.mu.Unlock()
		p.wg.Add(1)
		go p.handle(conn)
	}
}

// handle 串行处理一条连接上的请求；Modbus TCP 的请求/响应按序一一对应。
func (p *PLC) handle(conn net.Conn) {
	defer p.wg.Done()
	defer func() {
		p.mu.Lock()
		delete(p.conns, conn)
		p.mu.Unlock()
		_ = conn.Close()
	}()
	for {
		raw, err := readFrame(conn)
		if err != nil {
			return
		}
		req, err := parseRequest(raw)
		if err != nil {
			return
		}
		p.record(req)
		resp, drop, closeConn := p.buildResponse(req)
		if drop {
			continue
		}
		if len(resp) > 0 {
			if _, err := conn.Write(resp); err != nil {
				return
			}
		}
		if closeConn {
			return
		}
	}
}

// record 记录请求与计数。
func (p *PLC) record(req Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	p.stats.Requests++
	if req.Function == fcWriteSingle || req.Function == fcWriteMultiple {
		p.stats.Writes++
	}
}

// buildResponse 生成响应；drop 表示吞掉响应，closeConn 表示回包后断开。
func (p *PLC) buildResponse(req Request) (resp []byte, drop, closeConn bool) {
	p.mu.Lock()
	p.inflight++
	if p.inflight > p.stats.MaxConcurrent {
		p.stats.MaxConcurrent = p.inflight
	}
	latency := p.latency
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.inflight--
		p.mu.Unlock()
	}()
	if latency > 0 {
		time.Sleep(latency)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dropReplies > 0 {
		p.dropReplies--
		return nil, true, false
	}

	code := p.exceptionFor(req)
	if code == 0 {
		code = p.addressExceptionFor(req)
	}
	if code != 0 {
		return mbap(req.TransactionID, req.UnitID, []byte{req.Function | 0x80, code}), false, false
	}

	switch req.Function {
	case fcReadHolding:
		if req.Quantity == 0 || req.Quantity > maxReadRegisters ||
			int(req.Start)+int(req.Quantity) > 0x10000 {
			return exception(req, 0x02), false, false
		}
		regs := p.regs[req.UnitID]
		pdu := make([]byte, 2+2*int(req.Quantity))
		pdu[0] = fcReadHolding
		pdu[1] = byte(2 * req.Quantity)
		for i := 0; i < int(req.Quantity); i++ {
			binary.BigEndian.PutUint16(pdu[2+2*i:], regs[req.Start+uint16(i)])
		}
		return p.mutate(mbap(req.TransactionID, req.UnitID, pdu), req), false, false
	case fcWriteSingle:
		if req.Quantity != 1 {
			return exception(req, 0x03), false, false
		}
		regs, ok := p.regs[req.UnitID]
		if !ok {
			regs = make(map[uint16]uint16)
			p.regs[req.UnitID] = regs
		}
		regs[req.Start] = req.Values[0]
		return p.mutate(echo(req), req), false, false
	case fcWriteMultiple:
		if req.Quantity == 0 || req.Quantity > maxWriteRegisters ||
			int(req.Start)+int(req.Quantity) > 0x10000 {
			return exception(req, 0x03), false, false
		}
		regs, ok := p.regs[req.UnitID]
		if !ok {
			regs = make(map[uint16]uint16)
			p.regs[req.UnitID] = regs
		}
		for i, value := range req.Values {
			regs[req.Start+uint16(i)] = value
		}
		return p.mutate(echo(req), req), false, false
	default:
		return exception(req, 0x01), false, false
	}
}

// mutate 按注入开关破坏正常响应：协议号非 0 或 unitId 不匹配。
// 调用方必须持有 p.mu。
func (p *PLC) mutate(resp []byte, req Request) []byte {
	if p.badProtocol > 0 && len(resp) >= 6 {
		p.badProtocol--
		resp[2], resp[3] = 0, 1
	}
	if p.wrongUnit > 0 && len(resp) >= 7 {
		p.wrongUnit--
		resp[6] = req.UnitID + 1
	}
	return resp
}

// exceptionFor 返回 unitId 级异常注入码。
func (p *PLC) exceptionFor(req Request) byte { return p.exceptions[req.UnitID] }

// addressExceptionFor 返回命中地址区间的异常码。
func (p *PLC) addressExceptionFor(req Request) byte {
	end := req.Start
	if req.Quantity > 1 {
		end = req.Start + req.Quantity - 1
	}
	for _, item := range p.addressExceptions {
		if item.unit != req.UnitID {
			continue
		}
		if req.Start <= item.end && end >= item.start {
			return item.code
		}
	}
	return 0
}

// exception 组装异常响应 PDU。
func exception(req Request, code byte) []byte {
	return mbap(req.TransactionID, req.UnitID, []byte{req.Function | 0x80, code})
}

// echo 组装 FC06/FC16 回显响应。
func echo(req Request) []byte {
	pdu := make([]byte, 5)
	pdu[0] = req.Function
	binary.BigEndian.PutUint16(pdu[1:3], req.Start)
	binary.BigEndian.PutUint16(pdu[3:5], req.Quantity)
	return mbap(req.TransactionID, req.UnitID, pdu)
}

// mbap 组装完整报文。
func mbap(transactionID uint16, unitID uint8, pdu []byte) []byte {
	raw := make([]byte, 7+len(pdu))
	binary.BigEndian.PutUint16(raw[0:2], transactionID)
	binary.BigEndian.PutUint16(raw[4:6], uint16(1+len(pdu)))
	raw[6] = unitID
	copy(raw[7:], pdu)
	return raw
}

// readFrame 读取一条完整 MBAP 报文。
func readFrame(conn net.Conn) ([]byte, error) {
	head := make([]byte, 7)
	if _, err := io.ReadFull(conn, head); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint16(head[4:6])
	if length < 2 || int(length) > maxPDU+1 {
		return nil, fmt.Errorf("testplc: MBAP 长度 %d 越界", length)
	}
	body := make([]byte, int(length)-1)
	if _, err := io.ReadFull(conn, body); err != nil {
		return nil, err
	}
	return append(head, body...), nil
}

// parseRequest 解析请求报文；只接受协议号 0 且长度与 PDU 一致的帧。
func parseRequest(raw []byte) (Request, error) {
	if len(raw) < 8 {
		return Request{}, fmt.Errorf("testplc: 报文过短 %d", len(raw))
	}
	if proto := binary.BigEndian.Uint16(raw[2:4]); proto != 0 {
		return Request{}, fmt.Errorf("testplc: 协议号 %d", proto)
	}
	req := Request{
		Raw:           append([]byte(nil), raw...),
		TransactionID: binary.BigEndian.Uint16(raw[0:2]),
		UnitID:        raw[6],
		Function:      raw[7],
		At:            time.Now(),
	}
	pdu := raw[7:]
	switch req.Function {
	case fcReadHolding:
		if len(pdu) != 5 {
			return Request{}, fmt.Errorf("testplc: FC03 PDU %d 字节", len(pdu))
		}
		req.Start = binary.BigEndian.Uint16(pdu[1:3])
		req.Quantity = binary.BigEndian.Uint16(pdu[3:5])
	case fcWriteSingle:
		if len(pdu) != 5 {
			return Request{}, fmt.Errorf("testplc: FC06 PDU %d 字节", len(pdu))
		}
		req.Start = binary.BigEndian.Uint16(pdu[1:3])
		req.Quantity = 1
		req.Values = []uint16{binary.BigEndian.Uint16(pdu[3:5])}
	case fcWriteMultiple:
		if len(pdu) < 6 {
			return Request{}, fmt.Errorf("testplc: FC16 PDU %d 字节", len(pdu))
		}
		req.Start = binary.BigEndian.Uint16(pdu[1:3])
		req.Quantity = binary.BigEndian.Uint16(pdu[3:5])
		byteCount := int(pdu[5])
		if byteCount != len(pdu)-6 || byteCount != 2*int(req.Quantity) {
			return Request{}, fmt.Errorf("testplc: FC16 字节数 %d", byteCount)
		}
		req.Values = make([]uint16, req.Quantity)
		for i := range req.Values {
			req.Values[i] = binary.BigEndian.Uint16(pdu[6+2*i : 8+2*i])
		}
	}
	return req, nil
}
