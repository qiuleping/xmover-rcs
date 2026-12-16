// 迁移入口：作为独立发布步骤应用数据库迁移（10软件开发方案 §5，D03-1 适配层）。
//
// 驱动与连接串由适配层配置解析：RCS_DB_DRIVER/RCS_DB_DSN 选型，RCS_PG_URL 兼容；
// 迁移经 postgres 适配器执行，新增引擎按同一接口接入独立迁移目录。
//
//	go run ./cmd/migrate -domain core
//
// 迁移目录缺省为当前工作目录下 migrations/<domain>，脚本从模块根运行即可。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"rcs.local/runtime/internal/store"
	"rcs.local/runtime/internal/store/postgres"
)

func main() {
	domain := flag.String("domain", "", "迁移域：core 或 map")
	dir := flag.String("dir", "", "迁移目录（缺省为当前工作目录 migrations/<domain>）")
	flag.Parse()

	if *domain != "core" && *domain != "map" {
		fmt.Fprintln(os.Stderr, "参数 -domain 必须为 core 或 map")
		os.Exit(1)
	}
	// 适配层配置：driver 选型 + 连接串（RCS_DB_DSN 优先，RCS_PG_URL 兼容）。
	dbCfg, err := store.LoadDBConfig(os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "数据库配置错误: %v\n", err)
		os.Exit(1)
	}
	migDir := *dir
	if migDir == "" {
		migDir = filepath.Join("migrations", *domain)
	}

	ctx := context.Background()
	adapter, err := postgres.Open(ctx, dbCfg.DSN)
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接数据库失败: %v\n", err)
		os.Exit(1)
	}
	defer adapter.Close()

	if err := store.Migrate(ctx, adapter, *domain, migDir); err != nil {
		fmt.Fprintf(os.Stderr, "迁移失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("%s 域迁移完成（driver=%s）\n", *domain, dbCfg.Driver)
}
