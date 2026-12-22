// rcs-map 服务入口（D08/D09，D17 mTLS 与脱敏日志）：连接制品域 PostgreSQL，
// 提供布局接收 HTTP 路由与 MapRelease gRPC 服务（草稿、发布、制品读取；
// 发布提交核心激活）。迁移由发布步骤 cmd/migrate 执行。
package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/maps"
	"rcs.local/runtime/internal/platform"
	"rcs.local/runtime/internal/store"
	storepostgres "rcs.local/runtime/internal/store/postgres"
)

func main() {
	logger := platform.NewLogger("rcs-map")
	cfg, err := maps.LoadConfig(os.Getenv)
	if err != nil {
		logger.Error("configuration", "error", err)
		os.Exit(1)
	}
	logger = logger.With("siteId", cfg.SiteID)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 数据库适配层配置：driver 选型与连接串（RCS_PG_URL 兼容既有部署）。
	dbCfg, err := store.LoadDBConfig(os.Getenv)
	if err != nil {
		logger.Error("database configuration", "error", err)
		os.Exit(1)
	}
	adapter, err := storepostgres.Open(ctx, dbCfg.DSN)
	if err != nil {
		logger.Error("connect database", "error", err)
		os.Exit(1)
	}
	defer adapter.Close()
	st := maps.NewStoreWithDB(adapter)
	defer st.Close()

	// HTTP：布局接收路由与健康/就绪探针。
	httpServer := &http.Server{
		Handler:           maps.NewHandler(maps.NewLayoutReceiver(st), logger, cfg.LayoutToken),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	httpListener, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		logger.Error("listen http", "addr", cfg.HTTPAddr, "error", err)
		os.Exit(1)
	}
	go func() {
		if err := httpServer.Serve(httpListener); err != nil && err != http.ErrServerClosed {
			logger.Error("serve http", "error", err)
		}
	}()
	logger.Info("rcs-map http listening", "address", httpListener.Addr().String())
	// e2e 以 RCS_PRINT_ADDRS=1 读回内核实际分配的入站端口（RCS_MAP_HTTP_ADDR=127.0.0.1:0）。
	platform.PrintListenAddr("map-http", httpListener.Addr().String())

	// 服务端 mTLS 与客户端 mTLS：配置错误启动报错；未配置明文兼容。
	serverTLS, err := platform.ServerTLSOption(os.Getenv)
	if err != nil {
		logger.Error("tls configuration", "error", err)
		os.Exit(1)
	}
	clientTLS, err := platform.ClientTLSOption(os.Getenv)
	if err != nil {
		logger.Error("tls configuration", "error", err)
		os.Exit(1)
	}
	var serverOpts []grpc.ServerOption
	if serverTLS != nil {
		serverOpts = append(serverOpts, serverTLS)
		logger.Info("mTLS enabled")
	}

	// gRPC：MapRelease（草稿、发布与制品读取；发布提交核心激活）。
	var core rcsv1.ReleaseActivationClient
	if cfg.CoreAddr != "" {
		coreConn, err := grpc.NewClient(cfg.CoreAddr, clientTLS)
		if err != nil {
			logger.Error("connect core", "error", err)
			os.Exit(1)
		}
		defer coreConn.Close()
		core = rcsv1.NewReleaseActivationClient(coreConn)
		logger.Info("rcs-map core client ready", "coreAddr", cfg.CoreAddr)
	}
	grpcServer := grpc.NewServer(serverOpts...)
	rcsv1.RegisterMapReleaseServer(grpcServer, maps.NewServiceWithOptions(
		st, cfg.SiteID, core, cfg.GrantSecret, maps.ServiceOptions{
			ImportTTL:             cfg.ImportTTL,
			ExportFormatVersion:   cfg.ExportFormatVersion,
			ManifestFormatVersion: cfg.ManifestFormatVersion,
			SnapshotCacheEntries:  cfg.SnapshotCacheEntries,
			CompileCacheEntries:   cfg.CompileCacheEntries,
			PreviewSameLimit:      cfg.PreviewSameLimit,
			PreviewCrossLimit:     cfg.PreviewCrossLimit,
			PreviewBudget:         cfg.PreviewBudget,
			Prewarm:               cfg.Prewarm,
			PrewarmMaps:           cfg.PrewarmMaps,
		}))
	grpcListener, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Error("listen grpc", "addr", cfg.GRPCAddr, "error", err)
		os.Exit(1)
	}
	go func() {
		if err := grpcServer.Serve(grpcListener); err != nil {
			logger.Error("serve grpc", "error", err)
		}
	}()
	logger.Info("rcs-map grpc listening", "address", grpcListener.Addr().String())
	// e2e 以 RCS_PRINT_ADDRS=1 读回内核实际分配的入站端口（RCS_MAP_GRPC_ADDR=127.0.0.1:0）。
	platform.PrintListenAddr("map-grpc", grpcListener.Addr().String())

	<-ctx.Done()
	logger.Info("rcs-map stopping")
	grpcServer.GracefulStop()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
	logger.Info("rcs-map stopped")
}
