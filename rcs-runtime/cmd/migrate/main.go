// 迁移入口：作为独立发布步骤应用数据库迁移（10软件开发方案 §5）。
//
// 应用启动只校验数据库版本，迁移由本命令在发布步骤执行：
//
//	go run ./cmd/migrate -domain core -url "$RCS_PG_URL"
//
// 迁移目录缺省为当前工作目录下 migrations/<domain>，脚本从模块根运行即可。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jackc/pgx/v5"

	"rcs.local/runtime/internal/store"
)

func main() {
	domain := flag.String("domain", "", "迁移域：core 或 map")
	url := flag.String("url", os.Getenv("RCS_PG_URL"), "PostgreSQL 连接串（缺省取 RCS_PG_URL）")
	dir := flag.String("dir", "", "迁移目录（缺省为当前工作目录 migrations/<domain>）")
	flag.Parse()

	if *domain != "core" && *domain != "map" {
		fmt.Fprintln(os.Stderr, "参数 -domain 必须为 core 或 map")
		os.Exit(1)
	}
	if *url == "" {
		fmt.Fprintln(os.Stderr, "缺少 PostgreSQL 连接串：-url 或环境变量 RCS_PG_URL")
		os.Exit(1)
	}
	migDir := *dir
	if migDir == "" {
		migDir = filepath.Join("migrations", *domain)
	}

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, *url)
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接数据库失败: %v\n", err)
		os.Exit(1)
	}
	defer conn.Close(ctx)

	if err := store.Migrate(ctx, conn, *domain, migDir); err != nil {
		fmt.Fprintf(os.Stderr, "迁移失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("%s 域迁移完成\n", *domain)
}
