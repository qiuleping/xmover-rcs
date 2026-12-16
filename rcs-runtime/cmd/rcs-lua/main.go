// rcs-lua 服务入口（D10）：提供 LuaRuntime gRPC 服务（脚本加载与下一步意图求值）。
// 运行器仅计算意图，业务状态由 rcs-core 复核并原子提交；运行器无数据库依赖，
// 缓存重启后由核心按任务固定的 WorkflowRef 重载（08契约 §6）。
package main

import (
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"google.golang.org/grpc"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/lua"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("service", "rcs-lua")
	cfg, err := lua.LoadConfig(os.Getenv)
	if err != nil {
		logger.Error("configuration", "error", err)
		os.Exit(1)
	}
	logger = logger.With("siteId", cfg.SiteID, "allowedSites", cfg.AllowedSites)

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
	grpcServer := grpc.NewServer()
	rcsv1.RegisterLuaRuntimeServer(grpcServer, lua.NewService(rt, cfg.AllowedSites))
	logger.Info("rcs-lua listening", "address", listener.Addr().String())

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
