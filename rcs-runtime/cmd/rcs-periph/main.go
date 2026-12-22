// rcs-periph 服务入口（D12，D17 mTLS 与脱敏日志）：连接外设模拟驱动，
// 提供 PeripheralAdapter gRPC 服务（设施动作下发、能力/状态查询、遥测上报与
// 诊断查询）。会话登记与控制事件上报核心侧在 D13 接通；迁移由 cmd/migrate 执行。
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc"

	"rcs.local/runtime/internal/devicecore"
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
	listener, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Error("listen", "addr", cfg.GRPCAddr, "error", err)
		os.Exit(1)
	}
	ctx, stopSignal := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignal()
	svc, err := periph.NewService(cfg)
	if err != nil {
		// 任一设施驱动无法按 profile 构造即拒绝启动（不回落模拟驱动）。
		logger.Error("device drivers", "error", err)
		os.Exit(1)
	}
	defer func() { _ = svc.Close() }()
	grpcServer := grpc.NewServer(serverOpts...)
	rcsv1.RegisterPeripheralAdapterServer(grpcServer, svc)
	logger.Info("rcs-periph listening", "address", listener.Addr().String())
	// e2e 以 RCS_PRINT_ADDRS=1 读回内核实际分配的入站端口（RCS_PERIPH_GRPC_ADDR=127.0.0.1:0）。
	platform.PrintListenAddr("periph-grpc", listener.Addr().String())

	// 核心设备闭环（Q01）：配置 RCS_CORE_ADDR 时登记设备会话并上报状态/证据，
	// 并把核心权威会话代次同步给适配器发送与查询校验。
	if coreAddr := strings.TrimSpace(os.Getenv("RCS_CORE_ADDR")); coreAddr != "" {
		coreConn, err := grpc.NewClient(coreAddr, clientTLS)
		if err != nil {
			logger.Error("connect core", "error", err)
			os.Exit(1)
		}
		defer coreConn.Close()
		client := rcsv1.NewDeviceEventsClient(coreConn)
		base := fmt.Sprintf("rcs-periph-%s-%d", cfg.SiteID, os.Getpid())
		reporters := make(map[string]*devicecore.Reporter, len(cfg.Devices))
		for _, d := range cfg.Devices {
			reporters[d.ID] = devicecore.NewReporter(client, cfg.SiteID, d.ID, base, periph.ProfileOf(&d))
			// D18：配置 HA 门禁目录时，会话与证据上报携带 dispatch 门禁声明的站点代次。
			reporters[d.ID].SetGateEpochSource(os.Getenv("RCS_HA_GATE_DIR"))
		}
		go runDeviceReporter(ctx, svc, reporters, cfg.SiteID, logger)
		logger.Info("core device reporter started", "coreAddr", coreAddr, "devices", len(reporters))
	}

	go func() {
		if err := grpcServer.Serve(listener); err != nil {
			logger.Error("serve", "error", err)
			os.Exit(1)
		}
	}()
	<-ctx.Done()
	logger.Info("rcs-periph stopping")
	grpcServer.GracefulStop()
	logger.Info("rcs-periph stopped")
}

// runDeviceReporter 周期向核心上报设施快照与终态执行证据，并同步核心会话代次。
func runDeviceReporter(ctx context.Context, svc *periph.Service,
	reporters map[string]*devicecore.Reporter, siteID string, logger *slog.Logger) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for deviceID, reporter := range reporters {
			if reporter.Generation() == 0 {
				gen, err := reporter.EnsureSession(ctx)
				if err != nil {
					logger.Debug("device session register retry", "deviceId", deviceID, "error", err)
					continue
				}
				svc.SetSessionGeneration(deviceID, gen)
			}
			snap, err := svc.GetDeviceState(ctx, &rcsv1.DeviceRequest{
				Context:  &rcsv1.RequestContext{SiteId: siteID, RequestId: "report-state"},
				DeviceId: deviceID,
			})
			if err == nil {
				if rerr := reporter.ReportSnapshot(ctx, snap); rerr != nil {
					logger.Debug("report device state retry", "deviceId", deviceID, "error", rerr)
				}
			}
		}
		for deviceID, evidences := range svc.TerminalExecutions() {
			reporter := reporters[deviceID]
			if reporter == nil {
				continue
			}
			for _, ev := range evidences {
				if err := reporter.ReportExecution(ctx, ev); err != nil {
					logger.Debug("report execution retry", "deviceId", deviceID,
						"commandId", ev.GetCommandId(), "error", err)
				}
			}
		}
	}
}
