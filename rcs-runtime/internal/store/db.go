// Package store 提供数据层基础：数据库适配层接口、错误类别、迁移执行与驱动配置。
//
// 适配层把连接、事务、查询、锁与错误转换收口到适配器（D03-1，16数据库适配层设计 §2）。
// 业务模块（rcs-core/rcs-map）通过 DB/Tx 接口访问数据库，不依赖具体驱动类型；
// 新增引擎按同一接口交付适配器与独立迁移。
package store

import (
	"context"
	"errors"
	"net"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrNoRows 是适配层统一的"未找到"哨兵（Q10 与驱动解耦：适配器把驱动层的
// 无行错误转换为本哨兵，业务层按此定位缺失对象，不依赖 pgx 类型）。
var ErrNoRows = errors.New("rcs.store: no rows in result set")

// ErrCommitUnknown 是提交结果未知哨兵（Q10）：适配器在 Commit 阶段收到连接类
// 错误时返回，表示服务器可能已提交、应答中断；业务层应重查确认而不是直接失败。
var ErrCommitUnknown = errors.New("rcs.store: commit result unknown")

// CommandTag 表示一条已执行语句的结果（影响行数等）。
type CommandTag interface {
	RowsAffected() int64
}

// Row 是单行查询结果。
type Row interface {
	Scan(dest ...any) error
}

// Rows 是多行查询结果。
type Rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close()
}

// Querier 是适配层统一查询入口（连接池与事务共用，业务回调内同一连接）。
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) Row
	Query(ctx context.Context, sql string, args ...any) (Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (CommandTag, error)
}

// Tx 是适配层事务：业务操作与 Outbox/命令意图在同一事务内提交。
type Tx interface {
	Querier
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

// DB 是适配层数据库连接（连接池语义）。
type DB interface {
	Querier
	Begin(ctx context.Context) (Tx, error)
	Close()
}

// ErrorClass 是可移植错误类别（16数据库适配层设计 §3 错误转换）。
type ErrorClass int

// 错误类别：业务层据此决定重试、对账或拒绝，不依赖驱动 SQLSTATE。
const (
	ErrClassUnknown         ErrorClass = iota
	ErrClassNotFound                   // 对象未找到（原键查证）
	ErrClassUnique                     // 唯一业务键冲突（同键异参）
	ErrClassVersionConflict            // 版本/序列化/锁冲突（可确认未提交）
	ErrClassUnavailable                // 存储不可用
	ErrClassResultUnknown              // 提交结果未知（驱动/Commit 路径映射）
)

// Classify 把驱动错误转换为业务可处理的类别（Q10：无行错误按适配层哨兵判定，
// 不再直接关联 pgx.ErrNoRows；其余按 SQLSTATE 归类）。
func Classify(err error) ErrorClass {
	if err == nil {
		return ErrClassUnknown
	}
	if errors.Is(err, ErrNoRows) {
		return ErrClassNotFound
	}
	// 网络层错误（连接失败/断开）视为存储不可用（Q10 语义收敛：不依赖驱动类型）。
	var netErr net.Error
	if errors.As(err, &netErr) {
		return ErrClassUnavailable
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505": // unique_violation
			return ErrClassUnique
		case "40001", "40P01", "55P03": // serialization_failure / deadlock_detected / lock_not_available
			return ErrClassVersionConflict
		case "08001", "08003", "08006", "57P01", "57P02", "57P03": // 连接与管理关闭类
			return ErrClassUnavailable
		}
	}
	return ErrClassUnknown
}
