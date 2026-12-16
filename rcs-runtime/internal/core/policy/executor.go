package policy

// 有界执行（13 §4.1、05 §2）：预算截止、ctx 协作取消、panic 恢复、晚到结果丢弃、
// 持续超限暂停接收该实现的新计算并按发布配置转基线。工作者实际返回后才回收配额。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"rcs.local/runtime/internal/core/policy/contract"
)

// 连续失败上限与暂停窗口（超过上限暂停接收该实现，转基线）。
const (
	maxConsecutiveFailures = 3
	suspensionWindow       = 10 * time.Second
)

// Outcome 是策略调用结果分类。
type Outcome int

// 策略调用结果分类。
const (
	OutcomeOK        Outcome = iota
	OutcomeTimeout           // 超时或调用方取消（结果丢弃）
	OutcomePanic             // 调用内 panic（调用边界恢复）
	OutcomeError             // 策略返回错误
	OutcomeSuspended         // 实现被暂停接收（转基线）
)

// panicError 标记策略调用内 panic（与业务错误区分，13 §4.1）。
type panicError struct{ msg string }

func (e panicError) Error() string { return "策略异常: " + e.msg }

// Executor 执行策略调用：预算截止、panic 恢复、晚到丢弃与持续超限暂停。
type Executor struct {
	mu        sync.Mutex
	failures  map[string]int
	suspended map[string]time.Time
}

// NewExecutor 构造策略执行器。
func NewExecutor() *Executor {
	return &Executor{
		failures:  make(map[string]int),
		suspended: make(map[string]time.Time),
	}
}

// runBounded 在预算内执行一次策略调用并分类结果；key 为实现键（kind|policyId|版本）。
// 调用方根据结果分类决定是否转基线：Timeout/Panic/Error/Suspended 时主策略结果无效。
// Go 泛型函数（非方法）承载任意策略结果类型。
func runBounded[T any](e *Executor, ctx context.Context, key string, budget time.Duration,
	fn func(context.Context) (T, error)) (T, Outcome, error) {
	var zero T
	if e.isSuspended(key) {
		return zero, OutcomeSuspended, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	type result struct {
		val T
		err error
	}
	ch := make(chan result, 1) // 缓冲一位：调用方超时离开后工作者交付不阻塞
	go func() {
		// 调用边界捕获 panic（记录策略及版本返回计算失败）。
		defer func() {
			if r := recover(); r != nil {
				ch <- result{err: panicError{msg: fmt.Sprintf("%v", r)}}
			}
		}()
		val, err := fn(callCtx)
		ch <- result{val: val, err: err}
	}()
	select {
	case res := <-ch:
		var pe panicError
		switch {
		case errors.As(res.err, &pe):
			e.recordFailure(key)
			return zero, OutcomePanic, pe
		case res.err != nil:
			e.recordFailure(key)
			return zero, OutcomeError, res.err
		}
		e.recordSuccess(key)
		return res.val, OutcomeOK, nil
	case <-ctx.Done():
		e.recordFailure(key)
		return zero, OutcomeTimeout, ctx.Err()
	case <-callCtx.Done():
		e.recordFailure(key)
		return zero, OutcomeTimeout, callCtx.Err()
	}
}

// isSuspended 判断实现当前是否被暂停接收。
func (e *Executor) isSuspended(key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	until, ok := e.suspended[key]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(e.suspended, key)
		e.failures[key] = 0
		return false
	}
	return true
}

// recordSuccess 复位连续失败计数。
func (e *Executor) recordSuccess(key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failures[key] = 0
}

// recordFailure 记录失败并检查连续超限：达到上限暂停该实现新计算（转基线）。
func (e *Executor) recordFailure(key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failures[key]++
	if e.failures[key] >= maxConsecutiveFailures {
		e.suspended[key] = time.Now().Add(suspensionWindow)
		e.failures[key] = 0
	}
}

// ---------- 四类策略的有界执行入口（主策略失败/超时/非法 → 基线接替） ----------

// Assignment 执行一次分配策略调用并分类结果。
func (e *Executor) Assignment(ctx context.Context, key string, budget time.Duration,
	fn func(context.Context) (contract.AssignmentResult, error)) (contract.AssignmentResult, Outcome, error) {
	return runBounded(e, ctx, key, budget, fn)
}

// Route 执行一次路径策略调用并分类结果。
func (e *Executor) Route(ctx context.Context, key string, budget time.Duration,
	fn func(context.Context) (contract.RouteResult, error)) (contract.RouteResult, Outcome, error) {
	return runBounded(e, ctx, key, budget, fn)
}

// Traffic 执行一次交通策略调用并分类结果。
func (e *Executor) Traffic(ctx context.Context, key string, budget time.Duration,
	fn func(context.Context) (contract.TrafficResult, error)) (contract.TrafficResult, Outcome, error) {
	return runBounded(e, ctx, key, budget, fn)
}

// Charging 执行一次充电策略调用并分类结果。
func (e *Executor) Charging(ctx context.Context, key string, budget time.Duration,
	fn func(context.Context) (contract.ChargingResult, error)) (contract.ChargingResult, Outcome, error) {
	return runBounded(e, ctx, key, budget, fn)
}

// FallbackNeeded 判断结果分类是否需要转基线（13 §4.2 主策略错误/超时/非法）。
func FallbackNeeded(o Outcome) bool {
	return o != OutcomeOK
}
