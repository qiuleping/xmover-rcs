// rcs-map 服务入口（D08/D09）：连接制品域 PostgreSQL，提供布局接收 HTTP 路由与
// MapRelease gRPC 服务（草稿、发布、制品读取；发布提交核心激活）。迁移由发布步骤 cmd/migrate 执行。
package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/maps"
	"rcs.local/runtime/internal/store"
	storepostgres "rcs.local/runtime/internal/store/postgres"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("service", "rcs-map")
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
		Handler:           maps.NewHandler(maps.NewLayoutReceiver(st), logger),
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

	// gRPC：MapRelease（草稿、发布与制品读取；发布提交核心激活）。
	var core rcsv1.ReleaseActivationClient
	if cfg.CoreAddr != "" {
		coreConn, err := grpc.NewClient(cfg.CoreAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			logger.Error("connect core", "error", err)
			os.Exit(1)
		}
		defer coreConn.Close()
		core = rcsv1.NewReleaseActivationClient(coreConn)
		logger.Info("rcs-map core client ready", "coreAddr", cfg.CoreAddr)
	}
	grpcServer := grpc.NewServer()
	rcsv1.RegisterMapReleaseServer(grpcServer, maps.NewService(st, cfg.SiteID, core))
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

	<-ctx.Done()
	logger.Info("rcs-map stopping")
	grpcServer.GracefulStop()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
	logger.Info("rcs-map stopped")
}
