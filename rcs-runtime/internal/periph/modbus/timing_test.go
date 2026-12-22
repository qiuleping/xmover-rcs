package modbus

// 异常码、超时与状态新鲜度单测（D12-P2）：覆盖 §9.1 原因码映射、§2.3/§2.4
// 重发与对账判定、§3.2 退避与默认时序、P-05 状态新鲜度。

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// timeoutError 模拟 net.Error 的超时错误（只实现 Timeout）。
type timeoutError struct{}

// Error 实现 error 接口。
func (timeoutError) Error() string { return "i/o timeout" }

// Timeout 声明为超时错误。
func (timeoutError) Timeout() bool { return true }

// TestExceptionCodes 校验标准异常码集合与说明文字。
func TestExceptionCodes(t *testing.T) {
	valid := []ExceptionCode{ExcIllegalFunction, ExcIllegalDataAddress, ExcIllegalDataValue,
		ExcServerDeviceFailure, ExcAcknowledge, ExcServerDeviceBusy,
		ExcMemoryParityError, ExcGatewayPathUnavailable, ExcGatewayTargetFailed}
	for _, code := range valid {
		if !code.Valid() {
			t.Fatalf("异常码 0x%02X 应为标准码", uint8(code))
		}
		if code.String() == "" {
			t.Fatalf("异常码 0x%02X 缺少说明", uint8(code))
		}
	}
	for _, code := range []ExceptionCode{0x00, 0x07, 0x09, 0x0C, 0xFF} {
		if code.Valid() {
			t.Fatalf("异常码 0x%02X 不应为合法标准码", uint8(code))
		}
	}
}

// TestClassify 覆盖失败类别：异常码区分拒绝与忙，超时/断线/坏帧/本地校验分开。
func TestClassify(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want FailureKind
	}{
		{"无错误", nil, FailureNone},
		{"非法地址异常", &ExceptionError{Function: 3, Code: ExcIllegalDataAddress}, FailureRejected},
		{"非法数据值异常", &ExceptionError{Function: 3, Code: ExcIllegalDataValue}, FailureRejected},
		{"设备故障异常", &ExceptionError{Function: 3, Code: ExcServerDeviceFailure}, FailureRejected},
		{"设备受理中", &ExceptionError{Function: 3, Code: ExcAcknowledge}, FailureBusy},
		{"设备忙", &ExceptionError{Function: 3, Code: ExcServerDeviceBusy}, FailureBusy},
		{"上下文超时", context.DeadlineExceeded, FailureTimeout},
		{"网络超时", timeoutError{}, FailureTimeout},
		{"连接断开", io.EOF, FailureOffline},
		{"对端重置", net.ErrClosed, FailureOffline},
		{"事务号不匹配", ErrTransactionMismatch, FailureCorrupt},
		{"寄存器数量不符", ErrRegisterCount, FailureCorrupt},
		{"坏异常码", ErrBadExceptionCode, FailureCorrupt},
		{"写入白名单外", ErrWriteNotAllowed, FailureRejected},
		{"未登记通道", ErrUnknownChannel, FailureRejected},
		{"未知错误", errors.New("未分类故障"), FailureUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.err); got != tc.want {
				t.Fatalf("得到 %q，期望 %q", got, tc.want)
			}
		})
	}
}

// TestReasonCode 校验 §9.1 原因码映射：拒绝→INVALID_REQUEST、忙→DEVICE_NOT_READY、
// 超时→DEVICE_RESULT_UNKNOWN、坏帧/断线→DEVICE_OFFLINE、设备故障→DEVICE_FAULT。
func TestReasonCode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"无错误", nil, ""},
		{"非法功能码", &ExceptionError{Function: 3, Code: ExcIllegalFunction}, "DEVICE_CAPABILITY_MISSING"},
		{"非法地址", &ExceptionError{Function: 3, Code: ExcIllegalDataAddress}, "INVALID_REQUEST"},
		{"设备故障", &ExceptionError{Function: 3, Code: ExcServerDeviceFailure}, "DEVICE_FAULT"},
		{"存储校验", &ExceptionError{Function: 3, Code: ExcMemoryParityError}, "DEVICE_FAULT"},
		{"设备忙", &ExceptionError{Function: 3, Code: ExcServerDeviceBusy}, "DEVICE_NOT_READY"},
		{"网关无响应", &ExceptionError{Function: 3, Code: ExcGatewayTargetFailed}, "DEVICE_OFFLINE"},
		{"超时", context.DeadlineExceeded, "DEVICE_RESULT_UNKNOWN"},
		{"断线", io.EOF, "DEVICE_OFFLINE"},
		{"坏帧", ErrLengthMismatch, "DEVICE_OFFLINE"},
		{"本地校验", ErrQuantityRange, "INVALID_REQUEST"},
		{"未知错误", errors.New("未分类故障"), "DEVICE_RESULT_UNKNOWN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ReasonCode(tc.err); got != tc.want {
				t.Fatalf("得到 %q，期望 %q", got, tc.want)
			}
		})
	}
}

// TestDecideRetry 覆盖 §2.4 处置规则：拒绝不重发；忙/确认中有限退避重发；
// 已发送的超时、坏帧、断线必须先对账；确认未发送才允许原命令重试。
func TestDecideRetry(t *testing.T) {
	cases := []struct {
		name          string
		err           error
		sent          bool
		attempt       int
		wantRetry     bool
		wantReconcile bool
		wantReason    string
	}{
		{"成功", nil, true, 0, false, false, ""},
		{"明确拒绝", &ExceptionError{Function: 6, Code: ExcIllegalDataAddress}, true, 0, false, false, "INVALID_REQUEST"},
		{"设备忙首次", &ExceptionError{Function: 6, Code: ExcServerDeviceBusy}, true, 0, true, false, "DEVICE_NOT_READY"},
		{"设备忙超出重试上限", &ExceptionError{Function: 6, Code: ExcServerDeviceBusy}, true, MaxAutoRetries, false, false, "DEVICE_NOT_READY"},
		{"已发送超时需对账", context.DeadlineExceeded, true, 0, false, true, "DEVICE_RESULT_UNKNOWN"},
		{"已发送坏帧需对账", ErrTransactionMismatch, true, 0, false, true, "DEVICE_RESULT_UNKNOWN"},
		{"已发送断线需对账", io.EOF, true, 0, false, true, "DEVICE_RESULT_UNKNOWN"},
		{"未发送超时可重试", context.DeadlineExceeded, false, 0, true, false, "DEVICE_OFFLINE"},
		{"未发送断线可重试", io.EOF, false, 0, true, false, "DEVICE_OFFLINE"},
		{"未知错误需对账", errors.New("未分类"), true, 0, false, true, "DEVICE_RESULT_UNKNOWN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DecideRetry(tc.err, tc.sent, tc.attempt)
			if got.Retry != tc.wantRetry || got.Reconcile != tc.wantReconcile || got.Reason != tc.wantReason {
				t.Fatalf("得到 %+v，期望 retry=%v reconcile=%v reason=%q",
					got, tc.wantRetry, tc.wantReconcile, tc.wantReason)
			}
		})
	}
}

// TestBackoff 校验重连退避 1/2/4/5 秒并保持 5 秒上限。
func TestBackoff(t *testing.T) {
	cases := map[int]time.Duration{0: time.Second, 1: time.Second, 2: 2 * time.Second,
		3: 4 * time.Second, 4: 5 * time.Second, 9: 5 * time.Second}
	for attempt, want := range cases {
		if got := Backoff(attempt); got != want {
			t.Fatalf("第 %d 次退避 %v，期望 %v", attempt, got, want)
		}
	}
}

// TestDefaultTiming 校验 §3.2 设计初值：轮询 500 ms、等待动作 250 ms、空闲 1 s、
// 通信超时 3 s、状态有效期 3 s、失联 15 s。
func TestDefaultTiming(t *testing.T) {
	got := DefaultTiming()
	want := Timing{
		CommTimeout:    3 * time.Second,
		PollInterval:   500 * time.Millisecond,
		ActionInterval: 250 * time.Millisecond,
		IdleInterval:   time.Second,
		StateValidity:  3 * time.Second,
		LostTimeout:    15 * time.Second,
	}
	if got != want {
		t.Fatalf("得到 %+v，期望 %+v", got, want)
	}
}

// TestFreshness 覆盖 P-05：空缓存、过期采样、倒序采样与重复序号都不成立 FRESH。
func TestFreshness(t *testing.T) {
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	var f Freshness
	if f.Fresh(base, 3*time.Second) {
		t.Fatalf("空缓存不应新鲜")
	}
	if !f.Observe(base, 1) {
		t.Fatalf("首个样本应接受")
	}
	if !f.Fresh(base.Add(3*time.Second), 3*time.Second) {
		t.Fatalf("有效期内应新鲜")
	}
	if f.Fresh(base.Add(3*time.Second+time.Millisecond), 3*time.Second) {
		t.Fatalf("超过有效期不应新鲜")
	}
	if f.Observe(base.Add(time.Second), 1) {
		t.Fatalf("重复序号不应推进快照")
	}
	if f.Observe(base.Add(-time.Second), 2) {
		t.Fatalf("倒序样本不应推进快照")
	}
	if !f.Observe(base.Add(2*time.Second), 2) {
		t.Fatalf("递增序号与正向时间应接受")
	}
	f.Invalidate()
	if f.Fresh(base.Add(2*time.Second), 3*time.Second) {
		t.Fatalf("失效后不应新鲜")
	}
	if f.SnapshotSeq != 2 {
		t.Fatalf("失效应保留序号用于诊断，得到 %d", f.SnapshotSeq)
	}
	if !f.Observe(base.Add(3*time.Second), 3) {
		t.Fatalf("重新采集成功后应恢复可用")
	}
	if f.Fresh(base.Add(3*time.Second), 0) {
		t.Fatalf("有效期非正数不应新鲜")
	}
}
