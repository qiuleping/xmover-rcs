// rcs-simulator 独立仿真器入口（D07）。
//
// 提供 WMS 驱动与回调接收端、VDA 5050 2.1.0/3.0.1 MQTT 车辆以及
// 门/电梯/滚筒线/充电桩模拟；固定种子记录消息、状态与物理动作计数，
// 支持重复消息、乱序、执行后丢回执、断网、电梯卡住与桩故障等可重放场景。
// 仿真凭据与连接均指向测试环境（RCS_SIM_* 配置）。
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"rcs.local/runtime/internal/simulator"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("service", "rcs-simulator")
	cfg, err := simulator.LoadConfig(os.Getenv)
	if err != nil {
		logger.Error("configuration", "error", err)
		os.Exit(1)
	}
	logger = logger.With("siteId", cfg.SiteID)

	sim := simulator.New(cfg, logger)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := sim.Start(ctx); err != nil {
		logger.Error("start", "error", err)
		os.Exit(1)
	}

	// 供 e2e 脚本按行读取实际监听地址（RCS_SIM_PRINT_ADDRS=1）。
	if os.Getenv("RCS_SIM_PRINT_ADDRS") == "1" {
		fmt.Printf("simulator-control-addr=%s\n", sim.ControlAddr())
		fmt.Printf("simulator-callback-addr=%s\n", sim.CallbackURL())
	}

	<-ctx.Done()
	logger.Info("rcs-simulator stopping")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sim.Stop(shutdownCtx)
	logger.Info("rcs-simulator stopped")
}
