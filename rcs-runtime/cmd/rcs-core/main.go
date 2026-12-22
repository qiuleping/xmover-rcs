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
	// D23 在途控制与“落货后改派”站点开关：缺省 off（既有等待态语义，零行为差异）。
	controlMode, err := core.ParseControlMode(os.Getenv("RCS_D23_CONTROL_MODE"))
	if err != nil {
		logger.Error("control mode configuration", "error", err)
		os.Exit(1)
	}
	st.SetControlMode(controlMode)
	// N04 接管冻结门禁：冻结窗口（默认 600 s，60–3600 s）与强制恢复站点开关
	// （默认 on，本批只保留判定入口）。非法取值启动即失败。
	freezeTimeout, err := core.ParseFreezeTimeout(os.Getenv("RCS_N04_TAKEOVER_FREEZE_TIMEOUT"))
	if err != nil {
		logger.Error("takeover freeze timeout configuration", "error", err)
		os.Exit(1)
	}
	st.SetFreezeTimeout(freezeTimeout)
	forcedRecovery, err := core.ParseForcedRecovery(os.Getenv("RCS_N04_FORCED_RECOVERY"))
	if err != nil {
		logger.Error("forced recovery configuration", "error", err)
		os.Exit(1)
	}
	st.SetForcedRecoveryEnabled(forcedRecovery)
	logger.Info("takeover freeze gate", "freezeTimeout", freezeTimeout.String(),
		"forcedRecovery", forcedRecovery)
	if on := strings.TrimSpace(os.Getenv("RCS_D23_REASSIGN_WITH_CARGO")); on != "" {
		allow, perr := strconv.ParseBool(on)
		if perr != nil {
			logger.Error("reassign-with-cargo configuration", "value", on, "error", perr)
			os.Exit(1)
		}
		st.SetAllowReassignWithCargo(allow)
	}
	logger.Info("task control mode", "mode", string(controlMode),
		"reassignWithCargo", st.AllowReassignWithCargo())

	// D14 设施容量互斥灰度：本版只支持 off/observe（enforce 需要边级共享资源
	// 绑定，解析即拒绝，避免运维误判强制互斥已生效）；缺省 observe。
	capacityMutexMode, err := core.ParseCapacityMutexMode(os.Getenv("RCS_CAPACITY_MUTEX_MODE"))
	if err != nil {
		logger.Error("capacity mutex configuration", "error", err)
		os.Exit(1)
	}
	st.ConfigureCapacityMutex(capacityMutexMode)
	logger.Info("capacity mutex mode", "siteId", siteID, "mode", string(capacityMutexMode))

	// V1.2 等待图货物持有维度开关（RCS_WAITGRAPH_CARGO_MODE=off|observe|enforce，
	// 默认 off 走 V1.1 原 SQL/原分支）。非法取值启动即失败，避免拼写错误静默降级。
	waitGraphMode, err := core.ParseWaitGraphCargoMode(os.Getenv("RCS_WAITGRAPH_CARGO_MODE"))
	if err != nil {
		logger.Error("wait graph cargo mode", "error", err)
		os.Exit(1)
	}
	st.ConfigureWaitGraphCargo(waitGraphMode)
	logger.Info("wait graph cargo mode", "siteId", siteID, "mode", string(waitGraphMode))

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
	// D18 双机接管：RCS_HA_ENABLED 或显式配置 RCS_HA_GATE_DIR 时启用严格门禁。
	guard := buildHAGuard(st, siteID, logger)
	svc := core.NewServiceWithHA(st, siteID, logger, guard)
	var bootstrap core.BootstrapResult
	if guard != nil {
		haCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		bootstrap, err = guard.Bootstrap(haCtx, os.Getenv("RCS_HA_PROMOTION_ID"))
		cancel()
		if err != nil {
			// 接管未完成不阻断进程：核心保持待命/停写，由接管流程修正门禁或租约。
			logger.Warn("ha bootstrap incomplete", "mode", bootstrap.Mode,
				"epoch", bootstrap.Epoch, "reason", err.Error())
		} else {
			logger.Info("ha bootstrap", "mode", bootstrap.Mode, "epoch", bootstrap.Epoch,
				"allocated", bootstrap.AllocatedEpoch, "dispatchGate", bootstrap.DispatchGate)
		}
		// 生产租约按周期续约；丢失租约后自动退出生产状态。
		go guard.RunLeaseRenewal(context.Background())
	}
	rcsv1.RegisterTaskControlServer(grpcServer, svc)
	rcsv1.RegisterCallbackOutboxServer(grpcServer, svc)
	rcsv1.RegisterReleaseActivationServer(grpcServer, svc)
	rcsv1.RegisterDeviceEventsServer(grpcServer, svc)
	rcsv1.RegisterOpsStatusServer(grpcServer, svc)
	rcsv1.RegisterPolicyAdminServer(grpcServer, svc)
	// 22 契约：控制台处置服务（Q9 重投、Q11 证据与导出、Q12 派发复核）。
	rcsv1.RegisterConsoleOpsServer(grpcServer, svc)
	logger.Info("rcs-core listening", "address", listener.Addr().String())
	// e2e 以 RCS_PRINT_ADDRS=1 读回内核实际分配的入站端口（RCS_GRPC_ADDR=127.0.0.1:0）。
	platform.PrintListenAddr("core-grpc", listener.Addr().String())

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

	// 控制台异步工作者：证据导出与派发门禁复核（只读既有证据，不写业务列）。
	consoleWorker := core.NewConsoleWorker(st, siteID, logger)
	consoleCtx, consoleCancel := context.WithCancel(context.Background())
	consoleDone := make(chan struct{})
	go func() {
		defer close(consoleDone)
		consoleWorker.Run(consoleCtx)
	}()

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
	consoleCancel()
	<-consoleDone
	workerCancel()
	if workerStarted {
		select {
		case <-workerDone:
		case <-time.After(5 * time.Second):
			logger.Warn("core worker stop timeout")
		}
	}
	// 优雅停机主动释放生产租约，缩短备机接管等待；释放失败不影响退出。
	if guard != nil && bootstrap.LeaseToken != "" {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := st.ReleaseProductionLease(releaseCtx, siteID, bootstrap.LeaseToken,
			"核心优雅停机释放租约"); err != nil {
			logger.Warn("release production lease failed", "error", err)
		}
		cancel()
	}
	grpcServer.GracefulStop()
	logger.Info("rcs-core stopped")
}

// buildHAGuard 按环境变量装配 D18 门禁运行时（20 §11.2）：
// RCS_HA_MODE=active/standby、RCS_HA_GATE_DIR、RCS_LEASE_HEARTBEAT_MS、
// RCS_LEASE_TTL_MS、RCS_HA_NODE_ID、RCS_HA_BOOT_ID、RCS_HA_EPOCH_ALLOCATOR、
// RCS_EPOCH_MODE/RCS_EPOCH_ENFORCE_SITES。未显式启用时返回 nil（单机开发兼容）。
func buildHAGuard(st *core.Store, siteID string, logger *slog.Logger) *core.HAGuard {
	gateDir := strings.TrimSpace(os.Getenv("RCS_HA_GATE_DIR"))
	enabled := strings.TrimSpace(os.Getenv("RCS_HA_ENABLED"))
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("RCS_HA_MODE")))
	on := gateDir != "" || (mode != "" && mode != "off") || strings.TrimSpace(os.Getenv("RCS_INGRESS_APPROVED")) != ""
	switch strings.ToLower(enabled) {
	case "", "auto":
		// 保持上面的推断：未配置任何 HA 变量时单机运行。
	case "1", "true", "yes", "on":
		on = true
	default:
		on = false
	}
	if !on {
		logger.Info("ha gate disabled: standalone mode")
		return nil
	}
	if mode != "standby" {
		mode = "active"
	}
	if gateDir == "" {
		gateDir = "/run/rcs-ha"
	}
	// 代次强制策略缺省（数据库站点策略优先）。
	epochMode := strings.TrimSpace(os.Getenv("RCS_EPOCH_MODE"))
	if epochMode == "" {
		epochMode = core.EpochEnforcementObserve
	}
	var enforceSites []string
	for _, v := range strings.Split(os.Getenv("RCS_EPOCH_ENFORCE_SITES"), ",") {
		if v = strings.TrimSpace(v); v != "" {
			enforceSites = append(enforceSites, v)
		}
	}
	st.ConfigureEpochPolicy(epochMode, enforceSites)

	ttl := core.DefaultLeaseTTL
	if v := strings.TrimSpace(os.Getenv("RCS_LEASE_TTL_MS")); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			ttl = time.Duration(ms) * time.Millisecond
		} else {
			logger.Warn("invalid RCS_LEASE_TTL_MS", "value", v)
		}
	}
	heartbeat := core.DefaultLeaseHeartbeat
	if v := strings.TrimSpace(os.Getenv("RCS_LEASE_HEARTBEAT_MS")); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			heartbeat = time.Duration(ms) * time.Millisecond
		} else {
			logger.Warn("invalid RCS_LEASE_HEARTBEAT_MS", "value", v)
		}
	}
	allocator := strings.ToLower(strings.TrimSpace(os.Getenv("RCS_HA_EPOCH_ALLOCATOR")))
	if allocator != core.EpochAllocatorCore {
		allocator = core.EpochAllocatorScript
	}
	autoActivate := false
	if v := strings.TrimSpace(os.Getenv("RCS_HA_AUTO_ACTIVATE")); v != "" {
		autoActivate = v == "1" || strings.EqualFold(v, "true")
	}
	nodeID := strings.TrimSpace(os.Getenv("RCS_HA_NODE_ID"))
	if nodeID == "" {
		nodeID, _ = os.Hostname()
	}
	return core.NewHAGuard(st, core.HAConfig{
		Enabled: true, Mode: mode, SiteID: siteID, GateDir: gateDir,
		BootID: os.Getenv("RCS_HA_BOOT_ID"), NodeID: nodeID,
		LeaseTTL: ttl, Heartbeat: heartbeat, Allocator: allocator,
		AutoActivate: autoActivate,
	}, logger)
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
	// Q1 站点开关：orderContractMode=observe|enforce（缺省 observe）。
	mode, err := core.ParseOrderContractMode(os.Getenv("RCS_ORDER_CONTRACT_MODE"))
	if err != nil {
		return core.WorkerConfig{}, err
	}
	cfg.OrderContractMode = mode
	return cfg, nil
}
