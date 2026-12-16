// Package store 提供数据层基础：数据库迁移执行与存储访问入口。
//
// 迁移约定：迁移 SQL 文件不携带 BEGIN/COMMIT，由执行器在单个事务中执行，
// 任一迁移失败整体回滚，保证无半笔提交。执行域（core）与制品域（map）
// 使用独立迁移记录与数据库角色。迁移通过适配层 DB 接口执行，驱动无关。
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Migrate 按文件名顺序应用 dir 下该域尚未执行的迁移。
// 每个迁移与其版本记录在同一事务提交，失败整体回滚。已应用迁移按 domain+name 跳过。
func Migrate(ctx context.Context, conn DB, domain, dir string) error {
	if err := ensureMeta(ctx, conn); err != nil {
		return fmt.Errorf("准备迁移元数据: %w", err)
	}
	files, err := listSQL(dir)
	if err != nil {
		return err
	}
	applied, err := appliedMigrations(ctx, conn, domain)
	if err != nil {
		return err
	}
	for _, name := range files {
		if applied[name] {
			continue
		}
		content, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("读取迁移 %s/%s: %w", domain, name, err)
		}
		if err := applyOne(ctx, conn, domain, name, string(content)); err != nil {
			return fmt.Errorf("应用迁移 %s/%s: %w", domain, name, err)
		}
	}
	return nil
}

// ensureMeta 建立迁移元数据 schema 与记录表，记录表主键为 (domain, name)。
func ensureMeta(ctx context.Context, conn DB) error {
	_, err := conn.Exec(ctx, `
CREATE SCHEMA IF NOT EXISTS rcs_meta;
CREATE TABLE IF NOT EXISTS rcs_meta.schema_migrations (
    domain      text NOT NULL,
    name        text NOT NULL,
    checksum    text NOT NULL,
    applied_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (domain, name)
);`)
	return err
}

// listSQL 返回目录下按文件名排序的 .sql 文件列表。
func listSQL(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("读取迁移目录 %s: %w", dir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// appliedMigrations 返回该域已应用的迁移文件名集合。
func appliedMigrations(ctx context.Context, conn DB, domain string) (map[string]bool, error) {
	rows, err := conn.Query(ctx, `SELECT name FROM rcs_meta.schema_migrations WHERE domain = $1`, domain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	applied := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		applied[name] = true
	}
	return applied, rows.Err()
}

// applyOne 在单个事务中执行迁移 SQL 并写入版本记录，任一失败即整体回滚。
// 迁移 SQL 无参数，走 simple protocol 一次执行文件内全部语句。
func applyOne(ctx context.Context, conn DB, domain, name, sql string) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }() // 提交成功后回滚为空操作

	if _, err := tx.Exec(ctx, sql); err != nil {
		return fmt.Errorf("执行 SQL: %w", err)
	}
	// 记录迁移校验和，供版本一致性核对（D01 契约检查同类机制）。
	sum := sha256.Sum256([]byte(sql))
	if _, err := tx.Exec(ctx,
		`INSERT INTO rcs_meta.schema_migrations (domain, name, checksum) VALUES ($1, $2, $3)`,
		domain, name, hex.EncodeToString(sum[:16])); err != nil {
		return fmt.Errorf("记录版本: %w", err)
	}
	return tx.Commit(ctx)
}

// 迁移通过适配层 DB 接口执行；既有 *pgx.Conn 调用方使用 postgres.WrapConn 包装。
