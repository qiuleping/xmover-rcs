// Package modbus 是 D12-P2 的 Modbus TCP 协议层：MBAP/PDU 帧编解码、寄存器表
// 映射（24WCS §3.1）、异常码与超时分类（§2.3/§2.4/§9.1）。
//
// 本包只做无副作用的编解码与校验，不建立网络连接、不持有连接池，也不承担设备
// 抽象：连接池、请求调度、状态轮询与现场握手在 D12 后续拆分中由传输层实现。
// 现场已冻结的 PLC profile 只使用 FC03 读保持寄存器、FC06 写单字、FC16 写多字；
// 线圈（FC01/02/05/15）与特殊功能不在已冻结 profile 内，显式拒绝。
package modbus

import (
	"encoding/binary"
	"fmt"
)

// 功能码：RCS 现场只允许以下三种（24WCS §3.1）。
const (
	// FCReadHoldingRegisters 读保持寄存器。
	FCReadHoldingRegisters uint8 = 0x03
	// FCWriteSingleRegister 写单个保持寄存器。
	FCWriteSingleRegister uint8 = 0x06
	// FCWriteMultipleRegisters 写多个保持寄存器。
	FCWriteMultipleRegisters uint8 = 0x10
)

// MBAP 与字数上限（24WCS §3.2：单次 FC03 读取不超过 125 字）。
const (
	// ProtocolID 是 Modbus TCP 固定协议号。
	ProtocolID uint16 = 0
	// MaxReadRegisters 是单次 FC03 读取字数上限。
	MaxReadRegisters = 125
	// MaxWriteRegisters 是单次 FC16 写入字数上限（PDU 数据区 246 字节）。
	MaxWriteRegisters = 123
	maxPDU            = 253
)

// Header 是 MBAP 头。Length 在编码时按 unitId+PDU 重算，解码时校验。
type Header struct {
	TransactionID uint16
	ProtocolID    uint16
	Length        uint16
	UnitID        uint8
}

// ADU 是一条完整 Modbus TCP 报文：MBAP 头 + PDU。
type ADU struct {
	Header Header
	PDU    []byte
}

// Encode 组装完整报文；Length 按 unitId+PDU 重新计算并覆盖 Header.Length。
func (a ADU) Encode() ([]byte, error) {
	if a.Header.ProtocolID != ProtocolID {
		return nil, fmt.Errorf("%w: %d", ErrProtocolID, a.Header.ProtocolID)
	}
	if len(a.PDU) == 0 {
		return nil, fmt.Errorf("%w: PDU 为空", ErrShortFrame)
	}
	if len(a.PDU) > maxPDU {
		return nil, fmt.Errorf("%w: PDU %d 字节超过 %d", ErrLengthMismatch, len(a.PDU), maxPDU)
	}
	length := 1 + len(a.PDU) // unitId + PDU
	raw := make([]byte, 6+length)
	binary.BigEndian.PutUint16(raw[0:2], a.Header.TransactionID)
	binary.BigEndian.PutUint16(raw[2:4], a.Header.ProtocolID)
	binary.BigEndian.PutUint16(raw[4:6], uint16(length))
	raw[6] = a.Header.UnitID
	copy(raw[7:], a.PDU)
	return raw, nil
}

// Decode 解析完整报文并校验收到的字节数：协议号必须为 0，MBAP 长度字段必须与
// 实际剩余字节一致（Modbus TCP 无 CRC 尾部，不能容忍多余或缺失字节）。
func Decode(raw []byte) (ADU, error) {
	if len(raw) < 8 {
		return ADU{}, fmt.Errorf("%w: 实际 %d 字节", ErrShortFrame, len(raw))
	}
	proto := binary.BigEndian.Uint16(raw[2:4])
	if proto != ProtocolID {
		return ADU{}, fmt.Errorf("%w: %d", ErrProtocolID, proto)
	}
	length := binary.BigEndian.Uint16(raw[4:6])
	if int(length) != len(raw)-6 {
		return ADU{}, fmt.Errorf("%w: 声明 %d，实际 %d", ErrLengthMismatch, length, len(raw)-6)
	}
	if length < 2 || int(length) > maxPDU+1 {
		return ADU{}, fmt.Errorf("%w: MBAP 长度 %d 越界", ErrLengthMismatch, length)
	}
	adu := ADU{
		Header: Header{
			TransactionID: binary.BigEndian.Uint16(raw[0:2]),
			ProtocolID:    proto,
			Length:        length,
			UnitID:        raw[6],
		},
		PDU: raw[7:],
	}
	return adu, nil
}

// ReadHolding 是 FC03 读保持寄存器请求（地址为 0 基寄存器地址，不使用 40001 偏移）。
type ReadHolding struct {
	TransactionID uint16
	UnitID        uint8
	Start         uint16
	Quantity      uint16
}

// Function 返回功能码。
func (r ReadHolding) Function() uint8 { return FCReadHoldingRegisters }

// Encode 校验读取范围后输出完整报文：1..125 字且不越过地址空间上界。
func (r ReadHolding) Encode() ([]byte, error) {
	if err := ValidateReadRange(r.Start, r.Quantity); err != nil {
		return nil, err
	}
	pdu := make([]byte, 5)
	pdu[0] = FCReadHoldingRegisters
	binary.BigEndian.PutUint16(pdu[1:3], r.Start)
	binary.BigEndian.PutUint16(pdu[3:5], r.Quantity)
	return ADU{Header: Header{TransactionID: r.TransactionID, UnitID: r.UnitID}, PDU: pdu}.Encode()
}

// Expect 返回响应关联期望。
func (r ReadHolding) Expect() Expectation {
	return Expectation{TransactionID: r.TransactionID, UnitID: r.UnitID,
		Function: FCReadHoldingRegisters, Start: r.Start, Quantity: r.Quantity}
}

// WriteSingle 是 FC06 写单个保持寄存器请求。
type WriteSingle struct {
	TransactionID uint16
	UnitID        uint8
	Address       uint16
	Value         uint16
}

// Function 返回功能码。
func (w WriteSingle) Function() uint8 { return FCWriteSingleRegister }

// Encode 输出完整报文；FC06 固定写一个字，不做多字写入。
func (w WriteSingle) Encode() ([]byte, error) {
	pdu := make([]byte, 5)
	pdu[0] = FCWriteSingleRegister
	binary.BigEndian.PutUint16(pdu[1:3], w.Address)
	binary.BigEndian.PutUint16(pdu[3:5], w.Value)
	return ADU{Header: Header{TransactionID: w.TransactionID, UnitID: w.UnitID}, PDU: pdu}.Encode()
}

// Expect 返回响应关联期望（FC06 回显地址与 1 个字）。
func (w WriteSingle) Expect() Expectation {
	return Expectation{TransactionID: w.TransactionID, UnitID: w.UnitID,
		Function: FCWriteSingleRegister, Start: w.Address, Quantity: 1}
}

// WriteMultiple 是 FC16 写多个保持寄存器请求。RemoteIO 两字同时写固定使用 FC16；
// 其余设备兼容现场可配置 FC06/FC16 单字写。
type WriteMultiple struct {
	TransactionID uint16
	UnitID        uint8
	Start         uint16
	Values        []uint16
}

// Function 返回功能码。
func (w WriteMultiple) Function() uint8 { return FCWriteMultipleRegisters }

// Encode 校验字数（1..123）与地址上界后输出完整报文。
func (w WriteMultiple) Encode() ([]byte, error) {
	if len(w.Values) == 0 || len(w.Values) > MaxWriteRegisters {
		return nil, fmt.Errorf("%w: 写入 %d 个字", ErrQuantityRange, len(w.Values))
	}
	if int(w.Start)+len(w.Values) > 0x10000 {
		return nil, fmt.Errorf("%w: 起始 0x%04X 写入 %d 字", ErrAddressRange, w.Start, len(w.Values))
	}
	pdu := make([]byte, 6+2*len(w.Values))
	pdu[0] = FCWriteMultipleRegisters
	binary.BigEndian.PutUint16(pdu[1:3], w.Start)
	binary.BigEndian.PutUint16(pdu[3:5], uint16(len(w.Values)))
	pdu[5] = uint8(2 * len(w.Values))
	for i, v := range w.Values {
		binary.BigEndian.PutUint16(pdu[6+2*i:8+2*i], v)
	}
	return ADU{Header: Header{TransactionID: w.TransactionID, UnitID: w.UnitID}, PDU: pdu}.Encode()
}

// Expect 返回响应关联期望（FC16 回显起始地址与写入字数）。
func (w WriteMultiple) Expect() Expectation {
	return Expectation{TransactionID: w.TransactionID, UnitID: w.UnitID,
		Function: FCWriteMultipleRegisters, Start: w.Start, Quantity: uint16(len(w.Values))}
}

// ValidateReadRange 校验 FC03 读取范围：地址得按字计算、1..125 字、不越 0x10000。
func ValidateReadRange(start, quantity uint16) error {
	if quantity == 0 || quantity > MaxReadRegisters {
		return fmt.Errorf("%w: 读取 %d 字", ErrQuantityRange, quantity)
	}
	if int(start)+int(quantity) > 0x10000 {
		return fmt.Errorf("%w: 起始 0x%04X 读取 %d 字", ErrAddressRange, start, quantity)
	}
	return nil
}

// Response 是解析后的响应：正常响应携带读值或写入回显，异常响应携带异常码。
type Response struct {
	TransactionID uint16
	UnitID        uint8
	Function      uint8
	Values        []uint16      // FC03 读到的寄存器值
	Start         uint16        // FC06/FC16 回显地址
	Quantity      uint16        // FC06 固定 1；FC16 回显写入字数
	Exception     ExceptionCode // 非 0 表示设备异常响应
}

// DecodeResponse 解析完整响应报文：校验 MBAP、功能码与字节数。
func DecodeResponse(raw []byte) (Response, error) {
	adu, err := Decode(raw)
	if err != nil {
		return Response{}, err
	}
	pdu := adu.PDU
	resp := Response{TransactionID: adu.Header.TransactionID, UnitID: adu.Header.UnitID}
	fc := pdu[0]
	if fc&0x80 != 0 {
		base := fc & 0x7f
		if !supportedFunction(base) {
			return Response{}, fmt.Errorf("%w: 0x%02X", ErrUnsupportedFunction, base)
		}
		if len(pdu) != 2 {
			return Response{}, fmt.Errorf("%w: 异常响应 PDU %d 字节", ErrLengthMismatch, len(pdu))
		}
		code := ExceptionCode(pdu[1])
		if !code.Valid() {
			return Response{}, fmt.Errorf("%w: 0x%02X", ErrBadExceptionCode, pdu[1])
		}
		resp.Function = base
		resp.Exception = code
		return resp, nil
	}
	if !supportedFunction(fc) {
		return Response{}, fmt.Errorf("%w: 0x%02X", ErrUnsupportedFunction, fc)
	}
	resp.Function = fc
	switch fc {
	case FCReadHoldingRegisters:
		if len(pdu) < 2 {
			return Response{}, fmt.Errorf("%w: FC03 响应 PDU %d 字节", ErrShortFrame, len(pdu))
		}
		byteCount := int(pdu[1])
		if byteCount%2 != 0 || byteCount != len(pdu)-2 {
			return Response{}, fmt.Errorf("%w: 声明 %d，实际 %d", ErrByteCount, byteCount, len(pdu)-2)
		}
		resp.Values = make([]uint16, byteCount/2)
		for i := range resp.Values {
			resp.Values[i] = binary.BigEndian.Uint16(pdu[2+2*i : 4+2*i])
		}
	case FCWriteSingleRegister:
		if len(pdu) != 5 {
			return Response{}, fmt.Errorf("%w: FC06 响应 PDU %d 字节", ErrLengthMismatch, len(pdu))
		}
		resp.Start = binary.BigEndian.Uint16(pdu[1:3])
		resp.Quantity = 1
		resp.Values = []uint16{binary.BigEndian.Uint16(pdu[3:5])}
	case FCWriteMultipleRegisters:
		if len(pdu) != 5 {
			return Response{}, fmt.Errorf("%w: FC16 响应 PDU %d 字节", ErrLengthMismatch, len(pdu))
		}
		resp.Start = binary.BigEndian.Uint16(pdu[1:3])
		resp.Quantity = binary.BigEndian.Uint16(pdu[3:5])
	}
	return resp, nil
}

// Expectation 是请求侧用于关联响应的字段：事务号、unitId、功能码、地址与字数。
type Expectation struct {
	TransactionID uint16
	UnitID        uint8
	Function      uint8
	Start         uint16
	Quantity      uint16
}

// Check 校验响应与请求一一对应：先比事务号/unitId/功能码，再把异常响应转换为
// ExceptionError，最后核对读取字数或写入回显，避免多/少寄存器被当作成功。
func (r Response) Check(exp Expectation) error {
	if r.TransactionID != exp.TransactionID {
		return fmt.Errorf("%w: 响应 %d，请求 %d",
			ErrTransactionMismatch, r.TransactionID, exp.TransactionID)
	}
	if r.UnitID != exp.UnitID {
		return fmt.Errorf("%w: 响应 %d，请求 %d", ErrUnitIDMismatch, r.UnitID, exp.UnitID)
	}
	if r.Function != exp.Function {
		return fmt.Errorf("%w: 响应 0x%02X，请求 0x%02X",
			ErrFunctionMismatch, r.Function, exp.Function)
	}
	if r.Exception != 0 {
		return &ExceptionError{Function: r.Function, Code: r.Exception}
	}
	switch exp.Function {
	case FCReadHoldingRegisters:
		if uint16(len(r.Values)) != exp.Quantity {
			return fmt.Errorf("%w: 响应 %d 字，请求 %d 字",
				ErrRegisterCount, len(r.Values), exp.Quantity)
		}
	case FCWriteSingleRegister, FCWriteMultipleRegisters:
		if r.Start != exp.Start || r.Quantity != exp.Quantity {
			return fmt.Errorf("%w: 响应 0x%04X/%d 字，请求 0x%04X/%d 字",
				ErrEchoMismatch, r.Start, r.Quantity, exp.Start, exp.Quantity)
		}
	}
	return nil
}

// supportedFunction 判断功能码是否在已冻结的 RCS profile 内。
func supportedFunction(fc uint8) bool {
	switch fc {
	case FCReadHoldingRegisters, FCWriteSingleRegister, FCWriteMultipleRegisters:
		return true
	}
	return false
}
