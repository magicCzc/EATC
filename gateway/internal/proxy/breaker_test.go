package proxy

// 本文件验证熔断器总开关（circuit_breaker.enabled）的行为。
//
// 说明：
//
//	此前 Enabled 只在配置里定义却从不读取，
//	用户把它设成 false 期望关掉熔断，实际仍然生效。
//	这类「配置写了不起作用」比没有配置更危险——
//	运维以为熔断关掉了，真出故障时没有保护。

import (
	"testing"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
)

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
			Enabled:          enabled,
			FailureThreshold: 3,
			Cooldown:         30 * time.Second,
		},
	}
}

// TestBreakerDisabledNeverOpens 验证开关关闭时永不熔断。
func TestBreakerDisabledNeverOpens(t *testing.T) {
	b := newTestBreaker(false)

	// 连续失败远超阈值。
	for i := 0; i < 10; i++ {
		b.record(true)
	}

	if b.isOpen() {
		t.Errorf("开关关闭时不应熔断")
	}
	if b.failures != 0 {
		t.Errorf("开关关闭时不应累计失败计数，实际 %d", b.failures)
	}
}

// TestBreakerEnabledOpensAfterThreshold 验证开关打开时按阈值熔断。
func TestBreakerEnabledOpensAfterThreshold(t *testing.T) {
	b := newTestBreaker(true)

	b.record(true)
	b.record(true)
	if b.isOpen() {
		t.Errorf("未达阈值不应熔断")
	}

	b.record(true)
	if !b.isOpen() {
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
		b.record(true)
	}
	if b.isOpen() {
		t.Errorf("开关关闭时不应熔断")
	}

	// 热更新：打开开关。
	enabled := disabled
	enabled.Enabled = true
	b = set.get("upstream-a", enabled)
	b.record(true)
	b.record(true)
	if !b.isOpen() {
		t.Errorf("开关打开后应熔断")
	}
}

// TestBreakerCooldownReleases 验证冷却结束后自动放行。
func TestBreakerCooldownReleases(t *testing.T) {
	b := newTestBreaker(true)
	b.cfg.Cooldown = 10 * time.Millisecond

	for i := 0; i < 3; i++ {
		b.record(true)
	}
	if !b.isOpen() {
		t.Fatalf("达到阈值应熔断")
	}

	time.Sleep(20 * time.Millisecond)
	if b.isOpen() {
		t.Errorf("冷却结束后应自动放行")
	}
}
