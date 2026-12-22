// rcs-lua 服务入口（D10，D17 mTLS 与脱敏日志）：提供 LuaRuntime gRPC 服务
// （脚本加载与下一步意图求值）。运行器仅计算意图，业务状态由 rcs-core 复核并
// 原子提交；运行器无数据库依赖，缓存重启后由核心按任务固定的 WorkflowRef 重载
// （08契约 §6）。
package main

import (
	"net"
	"os"
	"os/signal"
	"syscall"

	"google.golang.org/grpc"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/lua"
	"rcs.local/runtime/internal/platform"
)

func main() {
	logger := platform.NewLogger("rcs-lua")
	cfg, err := lua.LoadConfig(os.Getenv)
	if err != nil {
		logger.Error("configuration", "error", err)
		os.Exit(1)
	}
	logger = logger.With("siteId", cfg.SiteID, "allowedSites", cfg.AllowedSites)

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
	listener, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Error("listen", "addr", cfg.GRPCAddr, "error", err)
		os.Exit(1)
	}
	rt := lua.NewRuntime(lua.Options{
		MaxBudgetMs: cfg.MaxBudgetMs,
		MaxScript:   cfg.MaxScript,
		MaxOutput:   cfg.MaxOutput,
	})
	grpcServer := grpc.NewServer(serverOpts...)
	rcsv1.RegisterLuaRuntimeServer(grpcServer, lua.NewService(rt, cfg.AllowedSites))
	logger.Info("rcs-lua listening", "address", listener.Addr().String())
	// e2e 以 RCS_PRINT_ADDRS=1 读回内核实际分配的入站端口（RCS_GRPC_ADDR=127.0.0.1:0）。
	platform.PrintListenAddr("lua-grpc", listener.Addr().String())

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		if err := grpcServer.Serve(listener); err != nil {
			logger.Error("serve", "error", err)
			os.Exit(1)
		}
	}()
	<-stop
	logger.Info("rcs-lua stopping")
	grpcServer.GracefulStop()
	logger.Info("rcs-lua stopped")
}
