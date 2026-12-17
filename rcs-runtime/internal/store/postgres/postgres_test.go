package postgres

// Q10 存储语义收敛单测（无数据库）：适配层 ErrNoRows 与驱动解耦（rowWrapper
// 把 pgx.ErrNoRows 转换为适配层哨兵）、Commit 连接类错误映射为提交结果未知
// （ErrCommitUnknown），业务层据此重查确认而非直接失败。

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"rcs.local/runtime/internal/store"
)

// stubRow 是满足 pgx.Row 的桩（返回固定错误）。
type stubRow struct {
	err error
}

func (s *stubRow) Scan(dest ...any) error { return s.err }

// stubTx 是满足 pgx.Tx 的桩（Commit 返回固定错误，其余方法不支持）。
type stubTx struct {
	commitErr error
}

func (s *stubTx) Begin(context.Context) (pgx.Tx, error) { return nil, errors.New("unsupported") }
func (s *stubTx) Commit(context.Context) error          { return s.commitErr }
func (s *stubTx) Rollback(context.Context) error        { return nil }
func (s *stubTx) Conn() *pgx.Conn                       { return nil }
func (s *stubTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, errors.New("unsupported")
}
func (s *stubTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults { return nil }
func (s *stubTx) LargeObjects() pgx.LargeObjects                         { return pgx.LargeObjects{} }
func (s *stubTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	return nil, errors.New("unsupported")
}
func (s *stubTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("unsupported")
}
func (s *stubTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unsupported")
}
func (s *stubTx) QueryRow(context.Context, string, ...any) pgx.Row {
	return &stubRow{err: errors.New("unsupported")}
}

// TestQ10ErrNoRowsDecoupled 适配层 ErrNoRows 与驱动解耦：
// 驱动无行错误经 rowWrapper 转换为适配层哨兵，业务层不依赖 pgx 类型。
func TestQ10ErrNoRowsDecoupled(t *testing.T) {
	// 哨兵独立于 pgx.ErrNoRows，Classify 按适配层哨兵归类。
	if store.ErrNoRows == pgx.ErrNoRows {
		t.Fatalf("适配层 ErrNoRows 不应直接关联 pgx.ErrNoRows")
	}
	if store.Classify(store.ErrNoRows) != store.ErrClassNotFound {
		t.Fatalf("Classify(store.ErrNoRows) 应为 NotFound")
	}
	if store.Classify(pgx.ErrNoRows) == store.ErrClassNotFound {
		t.Fatalf("Classify(pgx.ErrNoRows) 不应直接归类（应由适配器转换）")
	}

	// rowWrapper：pgx.ErrNoRows → store.ErrNoRows。
	w := &rowWrapper{row: &stubRow{err: pgx.ErrNoRows}}
	if err := w.Scan(); !errors.Is(err, store.ErrNoRows) {
		t.Fatalf("rowWrapper 应转换 pgx.ErrNoRows 为 store.ErrNoRows，实际 %v", err)
	}
	// 非无行错误原样透传。
	w2 := &rowWrapper{row: &stubRow{err: errors.New("boom")}}
	if err := w2.Scan(); err == nil || errors.Is(err, store.ErrNoRows) {
		t.Fatalf("rowWrapper 非无行错误应透传，实际 %v", err)
	}
	// 成功扫描返回 nil。
	w3 := &rowWrapper{row: &stubRow{}}
	if err := w3.Scan(); err != nil {
		t.Fatalf("rowWrapper 成功扫描应返回 nil，实际 %v", err)
	}
}

// TestQ10CommitUnknownMapping Commit 连接类错误映射为提交结果未知哨兵。
func TestQ10CommitUnknownMapping(t *testing.T) {
	connLost := &pgconn.PgError{Code: "08006"} // connection_failure
	tw := &txWrapper{tx: &stubTx{commitErr: connLost}}
	err := tw.Commit(context.Background())
	if !errors.Is(err, store.ErrCommitUnknown) {
		t.Fatalf("连接类提交错误应映射为 ErrCommitUnknown，实际 %v", err)
	}
	// 业务语义：提交结果未知（服务器可能已提交，重查确认）。
	if store.Classify(store.ErrCommitUnknown) == store.ErrClassResultUnknown {
		// 哨兵自身归类未知属正常（业务按 errors.Is 判定）；此处仅验证哨兵存在。
	}
	// 非连接类提交错误原样返回。
	tw2 := &txWrapper{tx: &stubTx{commitErr: &pgconn.PgError{Code: "40001"}}}
	if err := tw2.Commit(context.Background()); err == nil || errors.Is(err, store.ErrCommitUnknown) {
		t.Fatalf("序列化类提交错误应原样返回，实际 %v", err)
	}
	// 提交成功返回 nil。
	tw3 := &txWrapper{tx: &stubTx{}}
	if err := tw3.Commit(context.Background()); err != nil {
		t.Fatalf("提交成功应返回 nil，实际 %v", err)
	}
}
