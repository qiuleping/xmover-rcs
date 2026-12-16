// rcs-vda5050 服务入口（D11）：连接 MQTT broker（VDA 5050 2.1.0/3.0.1），
// 提供 RobotAdapter gRPC 服务（订单下发、即时动作、地图准备、执行查询与
// 状态/能力归一化）。会话登记与核心对账在 D13 接通；迁移由 cmd/migrate 执行。
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"google.golang.org/grpc"

	rcsv1 "rcs.local/runtime/internal/gen/rcsv1"
	"rcs.local/runtime/internal/vda5050"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("service", "rcs-vda5050")
	cfg, err := vda5050.LoadConfig(os.Getenv)
	if err != nil {
		logger.Error("configuration", "error", err)
		os.Exit(1)
	}
	logger = logger.With("siteId", cfg.SiteID, "broker", cfg.MQTTAddr)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	listener, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Error("listen", "addr", cfg.GRPCAddr, "error", err)
		os.Exit(1)
	}
	grpcServer := grpc.NewServer()
	svc := vda5050.NewService(cfg, logger)
	rcsv1.RegisterRobotAdapterServer(grpcServer, svc)

	// MQTT 连接失败时进程报错退出；连接建立后由 Start 保持订阅。
	if err := svc.Start(ctx, cfg.MQTTAddr); err != nil {
		fmt.Fprintf(os.Stderr, "连接 MQTT 失败: %v\n", err)
		os.Exit(1)
	}
	defer svc.Stop()

	go func() {
		if err := grpcServer.Serve(listener); err != nil {
			logger.Error("serve", "error", err)
			os.Exit(1)
		}
	}()
	logger.Info("rcs-vda5050 listening", "address", listener.Addr().String())

	<-ctx.Done()
	logger.Info("rcs-vda5050 stopping")
	grpcServer.GracefulStop()
	logger.Info("rcs-vda5050 stopped")
}
