// rcs-core 服务入口：连接 PostgreSQL（适配层驱动配置），提供 TaskControl、
// CallbackOutbox、ReleaseActivation、DeviceEvents 与 OpsStatus gRPC 服务
// （D05/D06/D09/D13，D17 运维审计与 mTLS）。
//
// 站点隔离由服务实例持有单一站点 ID 保证；迁移由发布步骤 cmd/migrate 执行，
// 本入口不自动迁移。启动前需完成对应站点迁移并配置 RCS_SITE_ID 与数据库连接
// （RCS_DB_DRIVER/RCS_DB_DSN 选型，RCS_PG_URL 兼容入口）及 RCS_GRPC_ADDR。
// 站点私网双向 TLS：配置 RCS_TLS_CA/RCS_TLS_CERT/RCS_TLS_KEY 时校验调用方证书，
// 未配置时明文兼容（D17）。
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"google.golang.org/grpc"

	"rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/platform"
	"rcs.local/runtime/internal/store"
	"rcs.local/runtime/internal/store/postgres"
)

func main() {
	logger := platform.NewLogger("rcs-core")
	siteID := os.Getenv("RCS_SITE_ID")
	grpcAddr := os.Getenv("RCS_GRPC_ADDR")
	var missing []string
	if siteID == "" {
		missing = append(missing, "RCS_SITE_ID")
	}
	if grpcAddr == "" {
		missing = append(missing, "RCS_GRPC_ADDR")
	}
	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "缺少必填配置: %v\n", missing)
		os.Exit(1)
	}
	logger = logger.With("siteId", siteID)

	// 数据库适配层配置：driver 选型与连接串（RCS_PG_URL 兼容既有部署）。
	dbCfg, err := store.LoadDBConfig(os.Getenv)
	if err != nil {
		logger.Error("database configuration", "error", err)
		os.Exit(1)
	}
	ctx := context.Background()
	adapter, err := postgres.Open(ctx, dbCfg.DSN)
	if err != nil {
		logger.Error("connect database", "error", err)
		os.Exit(1)
	}
	defer adapter.Close()
	st := core.NewStoreWithDB(adapter)
	defer st.Close()

	// 服务端 mTLS：配置错误启动报错；未配置明文兼容。
	tlsOpt, err := platform.ServerTLSOption(os.Getenv)
	if err != nil {
		logger.Error("tls configuration", "error", err)
		os.Exit(1)
	}
	var serverOpts []grpc.ServerOption
	if tlsOpt != nil {
		serverOpts = append(serverOpts, tlsOpt)
		logger.Info("mTLS enabled")
	}
	listener, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		logger.Error("listen", "addr", grpcAddr, "error", err)
		os.Exit(1)
	}
	grpcServer := grpc.NewServer(serverOpts...)
	svc := core.NewServiceWithLogger(st, siteID, logger)
	rcsv1.RegisterTaskControlServer(grpcServer, svc)
	rcsv1.RegisterCallbackOutboxServer(grpcServer, svc)
	rcsv1.RegisterReleaseActivationServer(grpcServer, svc)
	rcsv1.RegisterDeviceEventsServer(grpcServer, svc)
	rcsv1.RegisterOpsStatusServer(grpcServer, svc)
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
