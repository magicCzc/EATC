package proxy

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/redisx"
)

// 熔断器 Lua 脚本源码（编译进二进制，不依赖运行时外部文件）。
//
//go:embed scripts/breaker_try_acquire.lua
var breakerTryAcquireSrc string

//go:embed scripts/breaker_record.lua
var breakerRecordSrc string

// 脚本实例。全局复用，避免重复解析。
var (
	breakerTryAcquireScript = redisx.NewScript(breakerTryAcquireSrc)
	breakerRecordScript     = redisx.NewScript(breakerRecordSrc)
)

// breakerKeyPrefix 是共享熔断器的 Redis key 默认前缀。
const breakerKeyPrefix = "eatc:cb"

// breakerStateTTL 是熔断状态的 Redis TTL（秒）。
//
// 说明：
//
//	状态必须能自动过期——
//	上游下线后不能留下一个「永远熔断中」的幽灵状态，
//	否则该上游一旦重新上线就会一直被拒绝。
//
// 取值要大于冷却时间的可能上限，
// 保证冷却期间状态不会被 TTL 提前抹掉。
const breakerStateTTL = 600

// breakerRedis 是共享熔断器依赖的 Redis 最小能力集合。
//
// 说明：
//
//	抽象成接口而不是直接依赖 *redisx.Client，
//	是为了让「Redis 故障时的 fail-open 降级」可以用替身验证，
//	不必起一个真实的 Redis。
//	*redisx.Client 内嵌 go-redis UniversalClient，天然满足本接口。
type breakerRedis interface {
	redisx.Cmdable
	// HMGet 批量读取 hash 字段，用于状态快照判定。
	HMGet(ctx context.Context, key string, fields ...string) *redis.SliceCmd
}

// sharedBreaker 是跨副本共享的熔断器。
//
// 说明：
//
//	为什么需要共享：
//
//	本地熔断器把状态放在进程内存里，
//	多副本部署时每个副本各数各的失败——
//	配置「连续失败 5 次打开熔断」，
//	3 个副本实际要失败 15 次才全部熔断，
//	而且只要有一个副本还没熔断，流量就会继续打向故障上游。
//
//	生活化比喻：三个店员各自记自己的「这个客人赊账几次了」，
//	谁都记不满 5 次，结果账永远收不回来。
//	改成记在共享账本上，谁都看得见，才是真正的风控。
//
// IMPORTANT: 所有状态变更都通过 Lua 脚本原子执行。
//
//	非原子实现下，「读-改-写」的竞态会让实际阈值被放大成
//	「副本数 × 配置阈值」，熔断器看起来在工作但总是晚触发。
//
// 降级策略：
//
//	Redis 不可用时**放行**（fail-open）。
//	熔断器是保护措施，不是业务正确性的前提——
//	Redis 抖动不该让整个网关拒绝所有请求。
//	但会记录告警日志，让运维知道保护已失效。
type sharedBreaker struct {
	// client 是 Redis 能力集合（生产为 *redisx.Client，测试可为替身）。
	client breakerRedis
	// key 是熔断状态 hash 的 Redis key。
	key string
	// mu 保护 cfg（配置热刷新与读取并发竞争）。
	mu sync.Mutex
	// cfg 是熔断配置。
	cfg config.CircuitBreakerConfig
	// log 用于记录 fail-open 告警。
	log *slog.Logger
	// nowFunc 返回当前时间，测试时可替换。
	nowFunc func() time.Time
}

// sharedBreakerBinding 把共享熔断器绑定到单个上游，
// 使其与本地熔断器共用同一个 circuitBreaker 接口形态。
type sharedBreakerBinding struct {
	// sb 是共享熔断器本体。
	sb *sharedBreaker
	// upstream 是绑定的上游名（状态 hash 的字段前缀）。
	upstream string
}

// isOpen 只做状态判断，不占用半开探测名额。
func (b *sharedBreakerBinding) isOpen(ctx context.Context) bool {
	return b.sb.isOpen(ctx, b.upstream)
}

// tryAcquire 占用一个半开探测名额，决定能否真正发往上游。
func (b *sharedBreakerBinding) tryAcquire(ctx context.Context) bool {
	return b.sb.tryAcquire(ctx, b.upstream)
}

// record 记录调用结果，返回是否触发了「熔断打开」跃迁。
func (b *sharedBreakerBinding) record(ctx context.Context, failed bool) bool {
	return b.sb.record(ctx, b.upstream, failed)
}

// newSharedBreaker 创建共享熔断器。
//
// 参数说明：
//   - client: [breakerRedis] Redis 能力集合
//   - keyPrefix: [string] key 前缀，空则用默认值
//   - cfg: [config.CircuitBreakerConfig] 熔断配置
//   - log: [*slog.Logger] 日志器
//
// 返回说明：
//   - [*sharedBreaker] 共享熔断器实例
func newSharedBreaker(
	client breakerRedis,
	keyPrefix string,
	cfg config.CircuitBreakerConfig,
	log *slog.Logger,
) *sharedBreaker {
	if keyPrefix == "" {
		keyPrefix = breakerKeyPrefix
	}
	return &sharedBreaker{
		client:  client,
		key:     keyPrefix + ":state",
		cfg:     cfg,
		log:     log,
		nowFunc: time.Now,
	}
}

// applyConfig 刷新熔断配置（breakerSet.get 每次调用时触发）。
//
// 参数说明：
//   - cfg: [config.CircuitBreakerConfig] 最新配置
//
// 说明：
//
//	与本地熔断器同一约定：配置热更新必须生效，
//	不能在实例创建时被快照固定。
func (b *sharedBreaker) applyConfig(cfg config.CircuitBreakerConfig) {
	b.mu.Lock()
	b.cfg = cfg
	b.mu.Unlock()
}

// snapshotConfig 在锁内拷贝一份配置快照，避免读取与刷新竞争。
func (b *sharedBreaker) snapshotConfig() config.CircuitBreakerConfig {
	b.mu.Lock()
	cfg := b.cfg
	b.mu.Unlock()
	return cfg
}

// tryAcquire 尝试占用一个半开探测名额，决定本次请求能否真正发往上游。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - upstream: [string] 上游名称
//
// 返回说明：
//   - [bool] 是否放行本次请求
//
// 说明：
//
//	Redis 不可用时返回 true（fail-open）——
//	保护措施失效不该让业务全面不可用。
func (b *sharedBreaker) tryAcquire(ctx context.Context, upstream string) bool {
	cfg := b.snapshotConfig()
	if !cfg.Enabled {
		return true
	}

	maxProbes := cfg.HalfOpenMaxProbes
	if maxProbes <= 0 {
		maxProbes = 1
	}

	res, err := breakerTryAcquireScript.Run(ctx, b.client, []string{b.key},
		upstream,
		cfg.Cooldown.Milliseconds(),
		maxProbes,
		b.nowFunc().UnixMilli(),
		breakerStateTTL,
	)
	if err != nil {
		// fail-open：Redis 抖动不应让全部请求被拒。
		b.log.Warn("共享熔断器探测失败，按放行处理（fail-open）",
			"upstream", upstream, "error", err)
		return true
	}

	allowed, err := toInt64(res)
	if err != nil {
		return true
	}
	return allowed == 1
}

// record 根据本次调用结果更新熔断器状态。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - upstream: [string] 上游名称
//   - failed: [bool] 本次调用是否失败
//
// 返回说明：
//   - [bool] 本次调用是否触发了「熔断打开」的状态跃迁
func (b *sharedBreaker) record(
	ctx context.Context, upstream string, failed bool,
) bool {
	cfg := b.snapshotConfig()
	if !cfg.Enabled {
		return false
	}

	failedFlag := 0
	if failed {
		failedFlag = 1
	}

	res, err := breakerRecordScript.Run(ctx, b.client, []string{b.key},
		upstream,
		failedFlag,
		cfg.FailureThreshold,
		b.nowFunc().UnixMilli(),
		breakerStateTTL,
	)
	if err != nil {
		b.log.Warn("共享熔断器记录失败，状态未更新（fail-open）",
			"upstream", upstream, "failed", failed, "error", err)
		return false
	}

	opened, err := toInt64(res)
	if err != nil {
		return false
	}
	return opened == 1
}

// isOpen 判断当前是否应拒绝请求。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - upstream: [string] 上游名称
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
//	    结果是刚进入半开的上游一个探测请求都发不出去；
//	  - 转发前探测（attemptForward）：由 tryAcquire 负责占名额。
//
//	Redis 不可用时返回 false（不拒绝），同样是 fail-open。
func (b *sharedBreaker) isOpen(ctx context.Context, upstream string) bool {
	cfg := b.snapshotConfig()
	if !cfg.Enabled {
		return false
	}

	state, err := b.readState(ctx, upstream)
	if err != nil {
		b.log.Warn("共享熔断器状态查询失败，按放行处理（fail-open）",
			"upstream", upstream, "error", err)
		return false
	}

	switch state.state {
	case sharedStateOpen:
		// 冷却未结束：继续拒绝。
		return b.nowFunc().Sub(state.openedAt) < cfg.Cooldown

	case sharedStateHalfOpen:
		// 半开期名额已满：拒绝，等这批探测出结果。
		maxProbes := cfg.HalfOpenMaxProbes
		if maxProbes <= 0 {
			maxProbes = 1
		}
		return state.probes >= maxProbes

	default:
		return false
	}
}

// 共享熔断状态的取值。
const (
	// sharedStateClosed 是正常状态。
	sharedStateClosed = iota
	// sharedStateOpen 是熔断状态。
	sharedStateOpen
	// sharedStateHalfOpen 是半开状态。
	sharedStateHalfOpen
)

// sharedBreakerState 是从 Redis 读出的熔断状态快照。
type sharedBreakerState struct {
	// state 是状态取值。
	state int
	// failures 是连续失败计数。
	failures int
	// openedAt 是熔断打开时刻。
	openedAt time.Time
	// probes 是半开期已放行的探测数。
	probes int
}

// readState 从 Redis 读取熔断状态快照。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - upstream: [string] 上游名称
//
// 返回说明：
//   - [sharedBreakerState] 状态快照
//   - [error] Redis 读取失败
//
// 说明：
//
//	字段缺失（hash 里没有该上游的任何记录）视为 closed——
//	新上游或 TTL 过期后从干净状态起步。
func (b *sharedBreaker) readState(
	ctx context.Context, upstream string,
) (sharedBreakerState, error) {
	values, err := b.client.HMGet(ctx, b.key,
		upstream+":state",
		upstream+":failures",
		upstream+":opened_at",
		upstream+":probes",
	).Result()
	if err != nil {
		return sharedBreakerState{}, fmt.Errorf("读取熔断状态失败: %w", err)
	}

	out := sharedBreakerState{state: sharedStateClosed}
	if len(values) < 4 {
		return out, nil
	}

	if parsed, err := toInt64(values[0]); err == nil {
		out.state = int(parsed)
	}
	if parsed, err := toInt64(values[1]); err == nil {
		out.failures = int(parsed)
	}
	if parsed, err := toInt64(values[2]); err == nil && parsed > 0 {
		out.openedAt = time.UnixMilli(parsed)
	}
	if parsed, err := toInt64(values[3]); err == nil {
		out.probes = int(parsed)
	}
	return out, nil
}

// toInt64 把 Lua 脚本返回值或 hash 字段值转为 int64。
//
// 参数说明：
//   - value: [interface{}] Redis 返回值
//
// 返回说明：
//   - [int64] 转换后的数值
//   - [error] 无法转换时的错误
//
// 说明：
//
//	Redis 返回的整数在 go-redis 中可能是 int64，
//	也可能因协议版本差异返回字符串，两种都要认。
func toInt64(value interface{}) (int64, error) {
	switch v := value.(type) {
	case int64:
		return v, nil
	case int:
		return int64(v), nil
	case string:
		return strconv.ParseInt(v, 10, 64)
	case []byte:
		return strconv.ParseInt(string(v), 10, 64)
	case nil:
		return 0, fmt.Errorf("整数字段不存在")
	default:
		return 0, fmt.Errorf("无法把 %T 转为整数", value)
	}
}
