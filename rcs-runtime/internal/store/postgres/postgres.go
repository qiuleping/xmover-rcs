// Package postgres 提供 PostgreSQL 数据库适配器（D03-1 首个实现）。
//
// 复用 pgx/v5 连接池、参数绑定、行锁与 SQLSTATE 错误转换，按执行域及制品域
// 组织业务访问；连接、事务与错误类别收口到 internal/store 的适配层接口，
// 业务模块不依赖 pgx 类型。新增引擎按同一接口交付独立适配器。
package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"rcs.local/runtime/internal/store"
)

// Postgres 是 PostgreSQL 适配器：连接池与统一查询/事务入口。
type Postgres struct {
	pool *pgxpool.Pool
}

// Open 建立 PostgreSQL 连接池（凭据仅在此进入适配器）。
func Open(ctx context.Context, dsn string) (*Postgres, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("创建 PostgreSQL 连接池失败: %w", err)
	}
	return &Postgres{pool: pool}, nil
}

// Begin 开始事务（包装 pgx.Tx 到适配层 Tx 接口）。
func (p *Postgres) Begin(ctx context.Context) (store.Tx, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &txWrapper{tx: tx}, nil
}

// QueryRow 执行单行查询（包装 pgx.Row：驱动无行错误转换为适配层 ErrNoRows，Q10）。
func (p *Postgres) QueryRow(ctx context.Context, sql string, args ...any) store.Row {
	return &rowWrapper{row: p.pool.QueryRow(ctx, sql, args...)}
}

// Query 执行多行查询（pgx.Rows 满足适配层 Rows 接口）。
func (p *Postgres) Query(ctx context.Context, sql string, args ...any) (store.Rows, error) {
	rows, err := p.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// Exec 执行写语句（pgconn.CommandTag 满足适配层 CommandTag 接口）。
func (p *Postgres) Exec(ctx context.Context, sql string, args ...any) (store.CommandTag, error) {
	tag, err := p.pool.Exec(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return tag, nil
}

// Close 关闭连接池。
func (p *Postgres) Close() {
	p.pool.Close()
}

// rowWrapper 包装 pgx.Row：Scan 时把驱动无行错误转换为适配层 ErrNoRows
// （Q10 业务层不依赖 pgx 类型）。
type rowWrapper struct {
	row pgx.Row
}

func (w *rowWrapper) Scan(dest ...any) error {
	if err := w.row.Scan(dest...); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.ErrNoRows
		}
		return err
	}
	return nil
}

// txWrapper 把 pgx.Tx 包装为适配层 Tx（方法返回类型转为适配层接口）。
type txWrapper struct {
	tx pgx.Tx
}

func (w *txWrapper) QueryRow(ctx context.Context, sql string, args ...any) store.Row {
	return &rowWrapper{row: w.tx.QueryRow(ctx, sql, args...)}
}

func (w *txWrapper) Query(ctx context.Context, sql string, args ...any) (store.Rows, error) {
	rows, err := w.tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (w *txWrapper) Exec(ctx context.Context, sql string, args ...any) (store.CommandTag, error) {
	tag, err := w.tx.Exec(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return tag, nil
}

// Commit 提交事务；连接类错误映射为提交结果未知哨兵（Q10：服务器可能已提交、
// 应答中断，业务层重查确认而非直接失败）。
func (w *txWrapper) Commit(ctx context.Context) error {
	err := w.tx.Commit(ctx)
	if err == nil {
		return nil
	}
	if store.Classify(err) == store.ErrClassUnavailable {
		return store.ErrCommitUnknown
	}
	return err
}

func (w *txWrapper) Rollback(ctx context.Context) error {
	return w.tx.Rollback(ctx)
}

// WrapConn 把既有 *pgx.Conn 包装为适配层 DB（迁移与既有调用兼容入口）。
func WrapConn(conn *pgx.Conn) store.DB {
	return &connWrapper{conn: conn}
}

// connWrapper 包装 *pgx.Conn 为适配层 DB（Begin 返回包装事务）。
type connWrapper struct {
	conn *pgx.Conn
}

func (c *connWrapper) Begin(ctx context.Context) (store.Tx, error) {
	tx, err := c.conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &txWrapper{tx: tx}, nil
}

func (c *connWrapper) QueryRow(ctx context.Context, sql string, args ...any) store.Row {
	return &rowWrapper{row: c.conn.QueryRow(ctx, sql, args...)}
}

func (c *connWrapper) Query(ctx context.Context, sql string, args ...any) (store.Rows, error) {
	rows, err := c.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (c *connWrapper) Exec(ctx context.Context, sql string, args ...any) (store.CommandTag, error) {
	tag, err := c.conn.Exec(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return tag, nil
}

func (c *connWrapper) Close() { c.conn.Close(context.Background()) }
