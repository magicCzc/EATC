package proxy

import (
	"sync"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
)

// breaker 是单个上游的熔断器。
type breaker struct {
	// mu 保护状态字段。
	mu sync.Mutex
	// failures 是连续失败计数。
	failures int
	// openedAt 是熔断打开的时间，零值表示未熔断。
	openedAt time.Time
	// state 记录熔断器是否已熔断。
	state bool
	// cfg 是熔断配置。
	cfg config.CircuitBreakerConfig
}

// isOpen 判断熔断器是否处于打开（拒绝请求）状态。
//
// 返回说明：
// - [bool] 是否处于熔断状态
func (b *breaker) isOpen() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if !b.state {
		return false
	}

	// 冷却结束后进入半开，放行一次探测请求。
	if time.Since(b.openedAt) >= b.cfg.Cooldown {
		b.state = false
		b.failures = 0
		return false
	}
	return true
}

// record 根据本次调用结果更新熔断器计数。
//
// 参数说明：
// - failed: [bool] 本次调用是否失败
func (b *breaker) record(failed bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if !failed {
		// 成功即清零连续失败计数。
		b.failures = 0
		return
	}

	b.failures++
	if b.failures >= b.cfg.FailureThreshold {
		b.state = true
		b.openedAt = time.Now()
	}
}

// breakerSet 按上游名称维护熔断器集合。
type breakerSet struct {
	// mu 保护 breakers 映射。
	mu sync.Mutex
	// breakers 存储各上游的熔断器。
	breakers map[string]*breaker
}

// newBreakerSet 创建熔断器集合。
//
// 返回说明：
// - [*breakerSet] 熔断器集合实例
func newBreakerSet() *breakerSet {
	return &breakerSet{breakers: make(map[string]*breaker)}
}

// get 获取指定上游的熔断器，不存在时创建。
//
// 参数说明：
// - name: [string] 上游名称
// - cfg: [config.CircuitBreakerConfig] 熔断配置
//
// 返回说明：
// - [*breaker] 熔断器实例
func (s *breakerSet) get(name string, cfg config.CircuitBreakerConfig) *breaker {
	s.mu.Lock()
	defer s.mu.Unlock()

	if b, ok := s.breakers[name]; ok {
		return b
	}
	b := &breaker{cfg: cfg}
	s.breakers[name] = b
	return b
}
