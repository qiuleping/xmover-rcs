package maps

// 并行工具（MAP-009 S3）：邻接表构建、约束边扫描与候选图预热都按 CPU 核数分片。
//
// 分片只影响耗时，不影响结果：每个分片按文档内边序号顺序处理，归位时再按分片
// 顺序合并，最终 CSR 布局与串行构建逐字节一致（TestArcBuildParallelMatchesSerial）。

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// parallelFor 以不超过 GOMAXPROCS 的并发执行 n 个任务（n<=1 时直接串行）。
// 允许嵌套调用：内外层共享 CPU 配额，由 Go 调度器均衡，适合构建期的粗粒度并行。
func parallelFor(n int, fn func(i int)) {
	if n <= 0 {
		return
	}
	if n == 1 {
		fn(0)
		return
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > n {
		workers = n
	}
	if workers <= 1 {
		for i := 0; i < n; i++ {
			fn(i)
		}
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				fn(i)
			}
		}()
	}
	wg.Wait()
}

// arcShardCount 返回边解析的分片数：边数很少时串行，避免分片开销超过收益。
func arcShardCount(edges int) int {
	if edges < 2048 {
		return 1
	}
	shards := runtime.GOMAXPROCS(0)
	if shards > edges/1024 {
		shards = edges / 1024
	}
	if shards < 1 {
		shards = 1
	}
	return shards
}
