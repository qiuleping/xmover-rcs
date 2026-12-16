// rcs-periph 服务入口（D12，D17 mTLS 与脱敏日志）：连接外设模拟驱动，
// 提供 PeripheralAdapter gRPC 服务（设施动作下发、能力/状态查询、遥测上报与
// 诊断查询）。会话登记与控制事件上报核心侧在 D13 接通；迁移由 cmd/migrate 执行。
package main

import (
	"net"
	"os"
	"os/signal"
	"syscall"

	"google.golang.org/grpc"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/periph"
	"rcs.local/runtime/internal/platform"
)

func main() {
	logger := platform.NewLogger("rcs-periph")
	cfg, err := periph.LoadConfig(os.Getenv)
	if err != nil {
		logger.Error("configuration", "error", err)
		os.Exit(1)
	}
	logger = logger.With("siteId", cfg.SiteID, "devices", len(cfg.Devices))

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
	grpcServer := grpc.NewServer(serverOpts...)
	rcsv1.RegisterPeripheralAdapterServer(grpcServer, periph.NewService(cfg))
	logger.Info("rcs-periph listening", "address", listener.Addr().String())

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		if err := grpcServer.Serve(listener); err != nil {
			logger.Error("serve", "error", err)
			os.Exit(1)
		}
	}()
	<-stop
	logger.Info("rcs-periph stopping")
	grpcServer.GracefulStop()
	logger.Info("rcs-periph stopped")
}
