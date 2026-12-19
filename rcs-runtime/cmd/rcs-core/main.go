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
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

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
	clientTLS, err := platform.ClientTLSOption(os.Getenv)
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
	rcsv1.RegisterPolicyAdminServer(grpcServer, svc)
	logger.Info("rcs-core listening", "address", listener.Addr().String())

	// 生产调度与命令工作者：配置 rcs-lua 地址后启动；机器人/外设地址可选，
	// 未配置对应适配器时该类型动作会因许可/适配器不可用保持等待或失败。
	scheduler := core.NewScheduler(st, 4)
	workerCtx, workerCancel := context.WithCancel(context.Background())
	workerDone := make(chan struct{})
	workerStarted := false
	if luaAddr := strings.TrimSpace(os.Getenv("RCS_LUA_ADDR")); luaAddr != "" {
		cfg, err := loadWorkerConfig(siteID, logger, luaAddr, clientTLS)
		if err != nil {
			logger.Error("worker configuration", "error", err)
			os.Exit(1)
		}
		worker, err := core.NewWorker(st, scheduler, cfg)
		if err != nil {
			logger.Error("worker assembly", "error", err)
			os.Exit(1)
		}
		workerStarted = true
		go func() {
			defer close(workerDone)
			worker.Run(workerCtx)
		}()
		logger.Info("core worker started", "siteId", siteID, "luaAddr", luaAddr,
			"robotClient", cfg.Robot != nil, "periphClient", cfg.Periph != nil)
	} else {
		close(workerDone)
		logger.Warn("core worker disabled: RCS_LUA_ADDR not configured")
	}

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
	workerCancel()
	if workerStarted {
		select {
		case <-workerDone:
		case <-time.After(5 * time.Second):
			logger.Warn("core worker stop timeout")
		}
	}
	grpcServer.GracefulStop()
	logger.Info("rcs-core stopped")
}

// loadWorkerConfig 从环境变量装配工作者外部客户端与流程配置：
// RCS_LUA_ADDR（必填，决定启动工作者）、RCS_ROBOT_ADDR、RCS_PERIPH_ADDR、
// RCS_WORKFLOW_ID/RCS_WORKFLOW_REVISION/RCS_WORKFLOW_FILE、RCS_WORKER_INTERVAL_MS。
func loadWorkerConfig(siteID string, logger *slog.Logger, luaAddr string,
	clientTLS grpc.DialOption) (core.WorkerConfig, error) {
	var opts []grpc.DialOption
	if clientTLS != nil {
		opts = append(opts, clientTLS)
	}
	luaConn, err := grpc.NewClient(luaAddr, opts...)
	if err != nil {
		return core.WorkerConfig{}, fmt.Errorf("连接 rcs-lua %s 失败: %w", luaAddr, err)
	}
	cfg := core.WorkerConfig{
		SiteID: siteID, Lua: rcsv1.NewLuaRuntimeClient(luaConn), Logger: logger,
	}
	if v := strings.TrimSpace(os.Getenv("RCS_ROBOT_ADDR")); v != "" {
		conn, err := grpc.NewClient(v, opts...)
		if err != nil {
			return core.WorkerConfig{}, fmt.Errorf("连接机器人适配器 %s 失败: %w", v, err)
		}
		cfg.Robot = rcsv1.NewRobotAdapterClient(conn)
	}
	if v := strings.TrimSpace(os.Getenv("RCS_PERIPH_ADDR")); v != "" {
		conn, err := grpc.NewClient(v, opts...)
		if err != nil {
			return core.WorkerConfig{}, fmt.Errorf("连接外设适配器 %s 失败: %w", v, err)
		}
		cfg.Periph = rcsv1.NewPeripheralAdapterClient(conn)
	}
	if v := strings.TrimSpace(os.Getenv("RCS_WORKFLOW_ID")); v != "" {
		cfg.WorkflowID = v
	}
	if v := strings.TrimSpace(os.Getenv("RCS_WORKFLOW_REVISION")); v != "" {
		cfg.WorkflowRevision = v
	}
	if v := strings.TrimSpace(os.Getenv("RCS_WORKFLOW_FILE")); v != "" {
		raw, err := os.ReadFile(v)
		if err != nil {
			return core.WorkerConfig{}, fmt.Errorf("读取工作流脚本 %s 失败: %w", v, err)
		}
		cfg.WorkflowSource = raw
	}
	if v := strings.TrimSpace(os.Getenv("RCS_WORKER_INTERVAL_MS")); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil || ms <= 0 {
			return core.WorkerConfig{}, fmt.Errorf("配置 RCS_WORKER_INTERVAL_MS 非法值 %q", v)
		}
		cfg.Interval = time.Duration(ms) * time.Millisecond
	}
	return cfg, nil
}
