// Package obsv 提供网关的 Prometheus 指标封装。
//
// 指标命名对齐 PRD 第 2.4 节列出的监控维度（upstream / 模型部署 / 网关健康），
// 但不与 Higress 的 route_upstream_model_consumer_metric_* 强绑定，
// 便于后续迁移到 Higress 时保留自研指标的统一出口。
package obsv

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics 汇总网关暴露的全部指标。
type Metrics struct {
	// registry 是独立的 Prometheus 注册表，避免与默认全局注册表冲突。
	registry *prometheus.Registry
	// requestTotal 统计请求总数。
	requestTotal *prometheus.CounterVec
	// requestDuration 统计请求延迟分布。
	requestDuration *prometheus.HistogramVec
	// firstTokenLatency 统计首 token 延迟。
	//
	// IMPORTANT: 只在流式响应下有意义（非流式响应的首字节即全部内容，
	// 记进去会污染分位数），因此只在检测到 SSE 时才观测。
	firstTokenLatency *prometheus.HistogramVec
	// rateLimited 统计被限流拒绝的请求数。
	rateLimited *prometheus.CounterVec
	// maxTokensClamped 统计被按策略裁剪输出 Token 上限的请求数。
	//
	// NOTE: 这是「输出预算上限生效」的可观测证据——
	// 数值持续大于 0 说明该策略正在真实起作用。
	maxTokensClamped *prometheus.CounterVec
	// authRejected 统计被入口鉴权拒绝的请求数。
	//
	// NOTE: reason 标签区分拒绝原因（缺凭证/凭证无效/目录不可用），
	// 安全审计时可直接按此标签定位攻击面。
	authRejected *prometheus.CounterVec
	// injectionDetected 统计检出提示词注入痕迹的请求数。
	//
	// NOTE: category 标签是注入类别（instruction_override 等），
	// action 标签区分「仅记录」与「已阻断」，
	// source 标签区分注入载荷来自哪里
	// （message / tool_result / tool_def / raw）。
	// 安全运营可按 category 定位攻击手法分布，
	// 按 source 区分「调用方自己写的」与「外部系统返回的」——
	// 后者是间接注入，说明上游数据源被污染了。
	injectionDetected *prometheus.CounterVec
	// agentBlocked 统计被智能体熔断拦下的请求数。
	//
	// NOTE: reason 标签区分拒绝原因
	//（agent_disabled 已禁用 / blocklist_unavailable 名单不可用）。
	// 治理运营可据此区分「主动熔断」与「服务异常」。
	//
	// IMPORTANT: 标签里不放 agent_slug——
	// slug 由调用方自由声明，放进标签会导致标签基数无界膨胀。
	agentBlocked *prometheus.CounterVec
	// circuitOpen 统计熔断触发的次数。
	circuitOpen *prometheus.CounterVec
	// retryTotal 统计重试次数。
	//
	// NOTE: 这是「重试能力是否真实生效」的可观测证据——
	// 数值持续大于 0 说明上游确实在发生瞬时故障，
	// 网关正在靠重试把失败请求救回来。
	//
	// WHY 需要独立指标：
	//	重试与降级在请求总数上体现不出来（最终都是一次请求成功），
	//	但两者的成本与风险完全不同——
	//	重试是「同一个上游多花一次调用」，
	//	降级是「换一个上游重新路由」。
	//	混在一个指标里，运维无法判断上游质量。
	retryTotal *prometheus.CounterVec
	// requestTooLarge 统计因请求体超过入口硬上限而被拒绝的请求数。
	//
	// WHY 需要独立指标：
	//	这是「有人在用超大请求体打网关」的唯一证据。
	//	数值持续大于 0 说明要么是业务方误传了大文件，
	//	要么是有人在试探网关的内存承受力——
	//	两种情况的处置方式完全不同（前者找调用方，后者要加防护）。
	requestTooLarge *prometheus.CounterVec
	// tokenUsage 统计 Token 消耗量。
	//
	// NOTE: direction 标签区分输入/输出，用 prometheus rate() 即可算出消耗速率。
	tokenUsage *prometheus.CounterVec
	// inFlight 反映当前在途请求数，即并发连接数。
	inFlight *prometheus.GaugeVec
	// gatewayUp 反映网关自身存活状态。
	gatewayUp prometheus.Gauge
	// upstreamHealth 反映各上游的熔断状态，1 为健康。
	upstreamHealth *prometheus.GaugeVec
	// quotaExceeded 统计因额度不足被拒绝的请求数。
	quotaExceeded *prometheus.CounterVec
	// quotaError 统计额度层异常次数。
	quotaError *prometheus.CounterVec
	// quotaReserved 统计累计预占额度。
	quotaReserved *prometheus.CounterVec
	// quotaSettled 统计累计结算额度。
	quotaSettled *prometheus.CounterVec
	// cacheResult 统计响应缓存的查询结果。
	//
	// NOTE: result 标签取值 hit / miss / error。
	// 这是「缓存层是否真的在省成本」的唯一证据——
	// 没有它，缓存是否存在对运维是黑盒。
	cacheResult *prometheus.CounterVec
}

// New 创建指标集合并注册所有指标。
//
// 返回说明：
// - [*Metrics] 指标集合实例
func New() *Metrics {
	registry := prometheus.NewRegistry()

	m := &Metrics{
		registry: registry,
		requestTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_request_total",
				Help: "网关转发的请求总数",
			},
			[]string{"upstream", "path", "status"},
		),
		requestDuration: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "eatc_gateway_request_duration_seconds",
				Help:    "网关转发请求的延迟分布",
				Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120},
			},
			[]string{"upstream", "path"},
		),
		firstTokenLatency: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "eatc_gateway_first_token_seconds",
				Help:    "流式响应首 token 延迟（Time To First Token）",
				Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
			},
			[]string{"upstream", "path"},
		),
		rateLimited: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_rate_limited_total",
				Help: "被限流拒绝的请求数",
			},
			[]string{"upstream"},
		),
		maxTokensClamped: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_max_tokens_clamped_total",
				Help: "被按策略裁剪单请求输出 Token 上限的请求数",
			},
			[]string{"upstream"},
		),
		authRejected: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_auth_rejected_total",
				Help: "被入口鉴权拒绝的请求数",
			},
			[]string{"upstream", "reason"},
		),
		injectionDetected: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_injection_detected_total",
				Help: "检出提示词注入痕迹的请求数",
			},
			[]string{"upstream", "category", "action", "source"},
		),
		agentBlocked: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_agent_blocked_total",
				Help: "被智能体熔断拦下的请求数",
			},
			[]string{"upstream", "reason"},
		),
		circuitOpen: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_circuit_open_total",
				Help: "熔断器打开的累计次数",
			},
			[]string{"upstream"},
		),
		retryTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_retry_total",
				Help: "上游重试的累计次数（同一上游再次尝试）",
			},
			[]string{"upstream"},
		),
		requestTooLarge: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_request_too_large_total",
				Help: "因请求体超过入口硬上限而被拒绝的累计次数",
			},
			[]string{"upstream"},
		),
		tokenUsage: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_token_usage_total",
				Help: "Token 消耗量，direction 标签区分 input/output/cached/cache_write/reasoning",
			},
			[]string{"upstream", "model", "direction"},
		),
		inFlight: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "eatc_gateway_in_flight_requests",
				Help: "当前在途请求数（并发连接数）",
			},
			[]string{"upstream"},
		),
		gatewayUp: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "eatc_gateway_up",
				Help: "网关存活状态，1 表示存活",
			},
		),
		upstreamHealth: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "eatc_gateway_upstream_health",
				Help: "上游健康状态，1 表示可用，0 表示熔断中",
			},
			[]string{"upstream"},
		),
		quotaExceeded: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_quota_exceeded_total",
				Help: "因额度不足被拒绝的请求数",
			},
			[]string{"upstream"},
		),
		quotaError: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_quota_error_total",
				Help: "额度层异常次数（不含额度不足）",
			},
			[]string{"upstream"},
		),
		quotaReserved: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_quota_reserved_total",
				Help: "累计预占额度",
			},
			[]string{"upstream"},
		),
		quotaSettled: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_quota_settled_total",
				Help: "累计结算额度（按真实用量）",
			},
			[]string{"upstream"},
		),
		cacheResult: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "eatc_gateway_cache_result_total",
				Help: "响应缓存查询结果，result 标签取值 hit/miss/error",
			},
			[]string{"result"},
		),
	}

	registry.MustRegister(
		m.requestTotal,
		m.requestDuration,
		m.firstTokenLatency,
		m.rateLimited,
		m.maxTokensClamped,
		m.authRejected,
		m.injectionDetected,
		m.agentBlocked,
		m.circuitOpen,
		m.tokenUsage,
		m.inFlight,
		m.gatewayUp,
		m.upstreamHealth,
		m.quotaExceeded,
		m.quotaError,
		m.quotaReserved,
		m.quotaSettled,
		m.cacheResult,
	)
	m.gatewayUp.Set(1)
	return m
}

// Observe 记录一次请求的结果。
//
// 参数说明：
// - upstream: [string] 上游名称
// - path: [string] 请求路径
// - status: [int] HTTP 状态码
// - latency: [time.Duration] 请求耗时
func (m *Metrics) Observe(upstream, path string, status int, latency time.Duration) {
	m.requestTotal.WithLabelValues(upstream, path, strconv.Itoa(status)).Inc()
	m.requestDuration.WithLabelValues(upstream, path).Observe(latency.Seconds())
}

// ObserveFirstToken 记录流式响应的首 token 延迟。
//
// 参数说明：
// - upstream: [string] 上游名称
// - path: [string] 请求路径
// - latency: [time.Duration] 首 token 延迟
func (m *Metrics) ObserveFirstToken(upstream, path string, latency time.Duration) {
	m.firstTokenLatency.WithLabelValues(upstream, path).Observe(latency.Seconds())
}

// AddTokens 记录 Token 消耗量。
//
// 参数说明：
// - upstream: [string] 上游名称
// - model: [string] 模型名
// - inputTokens: [int] 输入 Token 数（含缓存命中与缓存写入部分）
// - outputTokens: [int] 输出 Token 数
// - cachedTokens: [int] 缓存命中（读缓存）的 Token 数
// - cacheWriteTokens: [int] 缓存写入的 Token 数
// - reasoningTokens: [int] 推理 Token 数
//
// 说明：
//
//	只有拿到真实 usage 才调用本方法。上游未返回 usage 时不调用，
//
// 绝不用估算值冒充真实消耗。
//
// IMPORTANT: direction 标签把 Token 拆成五个维度，
//
//	这是「成本能算对」的前提——
//	读缓存（≈0.1x）、写缓存（≈1.25x）、普通输入（1x）、
//	输出（1x）、推理（已含在输出内）单价各不相同，
//	混成一坨就必然算错账。
//
//	生活化比喻：同样是一杯水，
//	从水龙头接的是全价，自带水杯续杯是会员价，
//	第一次办卡要交年费——三件事三套价，绝不能合并成「一杯水」。
func (m *Metrics) AddTokens(
	upstream, model string,
	inputTokens, outputTokens, cachedTokens, cacheWriteTokens, reasoningTokens int,
) {
	// NOTE: 缓存命中率由 PromQL 计算：rate(cached) / rate(input)。
	if inputTokens > 0 {
		m.tokenUsage.WithLabelValues(upstream, model, "input").Add(float64(inputTokens))
	}
	if outputTokens > 0 {
		m.tokenUsage.WithLabelValues(upstream, model, "output").Add(float64(outputTokens))
	}
	if cachedTokens > 0 {
		m.tokenUsage.WithLabelValues(upstream, model, "cached").Add(float64(cachedTokens))
	}
	if cacheWriteTokens > 0 {
		m.tokenUsage.WithLabelValues(upstream, model, "cache_write").Add(float64(cacheWriteTokens))
	}
	if reasoningTokens > 0 {
		m.tokenUsage.WithLabelValues(upstream, model, "reasoning").Add(float64(reasoningTokens))
	}
}

// IncInFlight 增加在途请求计数。
//
// 参数说明：
// - upstream: [string] 上游名称
func (m *Metrics) IncInFlight(upstream string) {
	m.inFlight.WithLabelValues(upstream).Inc()
}

// DecInFlight 减少在途请求计数。
//
// 参数说明：
// - upstream: [string] 上游名称
func (m *Metrics) DecInFlight(upstream string) {
	m.inFlight.WithLabelValues(upstream).Dec()
}

// IncRateLimited 记录一次限流拒绝。
//
// 参数说明：
// - upstream: [string] 上游名称
func (m *Metrics) IncRateLimited(upstream string) {
	m.rateLimited.WithLabelValues(upstream).Inc()
}

// IncMaxTokensClamped 记录一次按策略裁剪单请求输出 Token 上限。
//
// 参数说明：
// - upstream: [string] 上游名称
func (m *Metrics) IncMaxTokensClamped(upstream string) {
	m.maxTokensClamped.WithLabelValues(upstream).Inc()
}

// IncAuthRejected 记录一次入口鉴权拒绝。
//
// 参数说明：
//   - upstream: [string] 上游名称
//   - reason: [string] 拒绝原因（missing_credential / invalid_credential /
//     catalog_unavailable）
func (m *Metrics) IncAuthRejected(upstream, reason string) {
	m.authRejected.WithLabelValues(upstream, reason).Inc()
}

// IncInjectionDetected 记录一次提示词注入检出。
//
// 参数说明：
//   - upstream: [string] 上游名称
//   - category: [string] 注入类别
//   - action: [string] 处置动作：logged（仅记录）/ blocked（已阻断）
//   - source: [string] 载荷来源：message / tool_result / tool_def / raw
func (m *Metrics) IncInjectionDetected(upstream, category, action, source string) {
	m.injectionDetected.WithLabelValues(upstream, category, action, source).Inc()
}

// IncAgentBlocked 记录一次被智能体熔断拦下的请求。
//
// 参数说明：
// - upstream: [string] 上游名称
// - reason: [string] 拒绝原因：agent_disabled / blocklist_unavailable
func (m *Metrics) IncAgentBlocked(upstream, reason string) {
	m.agentBlocked.WithLabelValues(upstream, reason).Inc()
}

// IncCircuitOpen 记录一次熔断触发。
//
// 参数说明：
// - upstream: [string] 上游名称
func (m *Metrics) IncCircuitOpen(upstream string) {
	m.circuitOpen.WithLabelValues(upstream).Inc()
}

// IncRetry 记录一次上游重试。
//
// 参数说明：
// - upstream: [string] 上游名称
//
// 说明：
//
//	重试意味着同一个上游被真实调用了多次，
//	上游消耗与网关账目之间存在放大关系，
//	这个指标是判断「重试是否值得」的量化依据。
func (m *Metrics) IncRetry(upstream string) {
	m.retryTotal.WithLabelValues(upstream).Inc()
}

// IncRequestTooLarge 记录一次因请求体超限被拒绝的请求。
//
// 参数说明：
// - upstream: [string] 上游名称
//
// 说明：
//
//	超限请求在入口就被拦下，没有转发给上游，
//	因此它不计入上游的失败统计（那会误伤上游的健康度）。
func (m *Metrics) IncRequestTooLarge(upstream string) {
	m.requestTooLarge.WithLabelValues(upstream).Inc()
}

// IncQuotaExceeded 记录一次因额度不足被拒绝的请求。
//
// 参数说明：
// - upstream: [string] 上游名称
func (m *Metrics) IncQuotaExceeded(upstream string) {
	m.quotaExceeded.WithLabelValues(upstream).Inc()
}

// IncQuotaError 记录一次额度层异常（非额度不足导致的失败）。
//
// 参数说明：
// - upstream: [string] 上游名称
func (m *Metrics) IncQuotaError(upstream string) {
	m.quotaError.WithLabelValues(upstream).Inc()
}

// 缓存查询结果标签取值。
const (
	// CacheResultHit 表示命中缓存。
	CacheResultHit = "hit"
	// CacheResultMiss 表示未命中缓存（正常回源）。
	CacheResultMiss = "miss"
	// CacheResultError 表示缓存层故障（Redis 不可用等），已降级为回源。
	CacheResultError = "error"
)

// IncCacheResult 记录一次响应缓存查询结果。
//
// 参数说明：
// - result: [string] 取值 hit / miss / error
//
// 说明：
//
//	命中率用 PromQL 计算：
//
//	rate(eatc_gateway_cache_result_total{result="hit"}[5m])
//	  / rate(eatc_gateway_cache_result_total{result=~"hit|miss"}[5m])
//
//	error 单独计数：缓存层故障会静默降级为回源，
//	如果混进 miss 分母，命中率会被故障期拉低，
//	看起来像「缓存效果差」，实际是「缓存挂了」。
func (m *Metrics) IncCacheResult(result string) {
	m.cacheResult.WithLabelValues(result).Inc()
}

// AddQuotaReserved 记录一次额度预占。
//
// 参数说明：
// - upstream: [string] 上游名称
// - cost: [int64] 预占额度
func (m *Metrics) AddQuotaReserved(upstream string, cost int64) {
	m.quotaReserved.WithLabelValues(upstream).Add(float64(cost))
}

// AddQuotaSettled 记录一次额度结算。
//
// 参数说明：
// - upstream: [string] 上游名称
// - cost: [int64] 实际消耗额度
func (m *Metrics) AddQuotaSettled(upstream string, cost int64) {
	m.quotaSettled.WithLabelValues(upstream).Add(float64(cost))
}

// SetUpstreamHealth 设置上游健康状态。
//
// 参数说明：
// - upstream: [string] 上游名称
// - healthy: [bool] 是否健康
func (m *Metrics) SetUpstreamHealth(upstream string, healthy bool) {
	if healthy {
		m.upstreamHealth.WithLabelValues(upstream).Set(1)
		return
	}
	m.upstreamHealth.WithLabelValues(upstream).Set(0)
}

// Handler 返回暴露指标的 HTTP Handler。
//
// 返回说明：
// - [http.Handler] 指标 Handler
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}
