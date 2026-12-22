package modbus

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
)

// 协议与配置错误。调用方用 errors.Is 区分“设备明确拒绝 / 结果未知 / 请求非法”，
// 再按 24WCS §2.3/§2.4 决定重发还是对账。
var (
	// ErrShortFrame 报文短于最小 MBAP+功能码长度。
	ErrShortFrame = errors.New("modbus: 报文过短")
	// ErrProtocolID MBAP 协议号非 0，不是 Modbus TCP。
	ErrProtocolID = errors.New("modbus: MBAP 协议号非 0")
	// ErrLengthMismatch MBAP 长度字段与实际字节数不一致。
	ErrLengthMismatch = errors.New("modbus: MBAP 长度与实际不一致")
	// ErrUnsupportedFunction 功能码不在 FC03/FC06/FC16 内（线圈与特殊功能未启用）。
	ErrUnsupportedFunction = errors.New("modbus: 不支持的功能码")
	// ErrBadExceptionCode 异常码不在标准定义内。
	ErrBadExceptionCode = errors.New("modbus: 未知异常码")
	// ErrByteCount 响应字节数为奇数或与 PDU 实际长度不一致。
	ErrByteCount = errors.New("modbus: 字节数非法")
	// ErrTransactionMismatch 响应事务号与请求不一致（迟到或串包响应）。
	ErrTransactionMismatch = errors.New("modbus: 事务号不匹配")
	// ErrUnitIDMismatch 响应 unitId 与请求不一致。
	ErrUnitIDMismatch = errors.New("modbus: unitId 不匹配")
	// ErrFunctionMismatch 响应功能码与请求不一致。
	ErrFunctionMismatch = errors.New("modbus: 功能码不匹配")
	// ErrRegisterCount 响应寄存器数量与请求不一致（多字或少字）。
	ErrRegisterCount = errors.New("modbus: 寄存器数量不匹配")
	// ErrEchoMismatch 写入响应回显地址或字数与请求不一致。
	ErrEchoMismatch = errors.New("modbus: 写入回显不匹配")
	// ErrQuantityRange 读取或写入字数越界。
	ErrQuantityRange = errors.New("modbus: 字数越界")
	// ErrAddressRange 地址超出 0..0xFFFF 或跨越地址空间上界。
	ErrAddressRange = errors.New("modbus: 地址越界")
	// ErrExceptionResponse 设备返回异常响应（可证明没有执行该请求）。
	ErrExceptionResponse = errors.New("modbus: 设备异常响应")
	// ErrUnknownClass 设备类别未登记。
	ErrUnknownClass = errors.New("modbus: 未登记的设备类别")
	// ErrUnknownChannel 通道不在该设备类别的有效范围内。
	ErrUnknownChannel = errors.New("modbus: 通道非法")
	// ErrWriteNotAllowed 写地址不在当前 profile 白名单内（含只读观测字）。
	ErrWriteNotAllowed = errors.New("modbus: 写入地址不允许")
	// ErrWriteShape 写入形态非法（非 RemoteIO 多字写、零值写入等）。
	ErrWriteShape = errors.New("modbus: 写入形态非法")
	// ErrWriteValue 写入值不在允许的门/握手命令值内。
	ErrWriteValue = errors.New("modbus: 写入值非法")
	// ErrGlobalReset 普通设备动作尝试写全局复位字 0x0000=0xFFFF。
	ErrGlobalReset = errors.New("modbus: 禁止普通动作全局复位")
	// ErrBlockOverlap 设备块地址部分重叠，无法安全合并读取。
	ErrBlockOverlap = errors.New("modbus: 设备块重叠")
	// ErrNoBlocks 读取计划没有可用设备块。
	ErrNoBlocks = errors.New("modbus: 没有设备块")
)

// ExceptionCode 是 Modbus 标准异常码（24WCS §3.3 示例为 0x02）。
type ExceptionCode uint8

// 标准异常码。
const (
	// ExcIllegalFunction 设备不支持该功能码。
	ExcIllegalFunction ExceptionCode = 0x01
	// ExcIllegalDataAddress 地址不在设备允许范围。
	ExcIllegalDataAddress ExceptionCode = 0x02
	// ExcIllegalDataValue 数据值非法。
	ExcIllegalDataValue ExceptionCode = 0x03
	// ExcServerDeviceFailure 设备内部故障。
	ExcServerDeviceFailure ExceptionCode = 0x04
	// ExcAcknowledge 设备已受理、需要更长时间处理。
	ExcAcknowledge ExceptionCode = 0x05
	// ExcServerDeviceBusy 设备忙，稍后重试。
	ExcServerDeviceBusy ExceptionCode = 0x06
	// ExcMemoryParityError 设备存储校验错误。
	ExcMemoryParityError ExceptionCode = 0x08
	// ExcGatewayPathUnavailable 网关路径不可用。
	ExcGatewayPathUnavailable ExceptionCode = 0x0A
	// ExcGatewayTargetFailed 网关目标设备无响应。
	ExcGatewayTargetFailed ExceptionCode = 0x0B
)

// Valid 判断异常码是否为标准定义。
func (c ExceptionCode) Valid() bool {
	switch c {
	case ExcIllegalFunction, ExcIllegalDataAddress, ExcIllegalDataValue,
		ExcServerDeviceFailure, ExcAcknowledge, ExcServerDeviceBusy,
		ExcMemoryParityError, ExcGatewayPathUnavailable, ExcGatewayTargetFailed:
		return true
	}
	return false
}

// String 返回异常码的中文说明。
func (c ExceptionCode) String() string {
	switch c {
	case ExcIllegalFunction:
		return "非法功能码"
	case ExcIllegalDataAddress:
		return "非法数据地址"
	case ExcIllegalDataValue:
		return "非法数据值"
	case ExcServerDeviceFailure:
		return "设备内部故障"
	case ExcAcknowledge:
		return "设备受理中"
	case ExcServerDeviceBusy:
		return "设备忙"
	case ExcMemoryParityError:
		return "存储校验错误"
	case ExcGatewayPathUnavailable:
		return "网关路径不可用"
	case ExcGatewayTargetFailed:
		return "网关目标无响应"
	}
	return fmt.Sprintf("未知异常码 0x%02X", uint8(c))
}

// ExceptionError 是设备异常响应：设备明确拒绝该请求，没有执行证据，
// 因此不做盲目重发，按原因码上报并由上层修正请求或转维护。
type ExceptionError struct {
	Function uint8
	Code     ExceptionCode
}

// Error 实现 error 接口。
func (e *ExceptionError) Error() string {
	return fmt.Sprintf("modbus: FC0x%02X %s (0x%02X)", e.Function, e.Code, uint8(e.Code))
}

// Unwrap 使 errors.Is(err, ErrExceptionResponse) 成立。
func (e *ExceptionError) Unwrap() error { return ErrExceptionResponse }

// FailureKind 是一次请求失败的可证明类别，决定重发与对账（24WCS §2.3/§2.4）。
type FailureKind string

// 失败类别。
const (
	// FailureNone 没有失败。
	FailureNone FailureKind = ""
	// FailureRejected 设备明确拒绝（异常码/本地入参校验），无执行证据。
	FailureRejected FailureKind = "REJECTED"
	// FailureBusy 设备受理中或忙（异常码 05/06），可有限退避重试。
	FailureBusy FailureKind = "BUSY"
	// FailureTimeout 等待响应超时，是否执行未知。
	FailureTimeout FailureKind = "TIMEOUT"
	// FailureCorrupt 响应帧或其关联字段不合法，是否执行未知。
	FailureCorrupt FailureKind = "CORRUPT"
	// FailureOffline 连接建立或读写失败，已发送时结果未知。
	FailureOffline FailureKind = "OFFLINE"
	// FailureUnknown 未识别错误，按结果未知保守处理。
	FailureUnknown FailureKind = "UNKNOWN"
)

// Classify 把一次请求的错误归类：异常码区分拒绝与忙，网络超时与断线分开，
// 帧/关联错误一律视为结果未知，避免把坏帧当成设备已执行或未执行。
func Classify(err error) FailureKind {
	if err == nil {
		return FailureNone
	}
	var exc *ExceptionError
	if errors.As(err, &exc) {
		switch exc.Code {
		case ExcAcknowledge, ExcServerDeviceBusy:
			return FailureBusy
		default:
			return FailureRejected
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) || isTimeout(err) {
		return FailureTimeout
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return FailureOffline
	}
	for _, target := range corruptErrors {
		if errors.Is(err, target) {
			return FailureCorrupt
		}
	}
	for _, target := range rejectedErrors {
		if errors.Is(err, target) {
			return FailureRejected
		}
	}
	return FailureUnknown
}

// corruptErrors 是“响应不可信、结果未知”的错误集合。
var corruptErrors = []error{
	ErrShortFrame, ErrProtocolID, ErrLengthMismatch, ErrUnsupportedFunction,
	ErrBadExceptionCode, ErrByteCount, ErrTransactionMismatch, ErrUnitIDMismatch,
	ErrFunctionMismatch, ErrRegisterCount, ErrEchoMismatch,
}

// rejectedErrors 是“请求非法、没有发出物理写”的错误集合。
var rejectedErrors = []error{
	ErrQuantityRange, ErrAddressRange, ErrUnknownClass, ErrUnknownChannel,
	ErrWriteNotAllowed, ErrWriteShape, ErrWriteValue, ErrGlobalReset,
	ErrBlockOverlap, ErrNoBlocks,
}

// isTimeout 判断底层错误是否声明超时（net.Error 实现）。
func isTimeout(err error) bool {
	var t interface{ Timeout() bool }
	return errors.As(err, &t) && t.Timeout()
}

// ReasonCode 把错误映射到 24WCS §9.1 的设施原因码；无法归类的返回
// DEVICE_RESULT_UNKNOWN，由上层按未知副作用处理。
func ReasonCode(err error) string {
	if err == nil {
		return ""
	}
	var exc *ExceptionError
	if errors.As(err, &exc) {
		switch exc.Code {
		case ExcIllegalFunction:
			return "DEVICE_CAPABILITY_MISSING"
		case ExcIllegalDataAddress, ExcIllegalDataValue:
			return "INVALID_REQUEST"
		case ExcServerDeviceFailure, ExcMemoryParityError:
			return "DEVICE_FAULT"
		case ExcAcknowledge, ExcServerDeviceBusy:
			return "DEVICE_NOT_READY"
		case ExcGatewayPathUnavailable, ExcGatewayTargetFailed:
			return "DEVICE_OFFLINE"
		}
		return "DEVICE_RESULT_UNKNOWN"
	}
	switch Classify(err) {
	case FailureRejected:
		return "INVALID_REQUEST"
	case FailureBusy:
		return "DEVICE_NOT_READY"
	case FailureTimeout:
		return "DEVICE_RESULT_UNKNOWN"
	case FailureCorrupt, FailureOffline:
		return "DEVICE_OFFLINE"
	}
	return "DEVICE_RESULT_UNKNOWN"
}

// RetryDecision 是一次失败后的处置建议：是否可自动重发原命令、是否必须先对账。
type RetryDecision struct {
	Retry     bool   // 允许同一 commandId 自动重发
	Reconcile bool   // 必须先按原 commandId 查询状态对账
	Reason    string // 设施原因码（§9.1）
}

// MaxAutoRetries 是同一命令允许的自动重发次数上限（仅用于忙/确认中与确认未发送）。
const MaxAutoRetries = 2

// DecideRetry 按 §2.4 规则判定处置：
//   - 明确拒绝：不重发（请求需修正），无未知副作用；
//   - 设备忙/受理中：有限次退避重发；
//   - 已发送但超时/坏帧/断线/未知：结果未知，禁止盲目重发，先对账；
//   - 可证明未发送：允许原命令重试，且不进入对账。
func DecideRetry(err error, sent bool, attempt int) RetryDecision {
	kind := Classify(err)
	switch kind {
	case FailureNone:
		return RetryDecision{}
	case FailureRejected:
		return RetryDecision{Reason: ReasonCode(err)}
	case FailureBusy:
		return RetryDecision{
			Retry:  attempt < MaxAutoRetries,
			Reason: "DEVICE_NOT_READY",
		}
	case FailureTimeout, FailureCorrupt, FailureOffline, FailureUnknown:
		if !sent {
			return RetryDecision{
				Retry:  attempt < MaxAutoRetries,
				Reason: "DEVICE_OFFLINE",
			}
		}
		return RetryDecision{Reconcile: true, Reason: "DEVICE_RESULT_UNKNOWN"}
	}
	return RetryDecision{Reconcile: true, Reason: "DEVICE_RESULT_UNKNOWN"}
}
