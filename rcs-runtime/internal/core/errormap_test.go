package core

// 错误映射业务化单测（§4.1）：wrapStoreErr 把适配层错误类别映射为明确业务原因
// 与状态码（减少 Unknown 返回网关），业务错误原样透传。

import (
	"errors"
	"net"
	"syscall"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/store"
)

// TestWrapStoreErrMapsClasses 适配层错误类别 → 业务状态码/原因。
func TestWrapStoreErrMapsClasses(t *testing.T) {
	cases := []struct {
		name string
		in   error
		want codes.Code
	}{
		{"存储不可用", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, codes.Unavailable},
		{"提交结果未知", store.ErrCommitUnknown, codes.Internal},
		{"无行未找到", store.ErrNoRows, codes.NotFound},
		{"裸驱动错误", errors.New("boom"), codes.Internal},
	}
	for _, c := range cases {
		err := wrapStoreErr(c.in, "任务受理")
		if code := status.Code(err); code != c.want {
			t.Errorf("%s: 状态码 %s，期望 %s（原因 %v）", c.name, code, c.want, err)
		}
		if status.Code(err) == codes.Unknown {
			t.Errorf("%s: 不应返回 Unknown", c.name)
		}
	}
	// 明确业务错误原样透传（消息与状态码不变）。
	orig := status.Error(codes.AlreadyExists, "IDEMPOTENCY_CONFLICT: 同键异参")
	if got := wrapStoreErr(orig, "任务受理"); got != orig {
		t.Errorf("业务错误应原样透传，实际 %v", got)
	}
	if got := wrapStoreErr(nil, "任务受理"); got != nil {
		t.Errorf("nil 错误应返回 nil，实际 %v", got)
	}
}

// TestWrapStoreErrUnknownPassthrough Unknown 状态错误也被重新归类（非 Unknown 透传）。
func TestWrapStoreErrUnknownPassthrough(t *testing.T) {
	unk := status.Error(codes.Unknown, "transport is closing")
	err := wrapStoreErr(unk, "设备状态上报")
	if status.Code(err) == codes.Unknown {
		t.Fatalf("Unknown 状态错误应被归类，实际仍 Unknown: %v", err)
	}
}
