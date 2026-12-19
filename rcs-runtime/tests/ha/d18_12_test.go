package hatest

// D18-12（A15）关键事务提交后、响应前杀进程：任务与回执恰好一次。
//
// 阻塞说明：本用例依赖 commit.go 在提交事务内做站点代次栅栏
// （resolveEpochFenceTx/failCommitFence）以及 0020_site_epoch_scheduling_writes.sql，
// 两者目前在 origin/feat/d18-hardening（7c1bb7e）上，尚未合入 master dd86753。
// master 的 commit.go 仍只比较域 dispatch_epoch，无法复现「提交后响应前被接管」的
// 场景；前置合并后删除 t.Skip 并按下列证据启用。
//
// 启用后应覆盖的判定证据（设计 §8.4、§14.5）：
//  1. 注入：关键事务提交后、gRPC 响应返回前杀掉核心进程（或在栅栏用例中模拟
//     提交瞬间代次被新主推进）；
//  2. 重启/接管后按原业务键（externalTaskId / ReqId）查询，任务行与回执各只有一条；
//  3. 调用方按原键重试得到 REPLAYED/DELIVERED，不产生第二次业务效果；
//  4. 站点代次不因进程重启推进（与 D18-06 的普通重启语义一致）；
//  5. 旧主提交被栅栏拒绝时零业务写入，并留 STALE_EPOCH/LEASE_EXPIRED 台账。

import "testing"

// TestD18_12CommitResponseLost 占位用例：待 0020 与提交事务栅栏合入 master 后启用。
func TestD18_12CommitResponseLost(t *testing.T) {
	t.Skip("D18-12 阻塞：master dd86753 缺少 0020_site_epoch_scheduling_writes.sql 与提交事务代次栅栏（在 feat/d18-hardening 7c1bb7e），合并后启用")
}
