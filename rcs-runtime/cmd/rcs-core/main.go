// rcs-core 服务入口：连接 PostgreSQL，提供 TaskControl gRPC 服务（D05）。
//
// 站点隔离由服务实例持有单一站点 ID 保证；迁移由发布步骤 cmd/migrate 执行，
// 本入口不自动迁移。启动前需完成对应站点迁移并配置 RCS_SITE_ID / RCS_PG_URL / RCS_GRPC_ADDR。
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"google.golang.org/grpc"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("service", "rcs-core")
	siteID := os.Getenv("RCS_SITE_ID")
	pgURL := os.Getenv("RCS_PG_URL")
	grpcAddr := os.Getenv("RCS_GRPC_ADDR")
	var missing []string
	if siteID == "" {
		missing = append(missing, "RCS_SITE_ID")
	}
	if pgURL == "" {
		missing = append(missing, "RCS_PG_URL")
	}
	if grpcAddr == "" {
		missing = append(missing, "RCS_GRPC_ADDR")
	}
	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "缺少必填配置: %v\n", missing)
		os.Exit(1)
	}
	logger = logger.With("siteId", siteID)

	ctx := context.Background()
	store, err := core.NewStore(ctx, pgURL)
	if err != nil {
		logger.Error("connect database", "error", err)
		os.Exit(1)
	}
	defer store.Close()

	listener, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		logger.Error("listen", "addr", grpcAddr, "error", err)
		os.Exit(1)
	}
	grpcServer := grpc.NewServer()
	svc := core.NewService(store, siteID)
	rcsv1.RegisterTaskControlServer(grpcServer, svc)
	rcsv1.RegisterReleaseActivationServer(grpcServer, svc)
	logger.Info("rcs-core listening", "address", listener.Addr().String())

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		if err := grpcServer.Serve(listener); err != nil {
			logger.Error("serve", "error", err)
			os.Exit(1)
		}
	}()
	<-stop
	logger.Info("rcs-core stopping")
	grpcServer.GracefulStop()
	logger.Info("rcs-core stopped")
}
