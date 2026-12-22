// rcs-api 服务入口：加载站点配置、连接 rcs-core（及可选 rcs-map/rcs-periph），
// 组装 V2.13 入口路由、地图管理路由与运维只读路由并监听。
//
// D04 实现 WMS V2.13 五条路由的报文映射与入口契约验证。核心调用使用 gRPC；
// 生产启动需 rcs-core 可达，入口契约测试由替身核心承担（tests/contract）。
// D17：客户端 mTLS（RCS_TLS_*），日志统一脱敏，运维路由经 OpsStatus 查询。
package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc"

	"rcs.local/runtime/internal/api"
	rcscore "rcs.local/runtime/internal/core"
	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/platform"
	"rcs.local/runtime/internal/store/postgres"
)

func main() {
	logger := platform.NewLogger("rcs-api")
	cfg, err := api.LoadConfig(os.Getenv)
	if err != nil {
		logger.Error("configuration", "error", err)
		os.Exit(1)
	}
	logger = logger.With("siteId", cfg.SiteID)

	// 客户端 mTLS：RCS_TLS_* 配置错误启动报错；未配置明文兼容。
	clientTLS, err := platform.ClientTLSOption(os.Getenv)
	if err != nil {
		logger.Error("tls configuration", "error", err)
		os.Exit(1)
	}

	// 连接 rcs-core（私网 gRPC）。D04 阶段核心未部署时启动失败并报告地址。
	coreConn, err := grpc.NewClient(cfg.CoreAddr, clientTLS)
	if err != nil {
		logger.Error("connect core", "error", err)
		os.Exit(1)
	}
	defer coreConn.Close()
	core := rcsv1.NewTaskControlClient(coreConn)
	ops := rcsv1.NewOpsStatusClient(coreConn)
	// 20 提案：策略配置生产入口客户端（写/读核心 PolicyAdmin）。
	policyAdmin := rcsv1.NewPolicyAdminClient(coreConn)
	// 22 契约：控制台处置客户端（Q9–Q12，独立令牌集，不复用运维/策略令牌）。
	consoleOps := rcsv1.NewConsoleOpsClient(coreConn)

	// D23/D24：接管工单只读查询端口。配置 RCS_CONSOLE_TAKEOVER_DSN 时建立只读
	// 连接（只执行 SELECT，不迁移、不写库）；未配置时该路由返回
	// 503 CONSOLE_TAKEOVER_READ_DISABLED，既有路由与启动行为不变。
	var takeoverReader api.TakeoverReader
	if dsn := strings.TrimSpace(os.Getenv("RCS_CONSOLE_TAKEOVER_DSN")); dsn != "" {
		adapter, err := postgres.Open(context.Background(), dsn)
		if err != nil {
			logger.Error("connect console takeover read", "error", err)
			os.Exit(1)
		}
		defer adapter.Close()
		takeoverReader = rcscore.NewTakeoverReader(adapter)
		logger.Info("console takeover read enabled")
	}

	// D16/D17 管理路由：配置 rcs-map 地址时连接并挂载授权管理路由与地图编辑器界面；
	// 配置 rcs-periph 地址时挂载运维诊断路由。
	root := http.NewServeMux()
	root.Handle("/", api.NewHandler(cfg, core, logger))
	var mapClient rcsv1.MapReleaseClient
	if cfg.MapAddr != "" {
		mapConn, err := grpc.NewClient(cfg.MapAddr, clientTLS)
		if err != nil {
			logger.Error("connect map", "error", err)
			os.Exit(1)
		}
		defer mapConn.Close()
		mapClient = rcsv1.NewMapReleaseClient(mapConn)
		logger.Info("map admin routes enabled", "mapAddr", cfg.MapAddr,
			"tokens", len(cfg.AdminTokens))
	}
	var periphClient rcsv1.PeripheralAdapterClient
	if cfg.PeriphAddr != "" {
		periphConn, err := grpc.NewClient(cfg.PeriphAddr, clientTLS)
		if err != nil {
			logger.Error("connect periph", "error", err)
			os.Exit(1)
		}
		defer periphConn.Close()
		periphClient = rcsv1.NewPeripheralAdapterClient(periphConn)
		logger.Info("ops diagnostics routes enabled", "periphAddr", cfg.PeriphAddr)
	}
	admin := api.NewAdminHandlerWithConsoleAndTakeoverRead(cfg, mapClient, ops, periphClient,
		policyAdmin, consoleOps, takeoverReader, logger)
	root.Handle("/api/", admin)
	root.Handle("/ui/", admin)
	// 调度运营工作台（控制台骨架）静态外壳，页面数据由浏览器经 /api/ 只读路由读取。
	root.Handle("/console/", admin)
	logger.Info("map editor ui mode", "mode", cfg.MapUI)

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
			HAGateDir:          cfg.HAGateDir,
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
	// e2e 以 RCS_PRINT_ADDRS=1 读回内核实际分配的入站端口（RCS_HTTP_ADDR=127.0.0.1:0）。
	platform.PrintListenAddr("api-http", listener.Addr().String())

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
