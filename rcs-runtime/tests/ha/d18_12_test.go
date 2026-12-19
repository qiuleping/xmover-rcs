package hatest

// D18-12（A15）关键事务提交后、响应前杀进程：任务与回执恰好一次。
// 该用例依赖「提交后、响应前」的进程级注入点，后端正在 tests/integration/ha_test.go
// 的加固分支补该窗口；按任务约定先标注为待加固后启用，不纳入本次通过口径。
//
// 启用后应覆盖的判定证据（设计 §8.4、§14.5）：
//  1. 注入：WMS 受理/回执事务提交后、gRPC 响应返回前杀掉核心进程；
//  2. 重启后按原业务键（externalTaskId / ReqId）查询，任务行与回执各只有一条；
//  3. 调用方按原键重试得到 REPLAYED/DELIVERED，不产生第二次业务效果；
//  4. 站点代次不因进程重启推进（与 D18-06 的普通重启语义一致）。

import "testing"

// TestD18_12CommitResponseLost 占位用例：待提交事务代次窗口加固后启用。
func TestD18_12CommitResponseLost(t *testing.T) {
	t.Skip("D18-12 提交事务代次窗口待加固后启用：需要提交后、响应前的进程级杀进程注入点")
}
