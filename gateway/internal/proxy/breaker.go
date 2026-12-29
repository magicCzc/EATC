package proxy

import (
	"context"
	"sync"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
)

// breakerState 是熔断器的三种状态。
type breakerState int

const (
	// stateClosed 是正常状态：请求照常转发，失败计数累积到阈值即打开熔断。
	stateClosed breakerState = iota
	// stateOpen 是熔断状态：请求全部拒绝，直到冷却时间结束。
	stateOpen
	// stateHalfOpen 是半开状态：只放行少量探测请求，
	// 探测成功则回到 closed，探测失败则重新进入 open 并重新计时。
	stateHalfOpen
)

// String 返回状态的可读名称。
//
// 返回说明：
//   - [string] 状态名称
func (s breakerState) String() string {
	switch s {
	case stateOpen:
		return "open"
	case stateHalfOpen:
		return "half_open"
	default:
		return "closed"
	}
}

// circuitBreaker 是熔断器的统一抽象。
//
// 说明：
//
//	本地熔断器（状态在进程内存）与共享熔断器（状态在 Redis，
//	多副本共用一份）都实现本接口，调用方无须关心背后是哪种实现。
//	切换实现由 breakerSet.get 完成，热路径代码零感知。
//
//	为什么所有方法都带 ctx：共享实现每一步都是 Redis 网络往返，
//	需要携带请求上下文（超时/取消）；本地实现用不上 ctx，
//	参数写成 _ 占位——方法实现了接口，unparam 不会误报。
type circuitBreaker interface {
	// isOpen 只做状态判断，不占用半开探测名额（候选链统计用）。
	isOpen(ctx context.Context) bool
	// tryAcquire 占用一个半开探测名额，决定能否真正发往上游。
	tryAcquire(ctx context.Context) bool
	// record 记录调用结果，返回是否触发了「熔断打开」跃迁。
	record(ctx context.Context, failed bool) bool
}

// breaker 是单个上游的熔断器。
type breaker struct {
	// mu 保护状态字段。
	mu sync.Mutex
	// failures 是连续失败计数。
	failures int
	// state 是当前状态。
	state breakerState
	// openedAt 是熔断打开的时刻，零值表示未熔断。
	openedAt time.Time
	// halfOpenProbes 是半开状态下已放行的探测请求数。
	halfOpenProbes int
	// cfg 是熔断配置。
	cfg config.CircuitBreakerConfig
}

// isOpen 判断当前是否应拒绝请求。
//
// 返回说明：
//   - [bool] 是否拒绝本次请求
//
// 说明：
//
//	本方法不做「占用半开探测名额」这件事，只做状态判断。
//	调用点有两类，语义要求不同：
//	  - 候选链统计（proxy.go）：只想知道「这个上游现在能不能用」，
//	    如果这里就消耗名额，真正转发时（attemptForward）名额已被占掉，
//	    结果是刚进入半开的上游一个探测请求都发不出去——
//	    熔断器永远等不到探测结果，也就永远回不到 closed。
//	  - 转发前探测（attemptForward）：由 tryAcquire 负责占名额。
//
//	半开状态不再像旧实现那样「冷却一过就全量放行」——
//	那样等于用 100% 流量去打一个可能还没恢复的上游，
//	大概率再次打挂并重新熔断，形成反复抖动。
//	真三态的做法是：半开期只放行少量探测请求，
//	探测成功说明上游已恢复，探测失败说明还没好，继续熔断。
func (b *breaker) isOpen(_ context.Context) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	// IMPORTANT: 总开关关闭时永不熔断。
	// 之前 Enabled 只在配置里定义却从不读取，
	// 用户把它设成 false 期望关掉熔断，实际仍然生效——
	// 这种「配置写了不起作用」比没有配置更危险。
	if !b.cfg.Enabled {
		return false
	}

	switch b.state {
	case stateClosed:
		return false

	case stateOpen:
		// 冷却未结束：继续拒绝。
		if time.Since(b.openedAt) < b.cfg.Cooldown {
			return true
		}
		// 冷却结束：转入半开，重置探测名额。
		// 注意这里不占用名额——占用由 tryAcquire 负责。
		b.state = stateHalfOpen
		b.halfOpenProbes = 0
		return false

	case stateHalfOpen:
		// 半开期名额已满：拒绝，等这批探测出结果。
		return b.halfOpenProbes >= b.maxProbes()

	default:
		return false
	}
}

// tryAcquire 尝试占用一个半开探测名额，决定本次请求能否真正发往上游。
//
// 返回说明：
//   - [bool] 是否放行本次请求
//
// 说明：
//
//	只有真正要发请求时才调用本方法。
//	closed 态直接放行；open 态直接拒绝；
//	half_open 态在名额未满时占用一个并放行，名额满则拒绝——
//	不给正在恢复的上游加压。
func (b *breaker) tryAcquire(_ context.Context) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if !b.cfg.Enabled {
		return true
	}

	switch b.state {
	case stateClosed:
		return true

	case stateOpen:
		if time.Since(b.openedAt) < b.cfg.Cooldown {
			return false
		}
		// 冷却结束：转入半开，本次请求占用第一个探测名额。
		b.state = stateHalfOpen
		b.halfOpenProbes = 1
		return true

	case stateHalfOpen:
		if b.halfOpenProbes >= b.maxProbes() {
			return false
		}
		b.halfOpenProbes++
		return true

	default:
		return true
	}
}

// maxProbes 返回半开状态下允许的探测请求数。
//
// 返回说明：
//   - [int] 探测请求数上限（至少为 1）
//
// 说明：
//
//	配置为 0 或负数时退化为 1（最保守，只放一个探测）。
//	必须在持有锁时调用。
func (b *breaker) maxProbes() int {
	if b.cfg.HalfOpenMaxProbes <= 0 {
		return 1
	}
	return b.cfg.HalfOpenMaxProbes
}

// record 根据本次调用结果更新熔断器状态。
//
// 参数说明：
//   - failed: [bool] 本次调用是否失败
//
// 返回说明：
//   - [bool] 本次调用是否触发了「熔断打开」的状态跃迁
//
// 说明：
//
//	半开状态下的探测结果决定熔断器的去留：
//	  - 探测成功 → 回到 closed，失败计数清零（上游确实恢复了）；
//	  - 探测失败 → 回到 open 并重置冷却计时（上游还没好，继续熔断）。
//	旧实现里探测失败只是把 failures 累加，
//	要等再次达到阈值才重新熔断，等于熔断器「忘了自己曾经熔断过」。
//
//	返回值只在本调用让状态首次跃迁到 open 时为 true，
//	用于准确统计「熔断触发了多少次」——
//	在候选链统计循环里计数会把「请求数」误记成「熔断次数」。
//
//	IMPORTANT: 「因熔断已开而被跳过」不算失败，
//	调用方不应为这种请求调用本方法——
//	上游压根没被访问过，把它计成失败会让熔断器自己把自己按死。
func (b *breaker) record(_ context.Context, failed bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	// 总开关关闭时不做任何计数，避免无谓的写入开销。
	if !b.cfg.Enabled {
		return false
	}

	switch b.state {
	case stateHalfOpen:
		if failed {
			// 探测失败：上游仍未恢复，重新熔断并重新计时。
			b.state = stateOpen
			b.openedAt = time.Now()
			b.halfOpenProbes = 0
			b.failures = b.cfg.FailureThreshold
			return true
		}
		// 探测成功：关闭熔断。
		b.state = stateClosed
		b.failures = 0
		b.halfOpenProbes = 0
		return false

	case stateOpen:
		// 熔断期间不应有真实请求通过（探测请求在半开态已被计入）。
		// 这里保守处理但不刷新 openedAt——
		// 否则「跳过」被当成失败会不断重置冷却计时，
		// 熔断器在持续流量下永远打不开。
		if failed {
			b.failures = b.cfg.FailureThreshold
		}
		return false

	default:
		// closed 态：成功即清零连续失败计数。
		if !failed {
			b.failures = 0
			return false
		}
		b.failures++
		if b.failures >= b.cfg.FailureThreshold {
			b.state = stateOpen
			b.openedAt = time.Now()
			b.halfOpenProbes = 0
			return true
		}
		return false
	}
}

// currentState 返回当前状态快照。
//
// 返回说明：
//   - breakerState: 当前状态
//
// 说明：
//
//	供健康检查与指标上报使用，需要加锁读取。
func (b *breaker) currentState() breakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// breakerSet 按上游名称维护熔断器集合。
//
// 说明：
//
//	默认工作在本地模式（每个上游一个进程内 breaker）；
//	注入共享熔断器后切换为共享模式——所有上游共用一个
//	Redis 后端，状态按「上游名」在 hash 字段里隔离。
type breakerSet struct {
	// mu 保护 breakers 与 shared 两个映射。
	mu sync.Mutex
	// breakers 存储各上游的本地熔断器。
	breakers map[string]*breaker
	// shared 是跨副本共享熔断器，nil 表示本地模式。
	shared *sharedBreaker
	// sharedBindings 缓存共享模式下各上游的绑定适配器，
	// 避免每次 get 都分配新对象。
	sharedBindings map[string]*sharedBreakerBinding
}

// newBreakerSet 创建熔断器集合。
//
// 返回说明：
//   - [*breakerSet] 熔断器集合实例
func newBreakerSet() *breakerSet {
	return &breakerSet{
		breakers:       make(map[string]*breaker),
		sharedBindings: make(map[string]*sharedBreakerBinding),
	}
}

// setShared 注入跨副本共享熔断器，切换集合到共享模式。
//
// 参数说明：
//   - sb: [*sharedBreaker] 共享熔断器实例
func (s *breakerSet) setShared(sb *sharedBreaker) {
	s.mu.Lock()
	s.shared = sb
	s.mu.Unlock()
}

// get 获取指定上游的熔断器，不存在时创建。
//
// 参数说明：
//   - name: [string] 上游名称
//   - cfg: [config.CircuitBreakerConfig] 熔断配置
//
// 返回说明：
//   - [circuitBreaker] 熔断器实例（本地或共享）
//
// 说明：
//
//	共享模式优先：注入共享熔断器后一律返回共享实现，
//	保证所有副本数同一本账。配置每次调用都刷新到已有实例上，
//	否则熔断配置在实例创建时被快照固定，后续改 YAML 不会生效——
//	同样属于「配置写了不起作用」。
func (s *breakerSet) get(name string, cfg config.CircuitBreakerConfig) circuitBreaker {
	s.mu.Lock()
	if s.shared != nil {
		binding := s.sharedBindings[name]
		if binding == nil {
			binding = &sharedBreakerBinding{sb: s.shared, upstream: name}
			s.sharedBindings[name] = binding
		}
		s.mu.Unlock()
		// 配置刷新在锁外执行（内部有自己的锁），避免锁嵌套。
		binding.sb.applyConfig(cfg)
		return binding
	}
	b, ok := s.breakers[name]
	if ok {
		b.mu.Lock()
		b.cfg = cfg
		b.mu.Unlock()
		s.mu.Unlock()
		return b
	}
	b = &breaker{cfg: cfg}
	s.breakers[name] = b
	s.mu.Unlock()
	return b
}

// states 返回所有上游的熔断状态快照。
//
// 返回说明：
//   - map[string]breakerState: 上游名到状态的映射
//
// 说明：
//
//	供主动健康检查与 /healthz 上报使用。
func (s *breakerSet) states() map[string]breakerState {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[string]breakerState, len(s.breakers))
	for name, b := range s.breakers {
		out[name] = b.currentState()
	}
	return out
}
