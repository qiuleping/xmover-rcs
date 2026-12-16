// rcs-api 服务入口：加载站点配置、连接 rcs-core，组装 V2.13 入口路由并监听。
//
// D04 实现 WMS V2.13 五条路由的报文映射与入口契约验证。核心调用使用 gRPC；
// 生产启动需 rcs-core 可达，入口契约测试由替身核心承担（tests/contract）。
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

	"rcs.local/runtime/internal/api"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("service", "rcs-api")
	cfg, err := api.LoadConfig(os.Getenv)
	if err != nil {
		logger.Error("configuration", "error", err)
		os.Exit(1)
	}
	logger = logger.With("siteId", cfg.SiteID)

	// 连接 rcs-core（私网 gRPC）。D04 阶段核心未部署时启动失败并报告地址。
	coreConn, err := grpc.NewClient(cfg.CoreAddr,
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		logger.Error("connect core", "error", err)
		os.Exit(1)
	}
	defer coreConn.Close()
	core := rcsv1.NewTaskControlClient(coreConn)

	// D16 地图管理路由：配置 rcs-map 地址时连接并挂载授权管理路由与地图编辑器界面。
	root := http.NewServeMux()
	root.Handle("/", api.NewHandler(cfg, core, logger))
	if cfg.MapAddr != "" {
		mapConn, err := grpc.NewClient(cfg.MapAddr,
			grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			logger.Error("connect map", "error", err)
			os.Exit(1)
		}
		defer mapConn.Close()
		root.Handle("/api/", api.NewAdminHandler(cfg, rcsv1.NewMapReleaseClient(mapConn), logger))
		root.Handle("/ui/", api.NewAdminHandler(cfg, rcsv1.NewMapReleaseClient(mapConn), logger))
		logger.Info("map admin routes enabled", "mapAddr", cfg.MapAddr,
			"tokens", len(cfg.AdminTokens))
	}

	// 回传工作者：状态回调地址与 RCS 身份配置齐备时启动（独立于入站 handler）。
	workerCtx, workerCancel := context.WithCancel(context.Background())
	defer workerCancel()
	if cfg.StatusCallbackURL != "" && cfg.CallbackClientID != "" {
		worker := api.NewOutboxWorker(rcsv1.NewCallbackOutboxClient(coreConn), api.CallbackConfig{
			SiteID:             cfg.SiteID,
			StatusURL:          cfg.StatusCallbackURL,
			ResourceURL:        cfg.ResourceCallbackURL,
			ClientID:           cfg.CallbackClientID,
			EnableResourceCtrl: cfg.EnableResourceCtrl,
		}, logger)
		go worker.Run(workerCtx)
		logger.Info("outbox worker started", "statusURL", cfg.StatusCallbackURL)
	}

	server := &http.Server{
		Handler:           root,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	listener, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		logger.Error("listen", "addr", cfg.HTTPAddr, "error", err)
		os.Exit(1)
	}
	logger.Info("rcs-api listening", "address", listener.Addr().String())

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(listener)
	}()

	select {
	case err := <-serveDone:
		logger.Error("serve", "error", err)
		os.Exit(1)
	case <-ctx.Done():
	}
	logger.Info("rcs-api stopping")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
	logger.Info("rcs-api stopped")
}
