package proxy

// 本文件验证熔断器的三态行为与总开关语义。
//
// 说明：
//
//	此前 Enabled 只在配置里定义却从不读取，
//	用户把它设成 false 期望关掉熔断，实际仍然生效。
//	这类「配置写了不起作用」比没有配置更危险——
//	运维以为熔断关掉了，真出故障时没有保护。
//
//	另一个被修正的缺陷是「伪三态」：
//	冷却结束直接全量放行，等于用 100% 流量去打一个还没恢复的上游，
//	大概率再次打挂并重新熔断，形成反复抖动。

import (
	"context"
	"testing"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
)

// testCtx 是熔断器测试共用的背景上下文。
var testCtx = context.Background()

// newTestBreaker 创建一个熔断器实例。
//
// 参数说明：
//   - enabled: [bool] 总开关是否打开
//
// 返回说明：
//   - [*breaker] 熔断器实例
func newTestBreaker(enabled bool) *breaker {
	return &breaker{
		cfg: config.CircuitBreakerConfig{
			Enabled:           enabled,
			FailureThreshold:  3,
			Cooldown:          30 * time.Second,
			HalfOpenMaxProbes: 1,
		},
	}
}

// TestBreakerDisabledNeverOpens 验证开关关闭时永不熔断。
func TestBreakerDisabledNeverOpens(t *testing.T) {
	b := newTestBreaker(false)

	// 连续失败远超阈值。
	for i := 0; i < 10; i++ {
		b.record(testCtx, true)
	}

	if b.isOpen(testCtx) {
		t.Errorf("开关关闭时不应熔断")
	}
	if b.failures != 0 {
		t.Errorf("开关关闭时不应累计失败计数，实际 %d", b.failures)
	}
}

// TestBreakerEnabledOpensAfterThreshold 验证开关打开时按阈值熔断。
func TestBreakerEnabledOpensAfterThreshold(t *testing.T) {
	b := newTestBreaker(true)

	b.record(testCtx, true)
	b.record(testCtx, true)
	if b.isOpen(testCtx) {
		t.Errorf("未达阈值不应熔断")
	}

	b.record(testCtx, true)
	if !b.isOpen(testCtx) {
		t.Errorf("达到阈值应熔断")
	}
}

// TestBreakerDisabledCanBeToggled 验证运行中打开开关后熔断立即生效。
//
// 说明：
//
//	这是「配置改了不生效」的第二种形态：
//	实例创建时快照了配置，之后改 YAML 无效。
//	现在配置每次取用时刷新到已有实例上。
func TestBreakerDisabledCanBeToggled(t *testing.T) {
	set := newBreakerSet()
	disabled := config.CircuitBreakerConfig{
		Enabled:          false,
		FailureThreshold: 2,
		Cooldown:         30 * time.Second,
	}

	b := set.get("upstream-a", disabled)
	for i := 0; i < 5; i++ {
		b.record(testCtx, true)
	}
	if b.isOpen(testCtx) {
		t.Errorf("开关关闭时不应熔断")
	}

	// 热更新：打开开关。
	enabled := disabled
	enabled.Enabled = true
	b = set.get("upstream-a", enabled)
	b.record(testCtx, true)
	b.record(testCtx, true)
	if !b.isOpen(testCtx) {
		t.Errorf("开关打开后应熔断")
	}
}

// TestBreakerCooldownReleases 验证冷却结束后自动放行。
func TestBreakerCooldownReleases(t *testing.T) {
	b := newTestBreaker(true)
	b.cfg.Cooldown = 10 * time.Millisecond

	for i := 0; i < 3; i++ {
		b.record(testCtx, true)
	}
	if !b.isOpen(testCtx) {
		t.Fatalf("达到阈值应熔断")
	}

	time.Sleep(20 * time.Millisecond)
	if b.isOpen(testCtx) {
		t.Errorf("冷却结束后应自动放行")
	}
}

// TestBreakerHalfOpenLimitsProbes 验证半开期只放行配置的探测请求数。
//
// 说明：
//
//	这是「伪三态」与「真三态」的核心差别。
//	旧实现冷却一过就全量放行；现在半开期只放行 HalfOpenMaxProbes 个，
//	其余继续拒绝，不给正在恢复的上游加压。
func TestBreakerHalfOpenLimitsProbes(t *testing.T) {
	b := newTestBreaker(true)
	b.cfg.Cooldown = 10 * time.Millisecond
	b.cfg.HalfOpenMaxProbes = 2

	for i := 0; i < 3; i++ {
		b.record(testCtx, true)
	}
	if !b.isOpen(testCtx) {
		t.Fatalf("达到阈值应熔断")
	}

	time.Sleep(20 * time.Millisecond)

	// 前两个探测请求应放行。
	if !b.tryAcquire(testCtx) {
		t.Errorf("半开期第一个探测请求应放行")
	}
	if !b.tryAcquire(testCtx) {
		t.Errorf("半开期第二个探测请求应放行")
	}
	// 第三个超出名额，应拒绝。
	if b.tryAcquire(testCtx) {
		t.Errorf("半开期探测名额用尽后应拒绝")
	}
}

// TestBreakerIsOpenDoesNotConsumeProbe 验证 isOpen 不占用半开探测名额。
//
// 说明：
//
//	候选链统计循环会调用 isOpen 询问「这个上游能不能用」，
//	如果它顺带消耗了名额，真正转发时（tryAcquire）名额已被占掉，
//	结果是刚进入半开的上游一个探测请求都发不出去——
//	熔断器永远等不到探测结果，也就永远回不到 closed。
func TestBreakerIsOpenDoesNotConsumeProbe(t *testing.T) {
	b := newTestBreaker(true)
	b.cfg.Cooldown = 10 * time.Millisecond
	b.cfg.HalfOpenMaxProbes = 1

	for i := 0; i < 3; i++ {
		b.record(testCtx, true)
	}
	time.Sleep(20 * time.Millisecond)

	// 模拟候选链统计：多次询问状态。
	for i := 0; i < 5; i++ {
		if b.isOpen(testCtx) {
			t.Fatalf("冷却结束后不应判定为熔断")
		}
	}

	// 名额必须还在。
	if !b.tryAcquire(testCtx) {
		t.Errorf("状态查询不应消耗探测名额")
	}
}

// TestBreakerHalfOpenProbeSuccessCloses 验证探测成功后熔断器关闭。
func TestBreakerHalfOpenProbeSuccessCloses(t *testing.T) {
	b := newTestBreaker(true)
	b.cfg.Cooldown = 10 * time.Millisecond

	for i := 0; i < 3; i++ {
		b.record(testCtx, true)
	}
	time.Sleep(20 * time.Millisecond)

	if !b.tryAcquire(testCtx) {
		t.Fatalf("半开期应放行探测请求")
	}
	// 探测成功。
	b.record(testCtx, false)

	if b.isOpen(testCtx) {
		t.Errorf("探测成功后应回到 closed 态")
	}
	if b.currentState() != stateClosed {
		t.Errorf("探测成功后状态应为 closed，实际 %s", b.currentState())
	}
}

// TestBreakerHalfOpenProbeFailureReopens 验证探测失败后重新熔断。
//
// 说明：
//
//	旧实现里探测失败只是把失败计数累加，
//	要等再次达到阈值才重新熔断，等于熔断器「忘了自己曾经熔断过」。
func TestBreakerHalfOpenProbeFailureReopens(t *testing.T) {
	b := newTestBreaker(true)
	b.cfg.Cooldown = 10 * time.Millisecond

	for i := 0; i < 3; i++ {
		b.record(testCtx, true)
	}
	time.Sleep(20 * time.Millisecond)

	if !b.tryAcquire(testCtx) {
		t.Fatalf("半开期应放行探测请求")
	}
	// 探测失败。
	b.record(testCtx, true)

	if !b.isOpen(testCtx) {
		t.Errorf("探测失败后应重新熔断")
	}
	if b.currentState() != stateOpen {
		t.Errorf("探测失败后状态应为 open，实际 %s", b.currentState())
	}
}

// TestBreakerHalfOpenProbeFailureResetsCooldown 验证探测失败后冷却重新计时。
//
// 说明：
//
//	若不重置 openedAt，探测失败后冷却期还剩大半，
//	等于「刚刚确认上游还没好，却还要再等一会儿才能再试」，
//	白白拉长不可用时间。
func TestBreakerHalfOpenProbeFailureResetsCooldown(t *testing.T) {
	b := newTestBreaker(true)
	b.cfg.Cooldown = 100 * time.Millisecond

	for i := 0; i < 3; i++ {
		b.record(testCtx, true)
	}
	time.Sleep(120 * time.Millisecond)

	if !b.tryAcquire(testCtx) {
		t.Fatalf("半开期应放行探测请求")
	}
	b.record(testCtx, true)

	// 探测失败后冷却应重新计时：刚过 120ms，
	// 若不重置，此时仍处于冷却中（isOpen 应为 true）。
	if !b.isOpen(testCtx) {
		t.Errorf("探测失败后应重新进入冷却期")
	}
}

// TestBreakerRecordReportsTransition 验证 record 返回状态跃迁信号。
//
// 说明：
//
//	熔断次数指标必须只在状态真正跃迁时计一次，
//	在候选链统计循环里计会把「请求数」误记成「熔断次数」。
func TestBreakerRecordReportsTransition(t *testing.T) {
	b := newTestBreaker(true)

	// 未达阈值时不产生跃迁信号。
	if b.record(testCtx, true) {
		t.Errorf("未达阈值不应报告熔断跃迁")
	}
	if b.record(testCtx, true) {
		t.Errorf("未达阈值不应报告熔断跃迁")
	}
	// 达到阈值时报告一次。
	if !b.record(testCtx, true) {
		t.Errorf("达到阈值应报告熔断跃迁")
	}
	// 已熔断后继续失败不重复报告。
	if b.record(testCtx, true) {
		t.Errorf("已熔断后不应重复报告跃迁")
	}
}

// TestBreakerSkippedAttemptDoesNotRefreshCooldown 验证跳过不刷新冷却计时。
//
// 说明：
//
//	「因熔断被跳过」不是上游失败——上游压根没被访问过。
//	若把它计成失败并刷新冷却时间，
//	持续流量下冷却期被不断刷新，熔断永远打不开。
func TestBreakerSkippedAttemptDoesNotRefreshCooldown(t *testing.T) {
	b := newTestBreaker(true)
	b.cfg.Cooldown = 50 * time.Millisecond

	for i := 0; i < 3; i++ {
		b.record(testCtx, true)
	}
	if !b.isOpen(testCtx) {
		t.Fatalf("达到阈值应熔断")
	}
	openedAt := b.openedAt

	// 模拟持续流量下的跳过（open 态下的失败记录）。
	time.Sleep(10 * time.Millisecond)
	b.record(testCtx, true)

	if !b.openedAt.Equal(openedAt) {
		t.Errorf("熔断期间的失败记录不应刷新冷却计时")
	}

	// 冷却结束前仍应熔断。
	if !b.isOpen(testCtx) {
		t.Errorf("冷却未结束前应保持熔断")
	}
}

// TestBreakerSetStates 验证 breakerSet 能导出各上游状态快照。
func TestBreakerSetStates(t *testing.T) {
	set := newBreakerSet()
	cfg := config.CircuitBreakerConfig{
		Enabled:          true,
		FailureThreshold: 1,
		Cooldown:         30 * time.Second,
	}

	b := set.get("upstream-a", cfg)
	b.record(testCtx, true)

	states := set.states()
	if states["upstream-a"] != stateOpen {
		t.Errorf("upstream-a 状态应为 open，实际 %s", states["upstream-a"])
	}
	if _, ok := states["upstream-missing"]; ok {
		t.Errorf("不存在的上游不应出现在状态快照中")
	}
}
