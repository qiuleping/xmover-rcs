// rcs-schedbench 是调度容量与争用基准入口。
//
// 在内存夹具中按固定种子驱动 core/policy 的四类策略，覆盖 10/20/50/100 车与
// 热点区域、跨层电梯、充电桩配额三类争用；输出 JSON 证据与 Markdown 表格。
// 不连接 PostgreSQL/MQTT，因此结论限定在内存调度层。
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"rcs.local/runtime/internal/schedbench"
)

func main() {
	var (
		scenarios   = flag.String("scenarios", "hotspot,elevator,charger", "场景列表，逗号分隔")
		vehicles    = flag.String("vehicles", "10,20,50,100", "在线车数档位，逗号分隔")
		policies    = flag.String("policies", "baseline,assignment-main,route-main,traffic-main,charging-main,all-main", "策略组合列表")
		seed        = flag.Int64("seed", 20261218, "固定随机种子")
		warmup      = flag.Duration("warmup", time.Minute, "预热时长")
		duration    = flag.Duration("duration", 10*time.Minute, "测量时长")
		tick        = flag.Duration("tick", 500*time.Millisecond, "虚拟时钟步长")
		arrival     = flag.Float64("arrival", 0, "每车每分钟任务到达率（0=场景默认）")
		waitTimeout = flag.Duration("wait-timeout", 5*time.Minute, "等待超时阈值")
		maxWait     = flag.Duration("max-wait", 10*time.Minute, "强制失败阈值")
		service     = flag.Duration("service", 12*time.Second, "到站装卸服务时间")
		charge      = flag.Duration("charge", 5*time.Minute, "单次充电占用时长")
		candidates  = flag.Int("candidates", 8, "每任务候选车辆上限 K")
		quotaCap    = flag.Int("quota-capacity", 1, "charger 场景共享供电配额 quota-1 的容量（正整数）")
		pick        = flag.String("candidate-pick", "cost", "候选截断规则：cost=按代价（与核心一致），id=按车辆 ID（仅历史对照）")
		out         = flag.String("out", "../rcs-architecture/testdata/sched-capacity/sched-capacity-20261218.json", "JSON 结果路径")
		markdown    = flag.String("markdown", "../rcs-architecture/testdata/sched-capacity/sched-capacity-20261218.md", "Markdown 结果路径")
		tag         = flag.String("tag", "integration/rcs2.0-20261217", "结果标注")
	)
	flag.Parse()

	scenarioList := splitList(*scenarios)
	tierList, err := parseInts(*vehicles)
	if err != nil {
		fatal("车数档位非法: %v", err)
	}
	policyList := splitList(*policies)
	if len(scenarioList) == 0 || len(tierList) == 0 || len(policyList) == 0 {
		fatal("场景、车数档位与策略组合不能为空")
	}
	if *quotaCap <= 0 {
		fatal("供电配额容量非法: %d（必须为正整数）", *quotaCap)
	}
	fmt.Printf("charger 夹具共享供电配额 quota-1 容量=%d\n", *quotaCap)

	report := schedbench.Report{
		GeneratedFor: *tag,
		Note: fmt.Sprintf("固定种子 %d；虚拟时钟 %s / 预热 %s；仅内存调度层（无 PostgreSQL/MQTT）；"+
			"策略预算 200ms；候选 K=%d，截断规则=%s。", *seed, *duration, *warmup, *candidates, *pick),
	}
	for _, scenario := range scenarioList {
		for _, n := range tierList {
			for _, name := range policyList {
				set, perr := schedbench.NamedPolicySet(name)
				if perr != nil {
					fatal("%v", perr)
				}
				cfg := schedbench.Config{
					Scenario: scenario, Vehicles: n, Seed: *seed,
					Warmup: *warmup, Duration: *duration, Tick: *tick,
					ArrivalPerVehiclePerMin: *arrival,
					WaitTimeout:             *waitTimeout, MaxWait: *maxWait,
					ServiceTime: *service, ChargeDuration: *charge,
					MaxCandidates: *candidates, CandidatePick: *pick,
					QuotaCapacity: *quotaCap,
					Policy:        set,
				}
				start := time.Now()
				res, rerr := schedbench.Run(cfg)
				if rerr != nil {
					fatal("运行基准失败（%s/%d/%s）: %v", scenario, n, name, rerr)
				}
				res.ElapsedSeconds = time.Since(start).Seconds()
				report.Results = append(report.Results, res)
				fmt.Printf("%s %3d车 %-16s 吞吐=%6.2f/min P95=%6.1fs 超时=%4d 死锁=%d/%d 失败=%4d 利用率=%5.1f%%\n",
					scenario, n, name, res.ThroughputPerMin, res.P95Seconds,
					res.WaitTimeouts, res.DeadlockDetected, res.DeadlockResolved,
					res.Failures, res.Utilization*100)
			}
		}
	}
	if err := writeOutput(*out, report, false); err != nil {
		fatal("写 JSON 失败: %v", err)
	}
	if *markdown != "" {
		if err := writeOutput(*markdown, report, true); err != nil {
			fatal("写 Markdown 失败: %v", err)
		}
	}
	fmt.Printf("结果已写入 %s", *out)
	if *markdown != "" {
		fmt.Printf(" 与 %s", *markdown)
	}
	fmt.Println()
}

// writeOutput 写入 JSON 或 Markdown 结果；自动创建父目录。
func writeOutput(path string, report schedbench.Report, asMarkdown bool) error {
	if path == "" {
		return nil
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if asMarkdown {
		return os.WriteFile(path, []byte(schedbench.RenderMarkdown(report)), 0o644)
	}
	return schedbench.WriteJSON(path, report)
}

// splitList 拆分并去空白。
func splitList(s string) []string {
	var out []string
	for _, item := range strings.Split(s, ",") {
		if v := strings.TrimSpace(item); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// parseInts 解析正整数列表。
func parseInts(s string) ([]int, error) {
	var out []int
	for _, item := range splitList(s) {
		n, err := strconv.Atoi(item)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("%q 不是正整数", item)
		}
		out = append(out, n)
	}
	return out, nil
}

// fatal 输出错误并退出。
func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
