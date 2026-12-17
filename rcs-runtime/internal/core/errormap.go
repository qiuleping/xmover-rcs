package core

// 错误映射业务化（§4.1 可维护性）：服务层兜底把非 gRPC 状态错误（裸存储/驱动
// 错误）映射为明确业务原因，减少 Unknown 返回网关；业务错误（status.Error 且
// 非 Unknown）原样透传，保持调用方按状态码决策（如 ErrCommitUnknown 重试路径
// 依赖原始错误经适配层转换，不受影响）。

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"rcs.local/runtime/internal/store"
)

// wrapStoreErr 把存储层错误映射为业务 gRPC 错误（what 为失败操作名，如"任务受理"）。
func wrapStoreErr(err error, what string) error {
	if err == nil {
		return nil
	}
	// 已是明确业务错误（状态码非 Unknown）原样透传。
	if se, ok := status.FromError(err); ok && se.Code() != codes.Unknown {
		return err
	}
	switch store.Classify(err) {
	case store.ErrClassNotFound:
		return status.Errorf(codes.NotFound, "NOT_FOUND: %s对象未找到", what)
	case store.ErrClassUnavailable:
		return status.Error(codes.Unavailable, "STORE_UNAVAILABLE: "+what+"失败（存储不可用）")
	case store.ErrClassUnique:
		return status.Errorf(codes.AlreadyExists, "IDEMPOTENCY_CONFLICT: %s冲突", what)
	case store.ErrClassVersionConflict:
		return status.Errorf(codes.FailedPrecondition, "VERSION_CONFLICT: %s版本竞争", what)
	case store.ErrClassResultUnknown:
		return status.Errorf(codes.Internal, "STORE_RESULT_UNKNOWN: %s结果不明（请重查确认）", what)
	default:
		return status.Errorf(codes.Internal, "STORE_ERROR: %s失败: %v", what, err)
	}
}
