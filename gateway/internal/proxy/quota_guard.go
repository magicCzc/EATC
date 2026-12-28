package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/magicCzc/EATC/gateway/internal/obsv"
	"github.com/magicCzc/EATC/gateway/internal/quota"
)

// quotaGuard 把额度层的预占—结算编排接入请求路径。
//
// 职责边界：
//   - Reserve：在请求发往上游之前冻结额度。这是「预算硬上限」成立的前提。
//   - Settle：请求完成后用真实 Token 用量替换预占值。
//   - Release：上游报错、超时等异常路径全额退回预占。
//
// 三条不可动摇的规则：
//  1. 预占必须早于任何上游调用。顺序反了，预占就失去意义。
//  2. 结算只能用上游返回的真实 usage，绝不用估算值。
//     用估算值结算等于账本自己骗自己，PRD 明令禁止伪造。
//  3. 释放与结算互斥，且都只能执行一次。
//     都执行就是凭空造额度（超卖）；都不执行就是额度泄漏。
//
// 多租户模型：
//
//	registry 非 nil 时按「凭证哈希 → 租户规则」动态解析策略，
//	每个租户/应用在 Redis 里是独立的桶（hash tag 隔离）；
//	registry 为 nil 时退化为单租户静态策略（测试与最小部署用）。
//
// IMPORTANT: 策略解析每请求只做一次（policyFor），
// 结果贯穿预占→结算→释放全程。若中途重新解析，
// 热更新可能让结算写进另一个命名空间的桶，造成额度泄漏。
type quotaGuard struct {
	// store 是额度存储。
	store quota.Store
	// chainStore 是链路预占能力（store 的扩展接口），nil 表示存储不支持链路。
	//
	// 说明：构造时做一次类型断言。规则要求链路预占但存储不支持时
	// 必须 fail-close（拒绝请求），不能静默退化为单桶——
	// 那会让父级预算被穿透，预算硬上限失效。
	chainStore quota.ChainStore
	// log 是结构化日志器。
	log *slog.Logger
	// metrics 是指标集合。
	metrics *obsv.Metrics
	// registry 是租户规则注册表，nil 表示单租户静态模式。
	registry *quota.Registry
	// policy 是静态模式的策略，或注册表模式的基底（FailOpen 默认值等）。
	policy QuotaPolicy
	// weights 是默认计费权重（注册表模式下作为继承基线）。
	weights quota.CostWeights
	// reservationTTL 是默认预占有效期（秒）。
	reservationTTL int64
	// upstream 是本守卫归属的上游名称，用于指标标签。
	upstream string
}

// QuotaPolicy 描述额度判定策略。
type QuotaPolicy struct {
	// Enabled 表示是否启用额度检查。关闭时不拦截任何请求。
	Enabled bool
	// Limit 是预算上限，<= 0 表示不限额。
	Limit int64
	// Namespace 是租户命名空间。
	Namespace string
	// SubjectID 是主体标识（应用 ID 等）。
	SubjectID string
	// Class 是请求类别，如 chat / embedding。
	Class string
	// FailOpen 决定 Redis 不可用时的行为。
	//
	// 说明：true 表示放行且不冻结额度（可用性优先），
	// false 表示拒绝（预算硬约束优先）。
	// 生产环境对预算类额度应设为 false——
	// 放行意味着在 Redis 故障期间预算上限完全失效。
	FailOpen bool
	// ReserveCost 是预占额度。为 0 时按输入 Token 估算。
	ReserveCost int64
}

// resolvedPolicy 是单次请求的已解析策略。
//
// 说明：从 policyFor 产出后贯穿本次请求的预占/结算/释放，
// 保证三个阶段操作的是同一个租户的同一个桶。
type resolvedPolicy struct {
	// policy 是额度策略。
	policy QuotaPolicy
	// weights 是该租户生效的计费权重。
	weights quota.CostWeights
	// ttl 是该租户生效的预占有效期（秒）。
	ttl int64
	// chain 是链路预算桶列表（四层聚合预算），nil 表示单桶模式。
	//
	// 说明：规则带该类别的 ChainLimits 时启用链路预占——
	// 一次请求同时冻结组织链（企业→部门…→应用）上的所有桶，
	// 任一桶耗尽即整体拒绝，叶子的生效上限天然是链路 min。
	chain []quota.ChainBucket
}

// scope 返回策略对应的作用域。
//
// 说明：模型维度留空，模型名在转发时才可知；
// 额度按「租户+主体+类别」聚合。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - [quota.Scope] 作用域
func (rp *resolvedPolicy) scope() quota.Scope {
	return quota.Scope{
		Namespace: rp.policy.Namespace,
		SubjectID: rp.policy.SubjectID,
		Model:     "",
		Class:     rp.policy.Class,
	}
}

// newQuotaGuard 创建额度守卫。
//
// 参数说明：
//   - store: [quota.Store] 额度存储
//   - log: [*slog.Logger] 日志器
//   - metrics: [obsv.Metrics] 指标集合
//   - registry: [*quota.Registry] 租户注册表，nil 表示单租户静态模式
//   - policy: [QuotaPolicy] 静态策略或注册表模式基底
//   - weights: [quota.CostWeights] 默认计费权重
//   - reservationTTL: [int64] 默认预占有效期（秒）
//   - upstream: [string] 上游名称（指标标签）
//
// 返回说明：
//   - [*quotaGuard] 额度守卫实例
func newQuotaGuard(
	store quota.Store,
	log *slog.Logger,
	metrics *obsv.Metrics,
	registry *quota.Registry,
	policy QuotaPolicy,
	weights quota.CostWeights,
	reservationTTL int64,
	upstream string,
) *quotaGuard {
	return &quotaGuard{
		store: store,
		// IMPORTANT: 链路能力在构造时断言一次。
		// RedisStore 实现了 quota.ChainStore；测试替身可以不实现，
		// 此时链路规则的请求必须 fail-close 而不是退化成单桶预占。
		chainStore:     asChainStore(store),
		log:            log,
		metrics:        metrics,
		registry:       registry,
		policy:         policy,
		weights:        weights,
		reservationTTL: reservationTTL,
		upstream:       upstream,
	}
}

// asChainStore 断言额度存储是否支持链路预占。
//
// 参数说明：
//   - store: [quota.Store] 额度存储
//
// 返回说明：
//   - [quota.ChainStore] 支持时返回扩展接口，否则 nil
func asChainStore(store quota.Store) quota.ChainStore {
	if cs, ok := store.(quota.ChainStore); ok {
		return cs
	}
	return nil
}

// policyFor 按消费方与请求类别解析出本次请求的生效策略。
//
// 参数说明：
//   - consumer: [string] 消费方脱敏标识（auth:<hash> 等）
//   - class: [string] 请求类别（chat / embedding / rerank）
//
// 返回说明：
//   - [*resolvedPolicy] 本次请求的生效策略
//
// 说明：
//   注册表模式：查租户规则，类别限额覆盖默认限额，
//   权重与 FailOpen 未设置时继承全局默认。
//   静态模式：直接返回构造时的单一策略。
func (g *quotaGuard) policyFor(consumer, class string) *resolvedPolicy {
	if g.registry == nil {
		p := g.policy
		p.Class = class
		return &resolvedPolicy{policy: p, weights: g.weights, ttl: g.reservationTTL}
	}

	rule := g.registry.Resolve(consumer)
	p := g.policy
	p.Namespace = rule.Namespace
	p.SubjectID = rule.SubjectID
	p.Class = class
	p.Limit = rule.EffectiveLimit(class)
	p.ReserveCost = rule.ReserveCost
	if rule.FailOpen != nil {
		p.FailOpen = *rule.FailOpen
	}

	ttl := g.reservationTTL
	if rule.ReservationTTL > 0 {
		ttl = rule.ReservationTTL
	}

	// 链路预算（四层聚合）：该类别存在 ChainLimits 条目时启用。
	// 控制面下发的主体维度需要展开成完整桶维度（主体|模型|类别）；
	// 模型维度恒为空，与 scope() 的单桶口径一致。
	rp := &resolvedPolicy{
		policy:  p,
		weights: rule.EffectiveWeights(g.weights),
		ttl:     ttl,
	}
	if dtoChain, ok := rule.ChainLimits[class]; ok && len(dtoChain) > 0 {
		chain := make([]quota.ChainBucket, 0, len(dtoChain))
		for _, cb := range dtoChain {
			if cb.SubjectID == "" {
				continue
			}
			chain = append(chain, quota.ChainBucket{
				BucketID: cb.SubjectID + "||" + class,
				Limit:    cb.Limit,
			})
		}
		if len(chain) > 0 {
			rp.chain = chain
		}
	}
	return rp
}

// reserve 执行预占。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - rp: [*resolvedPolicy] 本次请求的生效策略
//   - idemKey: [string] 幂等键（consumer + attempt_id）
//   - estimatedCost: [int64] 估算的额度消耗
//
// 返回说明：
//   - [quota.ReserveResult] 预占结果
//   - [error] 额度不足返回包装 quota.ErrQuotaExceeded 的错误
//
// 异常情况：
//   - Redis 不可用：按策略的 FailOpen 决定是否放行
//   - 额度不足：返回错误，调用方应拒绝请求
func (g *quotaGuard) reserve(
	ctx context.Context,
	rp *resolvedPolicy,
	idemKey string,
	estimatedCost int64,
) (quota.ReserveResult, error) {
	cost := rp.policy.ReserveCost
	if cost <= 0 {
		cost = estimatedCost
	}
	if cost <= 0 {
		// 估算不出额度时按最小值预占，保证「一定有额度被冻结」这个性质。
		cost = 1
	}

	// 链路预占（四层聚合预算）：所有桶在同一个 Lua 脚本里原子冻结。
	if rp.chain != nil {
		if g.chainStore == nil {
			// fail-close：规则要求链路预占但存储不支持，
			// 退化成单桶会让父级预算被穿透。
			g.log.Error("链路预占需要 ChainStore 支持，当前存储不支持",
				"namespace", rp.policy.Namespace, "buckets", len(rp.chain))
			return quota.ReserveResult{}, errors.New("quota: 存储不支持链路预占")
		}
		result, err := g.chainStore.ReserveChain(
			ctx, rp.policy.Namespace, rp.chain, idemKey, cost, rp.ttl)
		if err == nil {
			g.metrics.AddQuotaReserved(g.upstream, cost)
			return result, nil
		}
		return g.handleReserveError(rp, err)
	}

	result, err := g.store.Reserve(ctx, rp.scope(), rp.policy.Limit, idemKey, cost, rp.ttl)
	if err == nil {
		g.metrics.AddQuotaReserved(g.upstream, cost)
		return result, nil
	}
	return g.handleReserveError(rp, err)
}

// handleReserveError 统一处理预占错误。
//
// 参数说明：
//   - rp: [*resolvedPolicy] 本次请求的生效策略
//   - err: [error] 预占错误
//
// 返回说明：
//   - [quota.ReserveResult] 失败时的空结果（FailOpen 放行时例外）
//   - [error] 原错误或包装后的错误
//
// 说明：
//
//	额度不足是业务性拒绝，原样上抛；
//	Redis 不可用按策略的 FailOpen 决定放行还是拒绝。
func (g *quotaGuard) handleReserveError(rp *resolvedPolicy, err error) (quota.ReserveResult, error) {
	if errors.Is(err, quota.ErrQuotaExceeded) {
		return quota.ReserveResult{}, err
	}
	if errors.Is(err, quota.ErrRedisUnavailable) {
		g.log.Error("额度存储不可用", "namespace", rp.policy.Namespace, "fail_open", rp.policy.FailOpen, "error", err)
		if rp.policy.FailOpen {
			return quota.ReserveResult{OK: true}, nil
		}
		return quota.ReserveResult{}, err
	}
	g.log.Error("额度预占异常", "error", err)
	return quota.ReserveResult{}, err
}

// settle 用真实用量结算预占。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - rp: [*resolvedPolicy] 预占时使用的策略
//   - idemKey: [string] 幂等键
//   - usage: [quota.TokenUsage] 真实 Token 用量
//
// 返回说明：
//   - [quota.SettleResult] 结算结果
//   - [error] 结算失败
//
// 说明：
//   usage.Found 为 false（上游没返回 usage）时调用方不应触发结算，
//   预占额度保持冻结，由回收任务在超时后归还。
//   这比用估算值结算更诚实：账本宁可显示「冻结中」，也不显示编造的数字。
func (g *quotaGuard) settle(
	ctx context.Context,
	rp *resolvedPolicy,
	idemKey string,
	usage quota.TokenUsage,
) (quota.SettleResult, error) {
	actualCost := rp.weights.Cost(usage)
	if rp.chain != nil {
		if g.chainStore == nil {
			// 与预占同规则：fail-close，不伪造结算。
			g.log.Error("链路结算需要 ChainStore 支持", "idem_key", idemKey)
			return quota.SettleResult{}, errors.New("quota: 存储不支持链路结算")
		}
		result, err := g.chainStore.SettleChain(
			ctx, rp.policy.Namespace, rp.chain, idemKey, actualCost, rp.ttl)
		if err == nil {
			g.metrics.AddQuotaSettled(g.upstream, actualCost)
		}
		return result, err
	}
	result, err := g.store.Settle(ctx, rp.scope(), idemKey, actualCost, rp.ttl)
	if err == nil {
		g.metrics.AddQuotaSettled(g.upstream, actualCost)
	}
	return result, err
}

// release 释放预占（异常路径）。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - rp: [*resolvedPolicy] 预占时使用的策略
//   - idemKey: [string] 幂等键
//
// 返回说明：
//   - [error] 释放失败（已记录日志，不阻断主流程）
//
// 说明：
//   释放失败不是致命错误。额度会被回收任务最终归还，
//   最多是这段时间内额度被多冻结一会儿。
func (g *quotaGuard) release(ctx context.Context, rp *resolvedPolicy, idemKey string) error {
	if rp.chain != nil {
		if g.chainStore == nil {
			// 预占已失败过（不可能走到这里），防御性兜底：记录告警。
			g.log.Error("链路释放需要 ChainStore 支持", "idem_key", idemKey)
			return errors.New("quota: 存储不支持链路释放")
		}
		if err := g.chainStore.ReleaseChain(
			ctx, rp.policy.Namespace, rp.chain, idemKey, rp.ttl); err != nil {
			// 预占不存在说明已被结算或回收，属正常竞态，不算错误。
			if errors.Is(err, quota.ErrReservationNotFound) {
				return nil
			}
			g.log.Warn("链路额度释放失败", "idem_key", idemKey, "error", err)
			return err
		}
		return nil
	}
	if err := g.store.Release(ctx, rp.scope(), idemKey, rp.ttl); err != nil {
		// 预占不存在说明已被结算或回收，属正常竞态，不算错误。
		if errors.Is(err, quota.ErrReservationNotFound) {
			return nil
		}
		g.log.Warn("额度释放失败", "idem_key", idemKey, "error", err)
		return err
	}
	return nil
}

// writeQuotaExceeded 输出额度不足的错误响应。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - requestID: [string] 请求 ID
//   - available: [int64] 剩余额度
//
// 说明：
//   状态码用 429，语义是「额度用尽」，与 OpenAI 的
//   insufficient_quota 错误保持一致——
//   业界（含 OpenAI）都用 429 表达配额不足，客户端 SDK 有统一处理逻辑。
func (g *quotaGuard) writeQuotaExceeded(w http.ResponseWriter, requestID string, available int64) {
	w.Header().Set("Retry-After", "1")
	writeOpenAIError(w, http.StatusTooManyRequests, errTypeRateLimit,
		"insufficient_quota", "额度不足，请稍后重试或联系管理员提额", requestID)
}

// deriveClass 从请求路径推断请求类别。
//
// 参数说明：
//   - path: [string] 请求 URL 路径
//
// 返回说明：
//   - [string] 类别：chat / embedding / rerank / batch / other
//
// 说明：
//   OpenAI 兼容接口的类别由路径决定，
//   这比从请求体猜更可靠（embedding 请求体没有 chat 字段可依）。
func deriveClass(path string) string {
	p := strings.ToLower(path)
	switch {
	case strings.Contains(p, "/embeddings"):
		return "embedding"
	case strings.Contains(p, "/rerank"):
		return "rerank"
	case strings.Contains(p, "/batches"):
		return "batch"
	case strings.Contains(p, "/chat/completions"), strings.Contains(p, "/completions"):
		return "chat"
	default:
		return "other"
	}
}
