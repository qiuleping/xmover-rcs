// rcs-vda5050 服务入口（D11，D17 mTLS 与脱敏日志）：连接 MQTT broker
// （VDA 5050 2.1.0/3.0.1），提供 RobotAdapter gRPC 服务（订单下发、即时动作、
// 地图准备、执行查询与状态/能力归一化）。会话登记与核心对账在 D13 接通；
// 迁移由 cmd/migrate 执行。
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
	"rcs.local/runtime/internal/platform"
	"rcs.local/runtime/internal/vda5050"
)

func main() {
	logger := platform.NewLogger("rcs-vda5050")
	cfg, err := vda5050.LoadConfig(os.Getenv)
	if err != nil {
		logger.Error("configuration", "error", err)
		os.Exit(1)
	}
	logger = logger.With("siteId", cfg.SiteID, "broker", cfg.MQTTAddr)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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
	// e2e 以 RCS_PRINT_ADDRS=1 读回内核实际分配的入站端口（RCS_VDA_GRPC_ADDR=127.0.0.1:0）。
	platform.PrintListenAddr("vda5050-grpc", listener.Addr().String())

	// 核心设备闭环（Q01/R15）：配置 RCS_CORE_ADDR 时建立 DeviceEvents 客户端；
	// 同一客户端用于会话登记、状态上报与发令许可。未配置时许可客户端为空，
	// 适配器按 fail-closed 拒绝一切 MQTT 发布并记录告警（R15）。
	var coreClient rcsv1.DeviceEventsClient
	if coreAddr := strings.TrimSpace(os.Getenv("RCS_CORE_ADDR")); coreAddr != "" {
		coreConn, err := grpc.NewClient(coreAddr, clientTLS)
		if err != nil {
			logger.Error("connect core", "error", err)
			os.Exit(1)
		}
		defer coreConn.Close()
		coreClient = rcsv1.NewDeviceEventsClient(coreConn)
	}

	grpcServer := grpc.NewServer(serverOpts...)
	svc := vda5050.NewServiceWithPermit(cfg, logger, coreClient)
	rcsv1.RegisterRobotAdapterServer(grpcServer, svc)

	// MQTT 连接失败时进程报错退出；连接建立后由 Start 保持订阅。
	if err := svc.Start(ctx, cfg.MQTTAddr); err != nil {
		fmt.Fprintf(os.Stderr, "连接 MQTT 失败: %v\n", err)
		os.Exit(1)
	}
	defer svc.Stop()

	// 核心设备闭环（Q01）：登记设备会话并周期上报状态与执行证据，
	// 调度器据此获得车辆可信位姿与命令结果。
	if coreClient != nil {
		base := fmt.Sprintf("rcs-vda5050-%s-%d", cfg.SiteID, os.Getpid())
		reporters := make(map[string]*devicecore.Reporter, len(cfg.Vehicles))
		for _, v := range cfg.Vehicles {
			reporters[v.ID] = devicecore.NewReporter(coreClient, cfg.SiteID, v.ID, base, "vda5050:"+v.Protocol)
			// D18：配置 HA 门禁目录时，会话与证据上报携带 dispatch 门禁声明的站点代次。
			reporters[v.ID].SetGateEpochSource(os.Getenv("RCS_HA_GATE_DIR"))
		}
		go runDeviceReporter(ctx, svc, reporters, cfg.SiteID, logger)
		logger.Info("core device reporter started", "devices", len(reporters))
	} else {
		logger.Warn("core permit client disabled: 未配置 RCS_CORE_ADDR，发令将按 fail-closed 拒绝")
	}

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

// runDeviceReporter 周期向核心上报设备状态快照与终态执行证据：首次登记会话
// 失败时下一周期重试，核心恢复后自动补齐状态与设备回执。
func runDeviceReporter(ctx context.Context, svc *vda5050.Service,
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
				if _, err := reporter.EnsureSession(ctx); err != nil {
					logger.Debug("device session register retry", "deviceId", deviceID, "error", err)
					continue
				}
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
