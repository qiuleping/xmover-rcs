package core

// Q08 冲突键锁表回收单测（无数据库）：CommitCoordinator 的进程内锁表在并发
// 占放后应回归空（无泄漏）。引用计数在协调器锁临界区增减，释放后无持有者且
// 无排队等待时回收条目，长期运行下冲突键锁表保持有界。

import (
	"sync"
	"testing"
	"time"
)

// TestCommitLockReclaim 并发占放后锁表回收为空。
func TestCommitLockReclaim(t *testing.T) {
	c := NewCommitCoordinator(nil, 1)
	keys := []string{"task:site-a:T-1", "veh:site-a:V-1", "res:site-a:R-1"}

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				es := c.acquireLocks(keys)
				// 短暂持锁制造排队窗口，验证回收不会删除仍被等待的锁。
				time.Sleep(50 * time.Microsecond)
				c.releaseLocks(es)
			}
		}()
	}
	wg.Wait()

	c.mu.Lock()
	defer c.mu.Unlock()
	if n := len(c.locks); n != 0 {
		t.Fatalf("锁表未回收，剩余 %d 条目（期望 0）", n)
	}
}

// TestCommitLockReclaimHotKey 同一热键高频占放后锁表回收（单键反复竞争）。
func TestCommitLockReclaimHotKey(t *testing.T) {
	c := NewCommitCoordinator(nil, 1)
	key := []string{"res:site-a:R-HOT"}

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				es := c.acquireLocks(key)
				c.releaseLocks(es)
			}
		}()
	}
	wg.Wait()

	c.mu.Lock()
	defer c.mu.Unlock()
	if n := len(c.locks); n != 0 {
		t.Fatalf("热键锁表未回收，剩余 %d 条目（期望 0）", n)
	}
}
