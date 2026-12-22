package platform

// 监听地址回读（e2e 动态端口）：服务以 127.0.0.1:0 让内核在 bind 瞬间分配端口时，
// 父进程（e2e 用例）无法预先知道实际端口，只能从子进程读回。RCS_PRINT_ADDRS=1
// 时把 bind 后的真实地址打到标准输出（一行一个地址），与仿真器
// RCS_SIM_PRINT_ADDRS 的打印行同构。
//
// 这样可彻底消除“先 listen 取端口再 close 交给子进程”的 TOCTOU 抢占（#38）：
// 预分配不构成端口保留，子进程真正 bind 前该端口仍可能被本机其它监听或出向连接
// 占用，晚启动的进程会 bind 失败退出，就绪等待只能干等到超时。

import (
	"fmt"
	"os"
)

// PrintListenAddr 在 RCS_PRINT_ADDRS=1 时向标准输出打印 "<name>-addr=<addr>"。
// 未开启时不做任何事，生产与其它测试不受影响；日志仍走 platform.NewLogger
// （标准错误），标准输出只承载这类给父进程读的结构化行。
func PrintListenAddr(name, addr string) {
	if os.Getenv("RCS_PRINT_ADDRS") != "1" {
		return
	}
	fmt.Printf("%s-addr=%s\n", name, addr)
}
