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

	// IMPORTANT: 总开关关闭时永不熔断。
	// 之前 Enabled 只在配置里定义却从不读取，
	// 用户把它设成 false 期望关掉熔断，实际仍然生效——
	// 这种「配置写了不起作用」比没有配置更危险。
	if !b.cfg.Enabled {
		return false
	}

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

	// 总开关关闭时不做任何计数，避免无谓的写入开销。
	if !b.cfg.Enabled {
		return
	}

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
//
// 说明：
//
//	配置每次调用都刷新到已有实例上。
//	否则熔断配置在实例创建时被快照固定，
//	后续改 YAML 不会生效——同样属于「配置写了不起作用」。
func (s *breakerSet) get(name string, cfg config.CircuitBreakerConfig) *breaker {
	s.mu.Lock()
	defer s.mu.Unlock()

	if b, ok := s.breakers[name]; ok {
		b.mu.Lock()
		b.cfg = cfg
		b.mu.Unlock()
		return b
	}
	b := &breaker{cfg: cfg}
	s.breakers[name] = b
	return b
}
