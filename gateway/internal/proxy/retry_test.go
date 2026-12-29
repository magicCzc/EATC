package proxy

// 本文件验证重试与退避策略的行为。
//
// 覆盖的关键场景：
//  1. 策略开关与次数边界；
//  2. 指数退避的递增与封顶；
//  3. 抖动的区间约束（不能为负、不能超出上界）；
//  4. 总预算封顶；
//  5. 客户端断开时立即中止等待；
//  6. 不该重试的情形（跳过、已透传、4xx、501）。

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
)

// newTestRetryPolicy 构造测试用重试策略。
//
// 参数说明：
//   - enabled: [bool] 总开关
//   - maxAttempts: [int] 最大尝试次数
//
// 返回说明：
//   - [*retryPolicy] 策略实例
func newTestRetryPolicy(enabled bool, maxAttempts int) *retryPolicy {
	return newRetryPolicy(config.RetryConfig{
		Enabled:         enabled,
		MaxAttempts:     maxAttempts,
		InitialBackoff:  10 * time.Millisecond,
		MaxBackoff:      100 * time.Millisecond,
		Multiplier:      2,
		JitterRatio:     0,
		TotalBudget:     0,
		RetryableStatus: []int{502, 503, 504},
	})
}

// TestRetryPolicyDisabledNeverRetries 验证关闭时永不重试。
func TestRetryPolicyDisabledNeverRetries(t *testing.T) {
	p := newTestRetryPolicy(false, 5)
	outcome := attemptOutcome{
		status: http.StatusServiceUnavailable,
		failed: true,
	}
	if p.canRetry(outcome, 0) {
		t.Errorf("策略关闭时不应重试")
	}
}

// TestRetryPolicyRespectsMaxAttempts 验证重试次数上限。
func TestRetryPolicyRespectsMaxAttempts(t *testing.T) {
	p := newTestRetryPolicy(true, 3)
	outcome := attemptOutcome{
		status: http.StatusServiceUnavailable,
		failed: true,
	}

	// max_attempts=3 意味着「首次 + 2 次重试」。
	// attemptIdx=0、1 可重试，2 达到上限。
	if !p.canRetry(outcome, 0) {
		t.Errorf("第 1 次失败后应允许重试")
	}
	if !p.canRetry(outcome, 1) {
		t.Errorf("第 2 次失败后应允许重试")
	}
	if p.canRetry(outcome, 2) {
		t.Errorf("达到尝试次数上限后不应再重试")
	}
}

// TestRetryPolicySkipsNonRetryableStatus 验证只重试瞬时故障状态码。
func TestRetryPolicySkipsNonRetryableStatus(t *testing.T) {
	p := newTestRetryPolicy(true, 3)

	// 4xx 是调用方的问题，重试无用。
	if p.canRetry(attemptOutcome{status: 400, failed: true}, 0) {
		t.Errorf("4xx 不应重试")
	}
	// 501 是上游不支持该能力，重试无用。
	if p.canRetry(attemptOutcome{status: 501, failed: true}, 0) {
		t.Errorf("501 不应重试")
	}
	// 502 是典型的瞬时故障，应重试。
	if !p.canRetry(attemptOutcome{status: 502, failed: true}, 0) {
		t.Errorf("502 应重试")
	}
}

// TestRetryPolicySkipsSkippedOutcome 验证跳过的尝试不重试。
//
// 说明：
//
//	熔断跳过或并发已满时上游压根没被访问过，
//	重试它毫无意义——这种情况应该直接降级到下一个候选。
func TestRetryPolicySkipsSkippedOutcome(t *testing.T) {
	p := newTestRetryPolicy(true, 3)
	outcome := attemptOutcome{
		status:  http.StatusServiceUnavailable,
		failed:  true,
		skipped: true,
	}
	if p.canRetry(outcome, 0) {
		t.Errorf("跳过的尝试不应重试")
	}
}

// TestRetryPolicySkipsPassedThrough 验证已透传的响应不重试。
//
// 说明：
//
//	内容已经发给客户端了，再发一次会造成内容交织。
func TestRetryPolicySkipsPassedThrough(t *testing.T) {
	p := newTestRetryPolicy(true, 3)
	outcome := attemptOutcome{
		status: http.StatusServiceUnavailable,
		failed: true,
		deferred: &deferredWriter{
			header: http.Header{},
			passed: true,
		},
	}
	if p.canRetry(outcome, 0) {
		t.Errorf("已透传响应的尝试不应重试")
	}
}

// TestRetryBackoffGrowsAndCaps 验证退避时长指数增长并封顶。
func TestRetryBackoffGrowsAndCaps(t *testing.T) {
	p := newRetryPolicy(config.RetryConfig{
		Enabled:         true,
		MaxAttempts:     6,
		InitialBackoff:  10 * time.Millisecond,
		MaxBackoff:      40 * time.Millisecond,
		Multiplier:      2,
		JitterRatio:     0,
		RetryableStatus: []int{503},
	})

	first := p.backoffFor(0)
	second := p.backoffFor(1)
	fourth := p.backoffFor(3)

	if first != 10*time.Millisecond {
		t.Errorf("首次退避应为 10ms，实际 %v", first)
	}
	if second != 20*time.Millisecond {
		t.Errorf("第 2 次退避应为 20ms，实际 %v", second)
	}
	if fourth != 40*time.Millisecond {
		t.Errorf("退避应封顶在 40ms，实际 %v", fourth)
	}
	// 更大次数也应封顶，不能指数溢出。
	if p.backoffFor(50) != 40*time.Millisecond {
		t.Errorf("大次数退避应封顶，实际 %v", p.backoffFor(50))
	}
}

// TestRetryBackoffJitterWithinBounds 验证抖动落在预期区间内。
//
// 说明：
//
//	抖动比例 0.5 表示实际等待落在基准值的 ±50% 区间。
//	全抖动（random(0, base)）可能算出 0，等于没退避——
//	所以下限必须大于 0。
func TestRetryBackoffJitterWithinBounds(t *testing.T) {
	p := newRetryPolicy(config.RetryConfig{
		Enabled:         true,
		MaxAttempts:     3,
		InitialBackoff:  100 * time.Millisecond,
		MaxBackoff:      1 * time.Second,
		Multiplier:      1,
		JitterRatio:     0.5,
		RetryableStatus: []int{503},
	})

	low := 50 * time.Millisecond
	high := 150 * time.Millisecond
	for i := 0; i < 200; i++ {
		d := p.backoffFor(0)
		if d < low || d > high {
			t.Fatalf("抖动退避越界：%v 不在 [%v, %v] 内", d, low, high)
		}
	}
}

// TestRetryBudgetCapsTotalWait 验证总预算封顶。
//
// 说明：
//
//	「候选数 × 重试次数 × 退避时长」是乘法关系，
//	不封顶就能把一个请求拖到几十秒。
func TestRetryBudgetCapsTotalWait(t *testing.T) {
	p := newRetryPolicy(config.RetryConfig{
		Enabled:         true,
		MaxAttempts:     5,
		InitialBackoff:  10 * time.Millisecond,
		MaxBackoff:      10 * time.Millisecond,
		Multiplier:      1,
		JitterRatio:     0,
		TotalBudget:     25 * time.Millisecond,
		RetryableStatus: []int{503},
	})
	ctx := context.Background()

	// 累计 20ms 后还剩 5ms 预算，下一次等待 10ms 超出预算，应拒绝。
	if _, ok := p.waitBeforeRetry(ctx, 0, 20*time.Millisecond); ok {
		t.Errorf("预算不足时不应继续重试")
	}
	// 累计 0ms 时预算充足。
	if _, ok := p.waitBeforeRetry(ctx, 0, 0); !ok {
		t.Errorf("预算充足时应允许重试")
	}
}

// TestRetryWaitAbortsOnClientDisconnect 验证客户端断开时立即中止等待。
//
// 说明：
//
//	客户端等不及自己走了，网关还傻等 2 秒才发下一次请求，
//	既浪费上游额度，也让网关并发被无谓占住。
func TestRetryWaitAbortsOnClientDisconnect(t *testing.T) {
	p := newRetryPolicy(config.RetryConfig{
		Enabled:         true,
		MaxAttempts:     3,
		InitialBackoff:  5 * time.Second,
		MaxBackoff:      5 * time.Second,
		Multiplier:      1,
		JitterRatio:     0,
		RetryableStatus: []int{503},
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 模拟客户端已断开

	start := time.Now()
	_, ok := p.waitBeforeRetry(ctx, 0, 0)
	elapsed := time.Since(start)

	if ok {
		t.Errorf("客户端断开后不应继续重试")
	}
	// 应立即返回，而不是等满 5 秒。
	if elapsed > time.Second {
		t.Errorf("客户端断开后应立即中止等待，实际耗时 %v", elapsed)
	}
}

// TestRetryPolicyNormalizesInvalidConfig 验证非法配置被收敛为安全值。
//
// 说明：
//
//	配置错误不该让网关起不来——
//	负数退避会得到「负数等待」，倍数小于 1 会让退避越重试越快。
func TestRetryPolicyNormalizesInvalidConfig(t *testing.T) {
	p := newRetryPolicy(config.RetryConfig{
		Enabled:         true,
		MaxAttempts:     0,
		InitialBackoff:  -time.Second,
		MaxBackoff:      -time.Second,
		Multiplier:      0.5,
		JitterRatio:     5,
		RetryableStatus: []int{503},
	})

	if p.maxAttempts < 1 {
		t.Errorf("尝试次数至少为 1，实际 %d", p.maxAttempts)
	}
	if p.initialBackoff < 0 {
		t.Errorf("退避基数不应为负，实际 %v", p.initialBackoff)
	}
	if p.maxBackoff < p.initialBackoff {
		t.Errorf("退避上限不应小于基数")
	}
	if p.multiplier < 1 {
		t.Errorf("退避倍数至少为 1，实际 %v", p.multiplier)
	}
	if p.jitterRatio < 0 || p.jitterRatio > 1 {
		t.Errorf("抖动比例应收敛到 [0,1]，实际 %v", p.jitterRatio)
	}
	// 收敛后仍能工作：退避时长非负。
	if d := p.backoffFor(0); d < 0 {
		t.Errorf("退避时长不应为负，实际 %v", d)
	}
}
