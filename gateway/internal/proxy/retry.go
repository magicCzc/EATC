package proxy

// 本文件实现「重试与退避策略」，与「降级（Fallback）」是两个独立维度。
//
// 两个维度必须分清（生活化比喻）：
//
//	降级 = 换一家快递公司（换上游）
//	重试 = 再打一次同一通电话（同一上游重试）
//
// 换上游不需要等——A 家不行就立刻问 B 家，B 家是另一套资源。
// 而重试同一个上游必须等：故障上游往往需要几秒才恢复，
// 立刻再打一次大概率还是失败，只是白白消耗一次上游调用、
// 再叠加一次连接建立的开销，还可能把上游的恢复时间进一步推迟
// （故障期的密集请求会让上游的连接池与线程池持续满载）。
//
// 为什么退避必须带抖动（jitter）：
//
//	没有抖动时，上游一恢复，所有客户端会在同一毫秒集体重试——
//	这叫「惊群效应」（thundering herd）。
//	本来能恢复的上游，被这一波集中流量再次打挂，
//	然后再次熔断，再次集体等待——形成反复震荡。
//	抖动让每次重试的等待时间落在区间内随机取值，
//	把同一波请求摊平成一条平滑的曲线。
//
// 为什么退避必须响应客户端断开：
//
//	客户端等不及自己走了，网关还傻等 2 秒才发出下一次请求，
//	既浪费上游额度，也让网关的并发被无谓占住。
//
// 为什么要有总预算：
//
//	「候选数 × 重试次数 × 退避时长」是乘法关系，
//	配置不慎就能让一个请求拖住几十秒。
//	总预算给退避时长封顶，保证请求总时长可控。

import (
	"context"
	"math/rand"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
)

// retryPolicy 是重试与退避策略。
//
// 说明：
//
//	不可变策略 + 无状态计算：
//	同一份策略可以被多个请求并发使用，
//	不需要任何锁（预算由调用方各自维护）。
type retryPolicy struct {
	// enabled 为总开关。关闭时 canRetry 恒返回 false，行为与未引入本能力一致。
	enabled bool
	// maxAttempts 是单个上游的最大尝试次数（含首次）。
	//
	// 说明：1 表示「只试一次，不重试」（默认值）。
	maxAttempts int
	// initialBackoff 是第一次重试前的等待时长。
	initialBackoff time.Duration
	// maxBackoff 是单次退避的时长上限。
	maxBackoff time.Duration
	// multiplier 是退避的指数倍数。
	multiplier float64
	// jitterRatio 是抖动比例，取值范围 [0,1]。
	//
	// 说明：实际等待时长落在
	//	[backoff×(1-jitterRatio)/2, backoff×(1+jitterRatio)/2] 区间内。
	jitterRatio float64
	// totalBudget 是单次请求所有退避的总时长上限。
	//
	// 说明：预算耗尽后不再退避，直接返回失败——
	//	「重试到天荒地老」不是可用性，是拖垮下游。
	totalBudget time.Duration
	// retryableStatus 是可重试的 HTTP 状态码集合。
	//
	// 说明：只重试「瞬时故障」，不重试「确定性错误」。
	//	  - 502/503/504：网关错误 / 服务不可用 / 超时，典型的瞬时故障；
	//	  - 500：上游内部错误，重试可能奏效，也可能掩盖真实缺陷；
	//	  - 4xx：调用方的问题，换上游重试也一样错，重试纯属浪费；
	//	  - 501：上游不支持该能力，重试一万次也没用。
	retryableStatus map[int]bool
}

// newRetryPolicy 根据配置构造重试策略。
//
// 参数说明：
//   - cfg: [config.RetryConfig] 重试配置
//
// 返回说明：
//   - [*retryPolicy] 重试策略实例（配置不合法时退化为「不重试」）
//
// 异常情况：
//   - 配置值非法（负数、退避上限小于基数等）：自动收敛为安全取值，
//     不报错——配置错误不该让网关起不来。
func newRetryPolicy(cfg config.RetryConfig) *retryPolicy {
	p := &retryPolicy{
		enabled:         cfg.Enabled,
		maxAttempts:     cfg.MaxAttempts,
		initialBackoff:  cfg.InitialBackoff,
		maxBackoff:      cfg.MaxBackoff,
		multiplier:      cfg.Multiplier,
		jitterRatio:     cfg.JitterRatio,
		totalBudget:     cfg.TotalBudget,
		retryableStatus: make(map[int]bool, len(cfg.RetryableStatus)),
	}

	// 次数至少为 1：连首次尝试都不做是无意义的。
	if p.maxAttempts < 1 {
		p.maxAttempts = 1
	}
	// 退避基数不能为负，否则会得到「负数等待」。
	if p.initialBackoff < 0 {
		p.initialBackoff = 0
	}
	// 上限不能小于基数，否则第一次退避就被截断成上限值。
	if p.maxBackoff <= 0 {
		p.maxBackoff = p.initialBackoff
	}
	if p.maxBackoff < p.initialBackoff {
		p.maxBackoff = p.initialBackoff
	}
	// 倍数至少为 1，否则退避不增反减（越重试越快）。
	if p.multiplier < 1 {
		p.multiplier = 1
	}
	// 抖动比例收敛到 [0,1]。
	if p.jitterRatio < 0 {
		p.jitterRatio = 0
	}
	if p.jitterRatio > 1 {
		p.jitterRatio = 1
	}
	// 总预算为负视为不限（但仍受单次退避上限约束）。
	if p.totalBudget < 0 {
		p.totalBudget = 0
	}

	for _, code := range cfg.RetryableStatus {
		p.retryableStatus[code] = true
	}
	return p
}

// canRetry 判断当前这次失败是否应该对同一上游再试一次。
//
// 参数说明：
//   - outcome: [attemptOutcome] 本次尝试的结果
//   - attemptIdx: [int] 本次尝试的序号（从 0 开始，0 表示首次尝试）
//
// 返回说明：
//   - [bool] true 表示可以重试
//
// 说明：
//
//	以下情况一律不重试：
//	  - 策略关闭；
//	  - 重试次数已用尽；
//	  - 本次压根没打到上游（熔断跳过 / 并发已满跳过）——
//	    上游根本没被访问过，重试它毫无意义，
//	    这种情况应该直接降级到下一个候选；
//	  - 响应已透传给客户端——客户端手上已有内容，
//	    再发一次会变成两段内容交织的畸形响应；
//	  - 状态码不在可重试集合内（如 4xx、501）。
func (p *retryPolicy) canRetry(outcome attemptOutcome, attemptIdx int) bool {
	if p == nil || !p.enabled {
		return false
	}
	// 次数用尽。
	if attemptIdx >= p.maxAttempts-1 {
		return false
	}
	// 没打到上游：直接降级，不重试。
	if outcome.skipped {
		return false
	}
	// 已透传给客户端：不能再来一次。
	if outcome.deferred != nil && outcome.deferred.passedThrough() {
		return false
	}
	return p.retryableStatus[outcome.status]
}

// backoffFor 计算第 n 次重试前的等待时长。
//
// 参数说明：
//   - attemptIdx: [int] 本次尝试的序号（从 0 开始）
//
// 返回说明：
//   - [time.Duration] 等待时长
//
// 说明：
//
//	退避时长按指数增长：initial × multiplier^attemptIdx，
//	并以 maxBackoff 封顶。抖动在最后叠加，
//	让同一波并发请求的等待时刻散开。
func (p *retryPolicy) backoffFor(attemptIdx int) time.Duration {
	if p == nil || attemptIdx < 0 {
		return 0
	}
	// 指数计算。用 float64 中间值避免 int 溢出。
	base := float64(p.initialBackoff)
	for i := 0; i < attemptIdx; i++ {
		base *= p.multiplier
		// 一旦超过上限就停止累乘，避免大次数下溢出。
		if base >= float64(p.maxBackoff) {
			base = float64(p.maxBackoff)
			break
		}
	}
	if base > float64(p.maxBackoff) {
		base = float64(p.maxBackoff)
	}
	if base <= 0 {
		return 0
	}

	// 半抖动：实际等待落在 [base×(1-j)/2, base×(1+j)/2]。
	//
	// WHY 不用全抖动（random(0, base)）：
	//	全抖动可能算出 0，等于没退避，惊群效应防不住。
	half := base * p.jitterRatio / 2
	low := base - half
	if low < 0 {
		low = 0
	}
	high := base + half
	if high <= low {
		return time.Duration(low)
	}
	// rand.Float64 返回 [0,1)，全局函数并发安全。
	jittered := low + rand.Float64()*(high-low) //nolint:gosec // 抖动无需密码学强度
	return time.Duration(jittered)
}

// waitBeforeRetry 等待退避时长，返回实际等待时长与是否应继续重试。
//
// 参数说明：
//   - ctx: [context.Context] 请求上下文（客户端断开时会被取消）
//   - attemptIdx: [int] 本次尝试的序号（从 0 开始）
//   - spent: [time.Duration] 本次请求已累计的退避时长
//
// 返回说明：
//   - [time.Duration] 实际等待时长
//   - [bool] true 表示可以继续重试
//
// 说明：
//
//	两种情况中止等待：
//	  - 客户端断开（ctx 取消）：继续等没有意义；
//	  - 总预算耗尽：单次请求的退避总时长必须封顶。
func (p *retryPolicy) waitBeforeRetry(
	ctx context.Context, attemptIdx int, spent time.Duration,
) (time.Duration, bool) {
	if p == nil {
		return 0, false
	}
	delay := p.backoffFor(attemptIdx)
	if delay <= 0 {
		// 无需等待，但预算判定仍要生效。
		return 0, p.budgetAvailable(spent)
	}

	// 总预算封顶：剩余预算不够这次等待时，直接放弃重试。
	//
	// WHY 不做「截断等待」：
	//	等一半时间再发起重试，既没有起到「等上游恢复」的作用，
	//	又白白消耗了半截时间，不如直接失败让调用方尽快重试。
	if p.totalBudget > 0 && spent+delay > p.totalBudget {
		return 0, false
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		// 客户端已断开：不必再等。
		return 0, false
	case <-timer.C:
		return delay, true
	}
}

// budgetAvailable 判断退避预算是否还有余额。
//
// 参数说明：
//   - spent: [time.Duration] 已累计的退避时长
//
// 返回说明：
//   - [bool] true 表示预算充足
func (p *retryPolicy) budgetAvailable(spent time.Duration) bool {
	if p == nil || p.totalBudget <= 0 {
		return true
	}
	return spent < p.totalBudget
}
