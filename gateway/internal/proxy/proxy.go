// Package proxy 实现网关数据面入口的核心转发逻辑。
//
// 职责边界（对齐 PRD 中 Higress 的定位，本机以自研方式平替）：
//   - 统一入口与路径路由
//   - x-request-id 注入与透传
//   - SSE 流式透明转发
//   - 网络层限流与熔断
//   - 入口流量指标
//
// 不负责（由下游组件承担）：模型协议适配、模型名映射、供应商鉴权、Token 计费。
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/agentguard"
	"github.com/magicCzc/EATC/gateway/internal/authn"
	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/guardrails"
	"github.com/magicCzc/EATC/gateway/internal/obsv"
	"github.com/magicCzc/EATC/gateway/internal/otlp"
	"github.com/magicCzc/EATC/gateway/internal/quota"
	"github.com/magicCzc/EATC/gateway/internal/redisx"
	"github.com/magicCzc/EATC/gateway/internal/respcache"
	"github.com/magicCzc/EATC/gateway/internal/routing"
	"github.com/magicCzc/EATC/gateway/internal/telemetry"
	"github.com/magicCzc/EATC/gateway/internal/tplimit"
	"github.com/magicCzc/EATC/gateway/internal/trace"
)

// Handler 是网关的 HTTP 入口处理器。
type Handler struct {
	// cfg 是生效配置。
	cfg *config.Config
	// log 是结构化日志器。
	log *slog.Logger
	// metrics 是指标集合。
	metrics *obsv.Metrics
	// limiters 是按调用方维度维护的令牌桶集合。
	limiters *keyedLimiter
	// breakers 是按上游名称维护的熔断器集合。
	breakers *breakerSet
	// retryPolicy 是重试与退避策略。
	//
	// 说明：
	//
	//	重试（同一上游再试一次）与降级（换上游）是两个独立维度：
	//	重试解决瞬时故障（连接重置、502/503），
	//	降级解决上游不可用（配额耗尽、区域故障）。
	//	策略关闭时 canRetry 恒返回 false，行为与未引入本能力完全一致。
	retryPolicy *retryPolicy
	// inflight 是按上游名称维护的并发限流器。
	//
	// 说明：
	//
	//	限流（RPM/TPM）管的是「一段时间内发多少」，
	//	这个管的是「此刻同时压多少」——
	//	只有速率限制没有并发限制时，
	//	慢上游会被瞬间堆积的请求压垮。
	inflight *inflightLimiter
	// proxies 缓存按上游名称建立的 ReverseProxy，避免每请求重复构造。
	proxies map[string]*httputil.ReverseProxy
	// proxiesMu 保护 proxies 的并发访问。
	proxiesMu sync.RWMutex
	// quota 是额度守卫，为 nil 表示额度层未启用。
	quota *quotaGuard
	// tpmlimit 是 TPM/RPM 策略限流器，为 nil 表示未启用。
	tpmlimit *tplimit.Limiter
	// reporter 是用量事件上报器，为 nil 表示不上报。
	reporter *telemetry.Reporter
	// respcache 是精确键响应缓存，为 nil 表示未启用。
	respcache *respcache.Cache
	// routes 是控制面下发的路由规则表，为 nil 表示不做控制面路由决策。
	//
	// 说明：为 nil 时网关退化为「路径前缀 → 单一上游」的静态路由，
	// 行为与控制面路由引入前完全一致。
	routes *routing.Table
	// verifier 是入口凭证校验器，为 nil 表示不做凭证有效性校验。
	//
	// 说明：
	//
	//	为 nil 时只按调用方身份分桶（限流/额度隔离），但不校验凭证真伪。
	//	注入后，声明 auth_required 的路由会拒绝未携带或无效凭证的请求。
	verifier *authn.Verifier
	// agentGuard 是智能体熔断判定器，为 nil 表示不做熔断。
	//
	// 说明：
	//
	//	为 nil 时不识别智能体身份，行为与熔断引入前完全一致。
	//	注入后，声明了 X-Eatc-Agent 且命中禁用名单的请求会被拒绝。
	agentGuard *agentguard.Verifier
	// spanExporter 是 OTLP 链路追踪导出器，为 nil 表示不导出 span。
	//
	// 说明：
	//
	//	为 nil 时 ServeHTTP 不构造 span 骨架、不注册结算 defer，
	//	行为与链路追踪引入前完全一致（零开销）。
	//	注入后，每个请求在退出时结算一条 span，
	//	覆盖成功、拒绝与响应中断全部退出路径。
	spanExporter *otlp.Exporter
}

// NewHandler 创建网关处理器。
//
// 参数说明：
// - cfg: [*config.Config] 生效配置
// - log: [*slog.Logger] 日志器
// - metrics: [*obsv.Metrics] 指标集合
// - quotaStore: [quota.Store] 额度存储，为 nil 表示额度层未启用
// - registry: [*quota.Registry] 租户规则注册表，为 nil 表示单租户静态模式
// - reporter: [*telemetry.Reporter] 用量事件上报器，为 nil 表示不上报
// - tpmlimiter: [*tplimit.Limiter] TPM/RPM 策略限流器，为 nil 表示未启用
// - cache: [*respcache.Cache] 响应缓存，为 nil 表示未启用
//
// 返回说明：
// - [*Handler] 网关处理器实例
func NewHandler(
	cfg *config.Config,
	log *slog.Logger,
	metrics *obsv.Metrics,
	quotaStore quota.Store,
	registry *quota.Registry,
	reporter *telemetry.Reporter,
	tpmlimiter *tplimit.Limiter,
	cache *respcache.Cache,
) *Handler {
	h := &Handler{
		cfg:       cfg,
		log:       log,
		metrics:   metrics,
		limiters:  newKeyedLimiter(),
		breakers:  newBreakerSet(),
		proxies:   make(map[string]*httputil.ReverseProxy),
		reporter:  reporter,
		tpmlimit:  tpmlimiter,
		respcache: cache,
		// 重试策略：配置非法时自动收敛为安全取值，不会让网关起不来。
		retryPolicy: newRetryPolicy(cfg.Retry),
	}

	// 并发限流器：按上游维度限制同时在途的请求数。
	//
	// NOTE: 未配置 max_concurrent 的上游不受限制，
	// 保证默认配置下行为不变。
	inflightLimits := make(map[string]int, len(cfg.Upstreams))
	for _, up := range cfg.Upstreams {
		if up.MaxConcurrent > 0 {
			inflightLimits[up.Name] = up.MaxConcurrent
		}
	}
	h.inflight = newInflightLimiter(inflightLimits)

	// 额度守卫：仅在启用且存储可用时创建。
	if cfg.Quota.Enabled && quotaStore != nil {
		weights := quota.CostWeights{
			Input:      cfg.Quota.InputWeight,
			Output:     cfg.Quota.OutputWeight,
			Cached:     cfg.Quota.CachedWeight,
			CacheWrite: cfg.Quota.CacheWriteWeight,
		}
		h.quota = newQuotaGuard(
			quotaStore,
			log,
			metrics,
			registry,
			QuotaPolicy{
				Enabled:     true,
				Limit:       cfg.Quota.Limit,
				Namespace:   cfg.Quota.Namespace,
				SubjectID:   cfg.Quota.SubjectID,
				Class:       cfg.Quota.Class,
				FailOpen:    cfg.Quota.FailOpen,
				ReserveCost: cfg.Quota.ReserveCost,
			},
			weights,
			cfg.Quota.ReservationTTL,
		)
	}

	// 预热：为每个上游建立 ReverseProxy。
	// IMPORTANT: SSE 场景必须设置 FlushInterval 为 -1，即收到即刷，
	// 否则流式响应会被缓冲，客户端拿不到逐字返回。
	for _, up := range cfg.Upstreams {
		h.proxies[up.Name] = h.buildProxy(up)
	}
	return h
}

// WithRoutes 注入控制面下发的路由规则表。
//
// 参数说明：
//   - table: [*routing.Table] 路由规则表，nil 表示不做控制面路由决策
//
// 说明：
//
//	注入后，网关按请求里的逻辑模型名查候选部署链，
//	执行「优先级分组 + 组内加权随机 + 失败降级」。
//	未注入时行为与控制面路由引入前完全一致（静态单上游路由）。
func (h *Handler) WithRoutes(table *routing.Table) {
	h.routes = table
}

// WithVerifier 注入入口凭证校验器。
//
// 参数说明：
//   - verifier: [*authn.Verifier] 凭证校验器，nil 表示不校验凭证有效性
//
// 说明：
//
//	注入后，配置中 auth_required 为 true 的路由会先校验凭证再放行。
//	未注入时保持原有行为（凭证只用于身份分桶，不校验真伪）。
func (h *Handler) WithVerifier(verifier *authn.Verifier) {
	h.verifier = verifier
}

// WithAgentGuard 注入智能体熔断判定器。
//
// 参数说明：
//   - guard: [*agentguard.Verifier] 熔断判定器，nil 表示不熔断
//
// 说明：
//
//	注入后，调用方在 X-Eatc-Agent 头里声明的智能体标识
//	会与控制面下发的禁用名单核对，命中即拒绝。
//	未注入时行为与熔断引入前完全一致（不识别智能体身份）。
func (h *Handler) WithAgentGuard(guard *agentguard.Verifier) {
	h.agentGuard = guard
}

// WithSpanExporter 注入 OTLP 链路追踪导出器。
//
// 参数说明：
//   - exp: [*otlp.Exporter] 导出器，nil 表示不导出链路 span
//
// 说明：
//
//	注入后，每个请求在退出时结算一条 span（W3C Trace Context
//	的 trace_id/span_id 已在入口解析），投递由导出器异步完成，
//	不影响转发链路。
//	未注入时行为与链路追踪引入前完全一致——
//	不构造 span、不注册结算 defer、不投递（零开销）。
func (h *Handler) WithSpanExporter(exp *otlp.Exporter) {
	h.spanExporter = exp
}

// WithSharedBreaker 启用跨副本共享熔断器。
//
// 参数说明：
//   - client: [*redisx.Client] Redis 客户端
//
// 说明：
//
//	注入后，熔断状态不再存进程内存，改存 Redis（Lua 脚本原子执行），
//	多副本共享同一份失败计数与半开探测名额——
//	否则每个副本各数各的失败，实际阈值被放大成「副本数 × 配置阈值」。
//	未注入时保持本地熔断（行为与引入前完全一致）。
func (h *Handler) WithSharedBreaker(client *redisx.Client) {
	h.breakers.setShared(newSharedBreaker(
		client,
		h.cfg.CircuitBreaker.KeyPrefix,
		h.cfg.CircuitBreaker,
		h.log,
	))
}

// buildProxy 为单个上游构造 ReverseProxy。
//
// 参数说明：
// - up: [config.UpstreamConfig] 上游配置
//
// 返回说明：
// - [*httputil.ReverseProxy] 反向代理实例
func (h *Handler) buildProxy(up config.UpstreamConfig) *httputil.ReverseProxy {
	target, err := url.Parse(up.Target)
	if err != nil {
		// 配置错误属于启动期问题，此处降级为不可用代理，由健康检查暴露。
		h.log.Error("解析上游地址失败", "upstream", up.Name, "target", up.Target, "error", err)
		return &httputil.ReverseProxy{Director: func(r *http.Request) {}}
	}

	// 解析上游响应体的空闲超时。
	//
	// 说明：
	//	0 → 用内置默认值；负数 → 显式关闭保护。
	idleTimeout := resolveResponseIdleTimeout(up.ResponseIdleTimeout)

	rp := &httputil.ReverseProxy{
		Director: func(r *http.Request) {
			r.URL.Scheme = target.Scheme
			r.URL.Host = target.Host
			// 保留原始路径前缀，由路由规则决定是否剥离。
			r.Host = target.Host
			// 剥离路由前缀（strip_prefix）。
			//
			// 说明：
			//   上游地址可能自带路径（如 https://api.example.com/v1），
			//   而网关对外暴露的路径前缀（/v1/）不该再叠一层。
			//
			// IMPORTANT: 前缀来自请求作用域，不能在这里重新匹配路由——
			//   Director 拿到的是 ReverseProxy 克隆出来的请求，
			//   它的 URL 可能已被改写，重新匹配会命中错误的路由。
			if scope, ok := r.Context().Value(ctxKeyScope).(*requestScope); ok && scope.stripPrefix != "" {
				r.URL.Path = stripRoutePrefix(r.URL.Path, scope.stripPrefix)
			}
			// 渠道凭证替换：调用方带的是 EATC 自签的应用凭证，
			// New API 不认识它——本架构里 New API 只承担渠道凭证层职责。
			// IMPORTANT: 替换发生在转发层，调用方凭证不进入 New API，
			// 避免业务方凭证扩散到下游组件。
			if up.Credential != "" {
				r.Header.Set("Authorization", "Bearer "+up.Credential)
				// 调用方可能用 X-Api-Key 传凭证，替换后必须清掉，
				// 否则 New API 可能优先读它而拿到 EATC 凭证。
				r.Header.Del("X-Api-Key")
			}
			// 把统一请求 ID 写进请求体 metadata。
			// IMPORTANT: 头部透传不可靠——New API 不转发自定义头给上游，
			// 而 metadata 会随请求体一路传到 LiteLLM，是跨组件关联最稳定的载体。
			injectRequestIDMetadata(r)
		},
		Transport: buildUpstreamTransport(up),
		// FlushInterval 为 -1 时不使用任何缓冲，实时转发流式响应。
		FlushInterval: -1,
		// ModifyResponse 过滤内部实现细节的头与错误体，避免泄漏给业务方。
		//
		// IMPORTANT: 顺序必须是「sanitizeErrorBody → 取 detail 记日志 →
		// filterInternalHeaders」：
		//   1. internalDetailHeader 由 sanitizeErrorBody 写入
		//      （原始错误 message 的载体），取日志必须在它之后；
		//   2. filterInternalHeaders 负责删掉该头，必须最后执行，
		//      否则头会随响应泄漏给业务方（既修的顺序缺陷）。
		ModifyResponse: func(resp *http.Response) error {
			// 第一步：清洗错误体——把原始错误 message 挂到内部头。
			sanitizeErrorBody(resp)
			// 第二步：原始错误细节取出来过 PII 护栏后记日志。
			// NOTE: detail 是上游把请求原文（可能含手机号/身份证）拼进
			// 错误消息后回显的内容，落日志前必须脱敏（P2-3）。
			if detail := resp.Header.Get(internalDetailHeader); detail != "" {
				cleanDetail, hits := guardrails.SanitizeText(detail)
				h.log.Warn("上游返回错误",
					"upstream", up.Name, "status", resp.StatusCode,
					"detail", cleanDetail, "pii_hits", hits)
			}
			// 第三步：剔除内部头与上游透传的实现细节头。
			filterInternalHeaders(resp.Header)
			// 第四步：给响应体套上空闲超时。
			//
			// WHY 放在这里：
			//	响应头已到、正要开始复制响应体，
			//	是套读取超时的唯一正确时机。
			//
			// WHY 用空闲超时而非总时长：
			//	SSE 流式响应可能持续很久，
			//	总时长会误杀；空闲超时只在上游「本该吐数据却没吐」时触发。
			wrapIdleTimeoutBody(resp, idleTimeout, func() {
				// 标记到请求作用域：空闲超时发生时响应头已发出，
				// 状态码是 200，按状态码判定会把截断的响应记成成功。
				// 有了这个标记才能把它计入熔断与遥测。
				//
				// NOTE: resp.Request 理论上非 nil（ReverseProxy 填充），
				// 但仍做 nil 检查——回调里 panic 会让整个请求崩掉，
				// 代价远大于收益。
				if resp.Request != nil {
					if s, ok := resp.Request.Context().
						Value(ctxKeyScope).(*requestScope); ok {
						s.upstreamIdleTimedOut = true
					}
					h.log.Warn("上游响应体空闲超时",
						"upstream", up.Name,
						"path", resp.Request.URL.Path,
						"idle_timeout", idleTimeout.String())
					return
				}
				h.log.Warn("上游响应体空闲超时",
					"upstream", up.Name,
					"idle_timeout", idleTimeout.String())
			})
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// 错误细节只进日志，不进响应体。
			// 响应体是给业务方看的，上游错误信息可能含内部拓扑或凭证片段。
			h.log.Error("上游请求失败", "upstream", up.Name, "path", r.URL.Path, "error", err)
			// IMPORTANT: 必须用 OpenAI 形状的错误体。
			// 上游返回 4xx/5xx 时走 ModifyResponse → 已经是 OpenAI 形状；
			// 若这里用 EATC 统一结构，同一个网关会吐出两种错误格式，
			// OpenAI SDK 读 error.message 拿到空值，
			// 业务方只看到 "unknown error"，排障信息全丢。
			requestID := strings.TrimSpace(r.Header.Get(HeaderRequestID))
			writeOpenAIError(w, http.StatusBadGateway, errTypeAPI,
				"upstream_unavailable",
				"上游服务暂时不可用，请稍后重试", requestID)
		},
	}
	return rp
}

// filterInternalHeaders 移除上游透传的内部实现细节响应头。
//
// 参数说明：
// - h: [http.Header] 响应头
//
// 说明：
//
//	LiteLLM 会把供应商响应头以 llm_provider- 前缀原样透传出去
//	（如 Llm_provider-X-Request-Id）。这类头属于组件内部实现细节，
//	对业务方无意义且会泄漏上游拓扑，统一在入口层剔除。
func filterInternalHeaders(h http.Header) {
	for name := range h {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "llm_provider-") {
			h.Del(name)
		}
	}
	// 内部细节头只服务于服务端日志，绝不能回传客户端。
	h.Del(internalDetailHeader)
}

// ServeHTTP 是网关的入口方法，实现为标准 http.Handler。
//
// 参数说明：
// - w: [http.ResponseWriter] 响应写入器
// - r: [*http.Request] 请求
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	// 1. 生成并注入请求标识集合。
	// request_id 逻辑请求级（跨尝试稳定，用于观测关联）；
	// attempt_id 单次尝试级（额度预占的幂等键，防重试放大超卖）。
	ids := resolveRequestIDs(r)
	requestID := ids.RequestID
	r.Header.Set(HeaderRequestID, requestID)
	r.Header.Set(HeaderAttemptID, ids.AttemptID)
	if ids.Consumer != "" {
		r.Header.Set(HeaderConsumer, ids.Consumer)
	}

	// 1.1 解析调用链追踪上下文（P4-3）。
	//
	// 说明：
	//   沿用业务侧传来的 W3C traceparent，把网关这一跳接进同一条链；
	//   没有追踪头时开启新链，不因为追踪缺失而拒绝请求。
	//
	// IMPORTANT: tracestate 只在客户端确实传了时才回写，
	// 不能凭空造一个空值塞进下游请求头。
	//
	// IMPORTANT: 响应头在这里就写好，不能等到转发阶段再写。
	// 鉴权拒绝、路由未匹配、限流这些「提前返回」的路径，
	// 同样需要带上追踪标识——否则最需要排查的失败请求反而没有链路线索。
	traceCtx, traceState := trace.FromRequest(
		r.Header.Get(trace.HeaderTraceParent),
		r.Header.Get(trace.HeaderTraceState),
	)
	r.Header.Set(trace.HeaderTraceParent, traceCtx.TraceParent())
	w.Header().Set(trace.HeaderTraceParent, traceCtx.TraceParent())
	if traceState != "" {
		r.Header.Set(trace.HeaderTraceState, traceState)
	}

	// 用量事件基线：无论请求走哪条路径都会带着这份基线上报。
	//
	// IMPORTANT: 上报是「尽力而为」的观测行为，
	// 绝不能因为上报失败而影响业务响应，因此这里只组装不发送。
	base := h.newBaseEvent(ids, traceCtx.TraceID, start)
	// 端点类别：由请求路径判定，是贯穿全链路的公共维度。
	//
	// WHY 放在基线上：
	//	基线会被所有后续事件继承（含重试产生的失败尝试），
	//	放在这里保证每一条遥测都带同一类别。
	base.Class = deriveClass(r.URL.Path)

	// 1.0.1 链路追踪 span 骨架（OTLP/HTTP JSON，traceCtx 已解析）。
	//
	// WHY 放在这里（traceCtx 解析之后、第一个提前返回之前）：
	//   鉴权拒绝、路由未匹配、限流这些「提前返回」的失败路径，
	//   恰恰是最需要链路证据的请求，span 必须覆盖全部退出路径；
	//   而 base.Class 在这里已就绪，结算时直接可取。
	//
	// IMPORTANT: spanExporter 为 nil 时整块跳过——
	//   不包裹响应写入器、不注册 defer、不构造、不投递，
	//   行为与链路追踪引入前完全一致（零开销）。
	//
	// NOTE: spanRoute/spanModel/spanUpstream 必须在 defer 之前声明，
	//   Go 闭包只能捕获「已声明」的变量（作用域从声明处开始），
	//   而它们要在请求推进中才被逐段赋值。
	var (
		// spanRoute 是 http.route 属性取值，路由命中后更新为路由前缀。
		spanRoute string
		// spanModel 是 model 属性取值，元信息采集后更新为逻辑模型名。
		spanModel string
		// spanUpstream 是 upstream 属性取值，转发完成后更新为最终上游名。
		spanUpstream string
	)
	if h.spanExporter != nil {
		span := &otlp.Span{
			TraceID:      traceCtx.TraceID,
			SpanID:       traceCtx.SpanID,
			ParentSpanID: traceCtx.ParentSpanID,
			// span 名先用请求路径；路由命中后的模板见 http.route 属性。
			Name: r.URL.Path,
			Kind: otlp.SpanKindServer,
			// Start 取请求进入时刻，与遥测/指标的计时基准同源。
			Start: start,
		}
		// 用 statusRecorder 包裹响应写入器，所有退出路径统一拿到
		// 最终状态码（拒绝路径在转发阶段之前就已写状态码）。
		//
		// NOTE: statusRecorder 已实现 http.Flusher 并逐层委托，
		//   SSE 流式响应的实时性不受包裹影响。
		sw := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		w = sw
		defer func() {
			rec := recover()
			span.End = time.Now()

			// 组装 attributes：取得到的维度尽力带上（尽力而为口径）。
			route := spanRoute
			if route == "" {
				// 路由未命中（提前返回）：退回完整请求路径。
				route = r.URL.Path
			}
			attrs := []otlp.Attribute{
				otlp.StringAttribute("http.method", r.Method),
				otlp.StringAttribute("http.route", route),
			}
			if base.Class != "" {
				attrs = append(attrs, otlp.StringAttribute("class", base.Class))
			}
			if spanModel != "" {
				attrs = append(attrs, otlp.StringAttribute("model", spanModel))
			}
			if spanUpstream != "" {
				attrs = append(attrs, otlp.StringAttribute("upstream", spanUpstream))
			}
			attrs = append(attrs,
				otlp.StringAttribute("status", strconv.Itoa(sw.status)))

			// 响应中断归因：空闲超时与响应体截断都发生在响应头写出
			// 之后，状态码可能是 200，必须独立判定
			// （对齐遥测侧 emitCompleted 的判定口径）。
			//
			// NOTE: r 在下方会被 WithContext 重新赋值，闭包捕获的是
			//   变量本身，这里读到的一定是带 scope 的最新请求。
			abortReason := ""
			if s, ok := r.Context().Value(ctxKeyScope).(*requestScope); ok {
				switch {
				case s.upstreamIdleTimedOut:
					abortReason = "upstream_idle_timeout"
				case s.upstreamBodyAborted:
					abortReason = "upstream_body_aborted"
				}
			}
			if rec != nil && abortReason == "" {
				// 非中断类 panic：用 panic 值归因。
				abortReason = fmt.Sprint(rec)
			}
			if abortReason != "" {
				attrs = append(attrs, otlp.StringAttribute("error.type", abortReason))
			}
			span.Attributes = attrs

			// span 状态映射（对齐 OTel 服务端 span 语义约定）：
			//   panic / 响应中断 / 5xx → Error；
			//   2xx/3xx → Ok；
			//   4xx → Unset（调用方问题，不算网关这一跳失败）。
			switch {
			case rec != nil || abortReason != "" || sw.status >= 500:
				span.StatusCode = otlp.StatusCodeError
			case sw.status >= 200 && sw.status < 400:
				span.StatusCode = otlp.StatusCodeOk
			default:
				span.StatusCode = otlp.StatusCodeUnset
			}

			// 投递（非阻塞，队列满由导出器内部丢弃并记 Warn）。
			h.spanExporter.Record(*span)

			if rec != nil {
				// IMPORTANT: 原样 re-panic，绝不能吞掉——
				//   ErrAbortHandler 的「中断客户端连接」语义是正确性要求：
				//   吞掉它 net/http 会补写 chunked 结束块，
				//   客户端会把截断的响应当成完整内容（静默截断比崩溃更糟）。
				//   非中断类 panic 同样必须继续上抛，交由服务器恢复点处理。
				panic(rec)
			}
		}()
	}

	// 2.0 解析智能体身份声明（P4-7）。
	//
	// 说明：
	//
	//	调用方在 X-Eatc-Agent 头里声明自己的智能体标识。
	//	这是「声明式身份」——对应治理要求的「事中透明披露」：
	//	智能体应当主动披露身份，而不是靠平台猜。
	//
	//	声明天然可伪造，所以它只是「线索」而非「凭证」：
	//	  - 租户归属来自凭证鉴权结果（可信）；
	//	  - slug 来自请求头（需与注册表/禁用名单核对）。
	//
	// IMPORTANT: 身份解析无条件进行，与熔断开关解耦——
	// 关掉熔断不等于关掉留痕，否则审计流水会凭空缺一段。
	base.AgentSlug = agentguard.SanitizeSlug(r.Header.Get(agentguard.HeaderAgent))

	// 2. 匹配路由。
	route := h.cfg.FindRoute(r.URL.Path)
	if route == nil {
		writeOpenAIError(w, http.StatusNotFound, errTypeInvalidRequest,
			"invalid_route", "未匹配到路由", requestID)
		h.emitRejected(base, http.StatusNotFound, "invalid_route")
		return
	}
	// 命中路由：span 的 http.route 属性用路由前缀（模板），
	// 比完整路径更聚合，也和「路由维度」的观测口径一致。
	spanRoute = route.PathPrefix

	// 请求作用域：用于采集模型名等元信息。
	// IMPORTANT: 必须挂在 context 上，ReverseProxy 内部会克隆请求，
	// 直接传指针无法跨到 Director 里。
	scope := &requestScope{}
	// 路由要求剥离前缀时，把前缀记到作用域上，
	// 由 Director 在转发前执行剥离。
	//
	// IMPORTANT: strip_prefix 此前定义了却从不生效——
	// 控制面/配置里打开它，上游收到的仍是带前缀的原始路径。
	if route.StripPrefix {
		scope.stripPrefix = route.PathPrefix
	}
	r = r.WithContext(context.WithValue(r.Context(), ctxKeyScope, scope))

	// 2.1 入口请求体硬上限。
	//
	// 说明：
	//
	//	这是网关的「体重秤」——在请求体进入系统之前就拦住超重的，
	//	而不是等它读完了才发现太大。
	//
	//	此前只有「降级重放上限」（10MB），它的语义是
	//	「超过就不做快照、降级不可用」，
	//	但请求体照样会被读完并转发给上游——
	//	超大的请求体依然会占满内存与带宽。
	//
	//	位置在路由匹配之后、鉴权之前：
	//	  - 超限请求是「格式非法」而非「无凭证」，
	//	    不该返回 401 让调用方误以为 Key 有问题；
	//	  - 超限请求不消耗任何鉴权与额度资源。
	//
	// IMPORTANT: 判定必须发生在「消耗任何资源」之前。
	//   超限请求不消耗额度、不建立上游连接、不占上游并发名额。
	//   单纯比较 Content-Length 头是拦不住 chunked 编码的
	//   （长度未知，只能边读边判），故内部还包了一层 MaxBytesReader。
	if limit := h.cfg.RequestLimits.MaxBodyBytes; limit > 0 {
		actual, err := h.enforceRequestBodyLimit(w, r, limit)
		if err != nil {
			h.rejectOversizedBody(w, r, route, base, requestID, limit, actual)
			return
		}
	}

	// 2.2 入口强制鉴权（P4-2）。
	//
	// 说明：
	//   - 位置在路由匹配之后、缓存查询之前：无效凭证的请求
	//     不应该命中响应缓存，也不应该消耗任何配额；
	//   - 只有声明 auth_required 的路由才校验，
	//     其余路由（如健康检查）保持开放。
	//
	// IMPORTANT: 鉴权失败时 emitRejected 仍会带上用量基线，
	// 保证「被拒绝的请求」在观测侧可查——这是安全审计的基本要求。
	if route.AuthRequired && h.verifier != nil {
		hasCred := strings.TrimSpace(r.Header.Get("Authorization")) != ""
		result := h.verifier.Verify(ids.Consumer, hasCred)
		if !result.Allowed {
			h.metrics.IncAuthRejected(route.Upstream, result.Reason)
			h.log.Warn("入口鉴权拒绝",
				"reason", result.Reason,
				"consumer", ids.Consumer,
				"path", r.URL.Path,
				"request_id", requestID)
			switch result.Reason {
			case "catalog_unavailable":
				// 目录不可用：这是服务端问题，不是调用方凭证问题，
				// 返回 503 而不是 401，避免调用方误以为自己的 Key 错了。
				writeOpenAIError(w, http.StatusServiceUnavailable, errTypeAPI,
					"auth_service_unavailable", "鉴权服务暂不可用，请稍后重试", requestID)
				h.emitRejected(base, http.StatusServiceUnavailable, "auth_service_unavailable")
			case "missing_credential":
				writeOpenAIError(w, http.StatusUnauthorized, errTypeAuthentication,
					"missing_credential", "缺少 API Key，请提供 Authorization 头", requestID)
				h.emitRejected(base, http.StatusUnauthorized, "missing_credential")
			default:
				w.Header().Set("WWW-Authenticate", `Bearer realm="eatc"`)
				writeOpenAIError(w, http.StatusUnauthorized, errTypeAuthentication,
					"invalid_credential", "API Key 无效或已吊销", requestID)
				h.emitRejected(base, http.StatusUnauthorized, "invalid_credential")
			}
			return
		}
		// 鉴权通过：凭证记录里带租户归属，
		// 后续智能体熔断匹配键需要用它（见下方 2.3）。
		scope.tenantID = result.Entry.TenantID
	}

	// 2.3 智能体熔断判定（P4-7）。
	//
	// 说明：
	//   - 身份已在 2.0 解析，这里只做名单核对；
	//   - 位置在鉴权之后：匹配键是 (租户, slug)，
	//     租户归属来自凭证鉴权结果（可信），slug 来自请求头（声明）；
	//     鉴权之前做不了跨租户精确匹配；
	//   - 位置在缓存与额度之前：被熔断的智能体不应该命中缓存，
	//     也不应该消耗任何配额。
	//
	// IMPORTANT: 熔断只对「显式声明了智能体身份」的请求生效。
	// 不是所有调用都来自智能体，普通 SDK 调用不带这个头，
	// 不该被智能体治理规则误伤。
	//
	// NOTE: 实际判定在 captureRequestMeta 之后（见下方 2.4），
	// 因为审计流水需要模型名，而模型名来自请求体采集。
	scope.agentSlug = base.AgentSlug

	// 元信息采集必须早于额度预占：
	// 预占额度要按输入量与输出余量估算，这些信息只在请求体里。
	captureRequestMeta(r)
	// span 的 model 维度：与遥测同源（请求时的逻辑模型名）。
	spanModel = scope.model

	// 2.4 智能体熔断判定（P4-7）。
	//
	// 说明：
	//   - 身份已在 2.0 解析，这里只做名单核对；
	//   - 位置在鉴权之后：匹配键是 (租户, slug)，
	//     租户归属来自凭证鉴权结果（可信），slug 来自请求头（声明）；
	//     鉴权之前做不了跨租户精确匹配；
	//   - 位置在元信息采集之后：被拒事件要落成智能体行为审计流水，
	//     缺了模型名这条流水就不知道「这个智能体当时想调什么」；
	//   - 位置在缓存与额度之前：被熔断的智能体不应该命中缓存，
	//     也不应该消耗任何配额。
	if h.agentGuard != nil && scope.agentSlug != "" {
		tenantID := scope.tenantID
		result := h.agentGuard.Verify(tenantID, scope.agentSlug)
		if !result.Allowed {
			h.metrics.IncAgentBlocked(route.Upstream, result.Reason)
			h.log.Warn("智能体熔断拒绝",
				"reason", result.Reason,
				"agent_slug", scope.agentSlug,
				"tenant_id", tenantID,
				"path", r.URL.Path,
				"request_id", requestID)
			base.Model = scope.model
			// 熔断是即时拒绝，延迟就是从入口到拒绝点的耗时。
			base.LatencyMs = int(time.Since(start).Milliseconds())
			switch result.Reason {
			case "blocklist_unavailable":
				// 熔断名单不可用：服务端问题，返回 503 而不是 403，
				// 避免调用方误以为是自己被禁用了。
				writeOpenAIError(w, http.StatusServiceUnavailable, errTypeAPI,
					"agent_guard_unavailable", "智能体治理服务暂不可用，请稍后重试", requestID)
				h.emitRejected(base, http.StatusServiceUnavailable, "agent_guard_unavailable")
			default:
				// 智能体已被熔断：这是治理侧的主动干预，
				// 返回 403 并明确告知「该智能体已被禁用」。
				writeOpenAIError(w, http.StatusForbidden, errTypePermission,
					"agent_disabled", "该智能体已被禁用，调用被熔断", requestID)
				h.emitRejected(base, http.StatusForbidden, "agent_disabled")
			}
			return
		}
	}

	// 2.3 提示词注入检测（P4-4）。
	//
	// 说明：
	//   - 位置在鉴权之后、缓存查询之前：无凭证的请求没有检测价值，
	//     命中缓存的请求也不该重复检测；
	//   - 默认只记录不阻断，配置了 block_threshold 才会拒。
	//
	// IMPORTANT: 检测不改写请求内容，只做记录与（可选）阻断。
	if h.cfg.InjectionGuard.Enabled {
		decision := h.detectInjectionScan(r, h.cfg.InjectionGuard)
		if h.handleInjectionDecision(w, r, route, decision, requestID) {
			h.emitRejected(base, http.StatusBadRequest, "prompt_injection_detected")
			return
		}
	}

	// 2.4 单请求输出 Token 上限裁剪。
	//
	// 说明：
	//   - 位置在缓存查询之前：缓存键由请求体算出，
	//     裁剪必须在算键之前完成，否则「裁剪后的请求」命中不了
	//     「裁剪后写入的缓存」，缓存命中会永远失配；
	//   - 位置在限流之后：限流是准入闸门，超限直接拒绝；
	//     输出上限是「削峰」而非「拒绝」——把请求体里的 max_tokens
	//     改小，让调用方拿到被限额的响应，而不是拿不到响应。
	//
	// IMPORTANT: max_tokens 此前定义了却从不生效。
	//   控制面配的「单请求最大输出 Token」完全不起作用，
	//   调用方想输出多少就输出多少，输出预算上限形同虚设。
	if h.tpmlimit != nil && ids.Consumer != "" {
		if limit, shadow := h.tpmlimit.MaxTokensLimit(
			ids.Consumer, scope.model, base.Class); limit > 0 {
			switch {
			case shadow:
				// 影子模式：只记录不裁剪，与 TPM/RPM 的影子语义一致。
				h.log.Info("输出 Token 上限影子命中（只记录不裁剪）",
					"request_id", requestID,
					"model", scope.model,
					"max_tokens_limit", limit)
			default:
				// 能力参数来自控制面下发的路由规则（models.capabilities）。
				//
				// IMPORTANT: 能力未知时不注入输出上限——
				//   无法确定该用 max_tokens 还是 max_completion_tokens，
				//   盲注会让上游返回 400（把「限得更严」变成「服务不可用」）。
				caps := h.modelCapabilities(scope.model)
				if declared, clamped := clampMaxTokensInBody(r, limit, caps); clamped {
					h.log.Info("已按策略裁剪单请求输出 Token 上限",
						"request_id", requestID,
						"model", scope.model,
						"declared", declared,
						"limit", limit)
					h.metrics.IncMaxTokensClamped(route.Upstream)
				}
			}
		}
	}

	// 2.5 响应缓存查询（P2-2：精确键响应缓存）。
	//
	// 说明：
	//   - 位置在元信息采集之后：缓存键需要 model 与请求体；
	//   - 位置在限流之后（见下方 3 步的顺序约束说明，命中请求
	//     也应计入实例级 RPM——它同样是真实流量）；
	//   - 位置在额度预占之前：命中则完全跳过预占（零结算），
	//     未命中才继续正常转发路径；
	//   - 缓存故障一律当 MISS 回源，绝不影响业务正确性。
	var cacheKey string
	var cacheEntry *respcache.Entry
	if h.respcache != nil {
		// 请求体只读一次：判定可缓存与计算缓存键用的是同一份字节。
		//
		// IMPORTANT: 不能读两次——safeRequestBody 每次都要完整读一遍流，
		//   读两遍等于把请求体在内存里翻倍复制。
		cacheBody := safeRequestBody(r)
		if respcache.CacheableRequest(r.Method, r.URL.Path, cacheBody) {
			cacheKey = h.respcache.BuildKey(
				cacheNamespace(ids.Consumer), scope.model, cacheBody)
		}
	}
	if cacheKey != "" {
		if entry, err := h.respcache.Get(r.Context(), cacheKey); err != nil {
			// Redis 故障：当 MISS 处理，记一条调试日志即可。
			// 指标上单独记 error，不混进 miss——
			// 否则命中率会被故障期拉低，看起来像「缓存效果差」。
			h.log.Debug("响应缓存查询失败，回源", "request_id", requestID, "error", err)
			h.metrics.IncCacheResult(obsv.CacheResultError)
		} else if entry != nil {
			cacheEntry = entry
			h.metrics.IncCacheResult(obsv.CacheResultHit)
		} else {
			h.metrics.IncCacheResult(obsv.CacheResultMiss)
		}
	}
	if cacheEntry != nil {
		h.tryServeFromCache(w, r, ids, traceCtx, scope, start, cacheEntry)
		// 命中缓存也算一次成功请求：计入限流桶（真实流量），
		// 但不进 TPM 窗口与额度结算（没有真实模型消耗）。
		h.metrics.SetUpstreamHealth(route.Upstream, !h.breakers.get(route.Upstream, h.cfg.CircuitBreaker).isOpen(r.Context()))
		return
	}

	// 3. 限流检查。
	if h.cfg.RateLimit.Enabled {
		identity := resolveIdentity(r)
		allowed, retryAfter := h.limiters.allow(identity, h.cfg.RateLimit)
		if !allowed {
			h.metrics.IncRateLimited(route.Upstream)
			w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
			writeOpenAIError(w, http.StatusTooManyRequests, errTypeRateLimit,
				"rate_limit_exceeded", "请求过于频繁", requestID)
			base.Model = scope.model
			h.emitRejected(base, http.StatusTooManyRequests, "rate_limit_exceeded")
			return
		}
	}

	// 3.5 TPM/RPM 策略限流检查（PRD 缺口 #9）。
	//
	// 说明：
	//   - 检查在额度预占之前：策略限流是更粗粒度的准入闸门，
	//     被限流拒绝的请求不应消耗额度预占动作（少一次 Redis 写）；
	//   - 与进程内 keyedLimiter（步骤 3）分工：那是实例级兜底 RPM，
	//     这里是控制面下发的租户级 TPM/RPM 精确限制；
	//   - estTokens 仅用于准入判断，窗口统计以 settle 的真实 usage 为准。
	if h.tpmlimit != nil && ids.Consumer != "" {
		est := h.estimateReserveCost(r)
		if res := h.tpmlimit.Check(r.Context(), ids.Consumer, scope.model,
			base.Class, ids.AttemptID, est); !res.Allowed {
			h.metrics.IncRateLimited("policy")
			switch res.Reason {
			case "deny_policy":
				writeOpenAIError(w, http.StatusForbidden, errTypeRateLimit,
					"policy_denied", "请求被访问策略拒绝（模型 "+res.DenyModel+"）", requestID)
				base.Model = scope.model
				h.emitRejected(base, http.StatusForbidden, "policy_denied")
			case "tplimit_unavailable":
				writeOpenAIError(w, http.StatusServiceUnavailable, errTypeAPI,
					"tplimit_unavailable", "限流服务暂不可用，请稍后重试", requestID)
				base.Model = scope.model
				h.emitRejected(base, http.StatusServiceUnavailable, "tplimit_unavailable")
			default:
				retrySec := (res.RetryAfterMS + 999) / 1000
				if retrySec < 1 {
					retrySec = 1
				}
				w.Header().Set("Retry-After", fmt.Sprintf("%d", retrySec))
				writeOpenAIError(w, http.StatusTooManyRequests, errTypeRateLimit,
					res.Reason, "请求超出策略限流阈值", requestID)
				base.Model = scope.model
				h.emitRejected(base, http.StatusTooManyRequests, res.Reason)
			}
			return
		} else if res.ShadowHit {
			// 影子命中（P6-3）：只记日志与指标，照常放行。
			//
			// 价值：让运维在强制执行前看到「这条规则若生效会拦多少」，
			// 依据真实命中率调阈值，避免误配直接拦截生产流量。
			h.metrics.IncRateLimited("policy_shadow")
			h.log.Info("策略影子命中（只记录不拦截）",
				"request_id", requestID,
				"reason", res.Reason,
				"model", scope.model,
				"tpm_limit", res.TPMLimit,
				"rpm_limit", res.RPMLimit,
				"deny_model", res.DenyModel,
			)
		}
	}

	// 4. 熔断检查。
	//
	// IMPORTANT: 候选链模式下不能只看静态路由的上游——
	// 首选上游熔断时应该降级到下一个候选，而不是直接拒绝请求。
	// 全部候选都熔断才拒绝。
	routeCandidates, tenantBlocked := h.resolveCandidates(scope.model, scope.tenantID)
	if len(routeCandidates) == 0 && tenantBlocked {
		// 租户隔离：模型对当前租户不可见。
		//
		// IMPORTANT: 这里必须直接拒绝，不能回退到静态路由。
		// 静默回退等于绕过租户隔离——
		// A 租户访问 B 租户专属模型时会被转给默认上游，
		// 表面上「请求成功了」，实际是把越权藏了起来。
		writeOpenAIError(w, http.StatusForbidden, errTypeAPI,
			"model_not_accessible", "无权访问该模型", requestID)
		base.Model = scope.model
		h.emitRejected(base, http.StatusForbidden, "model_not_accessible")
		h.log.Warn("模型对当前租户不可见，已拒绝",
			"request_id", requestID,
			"model", scope.model,
			"tenant_id", scope.tenantID)
		return
	}
	if len(routeCandidates) == 0 {
		// 静态路由回退：按路由规则里配置的单上游转发。
		up := h.cfg.FindUpstream(route.Upstream)
		if up != nil {
			routeCandidates = []config.UpstreamConfig{*up}
		}
	}
	if len(routeCandidates) == 0 {
		writeOpenAIError(w, http.StatusBadGateway, errTypeAPI,
			"no_upstream", "没有可用的上游", requestID)
		base.Model = scope.model
		h.emitRejected(base, http.StatusBadGateway, "no_upstream")
		return
	}

	// 统计候选链里已熔断的上游数量。
	//
	// IMPORTANT: 这里只用 isOpen 做状态判断，不占用半开探测名额——
	// 真正的名额由 attemptForward 的 tryAcquire 占用。
	// 若在此处就消耗名额，刚进入半开的上游一个探测请求都发不出去，
	// 熔断器永远等不到探测结果，也就永远回不到 closed。
	openCount := 0
	for _, cand := range routeCandidates {
		if h.breakers.get(cand.Name, h.cfg.CircuitBreaker).isOpen(r.Context()) {
			openCount++
		}
	}
	if openCount == len(routeCandidates) {
		// 全部候选都熔断，无路可走。
		writeOpenAIError(w, http.StatusServiceUnavailable, errTypeAPI,
			"upstream_circuit_open", "上游熔断中，请稍后重试", requestID)
		base.Model = scope.model
		h.emitRejected(base, http.StatusServiceUnavailable, "upstream_circuit_open")
		return
	}

	// 5. 额度预占。
	//
	// IMPORTANT: 预占必须发生在转发之前，这是「预算硬上限」成立的前提。
	// 顺序反了的话，请求已经花掉上游额度，额度检查才生效就没有意义了。
	//
	// 多租户：按消费方凭证与请求类别解析出本次请求的生效策略，
	// 解析结果贯穿预占→结算→释放全程（不允许中途重解析，
	// 否则热更新可能让结算写进另一个租户的桶）。
	//
	// 预占额度按输入 Token 估算——请求发出前只能知道输入量，
	// 输出量要等上游返回才知道（流式场景下更是逐字返回）。
	// 估算偏小不会导致超卖：结算时会用真实用量记账，
	// 多消耗的部分会补记到桶里。
	var resolved *resolvedPolicy
	var quotaRemaining int64 = -1
	if h.quota != nil {
		// 复用基线上的端点类别，保证额度分桶与遥测上报口径一致。
		//
		// IMPORTANT: 不能在这里重新调用 deriveClass——
		//	两次判定理论上结果相同，但一旦将来判定规则加入
		//	「按请求体内容细分」这类有状态逻辑，
		//	两处分别调用就会算出不同类别，
		//	账目与观测会对不上。
		resolved = h.quota.policyFor(ids.Consumer, base.Class)
		estimated := h.estimateReserveCost(r)
		reserveRes, err := h.quota.reserve(r.Context(), resolved, ids.IdempotencyKey, estimated)
		if err != nil {
			if errors.Is(err, quota.ErrQuotaExceeded) {
				h.metrics.IncQuotaExceeded(route.Upstream)
				h.quota.writeQuotaExceeded(w, requestID)
				base.Model = scope.model
				h.emitRejected(base, http.StatusTooManyRequests, "quota_exceeded")
				return
			}
			// 非额度不足的错误（Redis 故障等）：按策略已在上层处理。
			h.metrics.IncQuotaError(route.Upstream)
			h.log.Error("额度预占失败", "request_id", requestID, "error", err)
			writeOpenAIError(w, http.StatusServiceUnavailable, errTypeAPI,
				"quota_unavailable", "额度服务暂不可用，请稍后重试", requestID)
			base.Model = scope.model
			h.emitRejected(base, http.StatusServiceUnavailable, "quota_unavailable")
			return
		}
		// 捕获预占时点余量（P6-2）：单桶为扣减后余量，链式预算为
		// 链上最紧桶的余量（与拒绝语义同构）；-1 = 不限额。
		// FailOpen 放行时 OK=true 但无真实余量，保持 -1（不写头）。
		if reserveRes.OK && reserveRes.Available >= -1 {
			quotaRemaining = reserveRes.Available
		}
	}

	// 6. 转发。
	//
	// IMPORTANT: 用 statusRecorder 包裹响应写入器，才能拿到最终状态码用于指标与熔断判定。
	//
	// 候选链（Fallback 与权重）：
	//   - 控制面下发的路由规则命中请求模型时，按「优先级分组 +
	//     组内加权随机 + 失败降级」逐个尝试候选上游；
	//   - 未命中规则时退化为静态路由的单上游转发（行为与引入前一致）。
	//
	// IMPORTANT: 每次尝试必须用独立的 attempt_id——
	// 额度幂等键由 attempt_id 构成，若多次尝试复用同一个键，
	// 第二次尝试的预占会命中幂等检查不扣额度，
	// 而上游照样真实消耗，账上记 1 倍、上游花 N 倍，静默超卖。
	// 候选链已在第 4 步解析好（熔断检查时算过一次），此处直接复用。
	candidates := routeCandidates

	// 6.1 请求体快照（Fallback 降级能真正工作的前提）。
	//
	// IMPORTANT: 快照必须在输出 Token 上限裁剪之后采集——
	//   裁剪改写的是请求体本身，快照必须与「真正下发的内容」一致，
	//   否则降级重试发出去的是裁剪前的版本，与首跳行为不一致。
	//
	// WHY: ReverseProxy 转发时会把请求体读完并关闭，
	//   第一次尝试之后请求体已被读空，
	//   第二次尝试发出的是「Content-Length 声称有Content-Length声称有内容、
	//   实际 body 为空」的畸形请求，上游必然返回 400/502——
	//   降级链名义存在、实际必然失败。
	//
	// NOTE: 快照不可重放（请求体超限或读取失败）时收敛候选链到首跳，
	//   而不是把残缺请求体发给下一个上游——
	//   上游会把「内容缺失」误判成「参数错误」，排障方向被带偏。
	snapshot := snapshotRequestBody(r)
	if !snapshot.replayable && len(candidates) > 1 {
		h.log.Warn("请求体不可重放，本次禁用降级重试",
			"request_id", requestID,
			"model", scope.model,
			"candidates", len(candidates))
		candidates = candidates[:1]
	}

	// 回写请求标识，供业务方与下游组件做端到端关联。
	w.Header().Set(HeaderRequestID, requestID)
	w.Header().Set(HeaderAttemptID, ids.AttemptID)
	// consumer 是额度幂等键的组成部分，必须回写，额度层据此识别消费方。
	w.Header().Set(HeaderConsumer, ids.Consumer)
	// 额度余量头（P6-2）：-1（不限额）或 FailOpen 放行时不写，
	// 让「头缺失」明确表示「本次没有有效余量可报告」。
	if quotaRemaining >= 0 {
		w.Header().Set(HeaderQuotaRemaining, strconv.FormatInt(quotaRemaining, 10))
	}
	// 追踪上下文已在入口统一回写（覆盖错误路径），此处无需重复设置。

	// 转发循环：按候选链顺序尝试，直到有一个成功。
	//
	// 每次尝试产出一个 attemptOutcome，最终用「最后一次尝试」的结果
	// 做指标、结算与遥测——失败降级时，业务方只看到最终结果。
	//
	// 两层结构：
	//   - 外层：候选链（降级，换上游）；
	//   - 内层：同一候选内的重试（退避后重试同一个上游）。
	//
	// attemptSeq 是跨两层的全局尝试序号，遥测的 attempt_id 依赖它唯一——
	// 若重试与降级共用候选序号，重试产生的失败记录会与降级记录撞 ID，
	// usage_records 按 attempt_id 幂等，后一条会被静默丢弃，
	// 链路上就看不出「这个请求重试过几次」。
	var outcome attemptOutcome
	// attemptSeq 是全局尝试序号（从 1 开始）。
	attemptSeq := 0
	// backoffSpent 是本请求已累计的退避时长，用于退避总预算控制。
	var backoffSpent time.Duration
	for idx, cand := range candidates {
		// 同一候选内的重试循环。
		//
		// WHY 内层循环而不是把重试塞进 attemptForward：
		//   attemptForward 负责「一次尝试」，
		//   重试是「多次尝试的编排」，
		//   两者混在一起会让熔断跳过、并发跳过等提前返回分支
		//   也被卷进重试逻辑，语义会变得难以推理。
		for attemptIdx := 0; ; attemptIdx++ {
			// 每次尝试前重建请求体。
			//
			// WHY: ReverseProxy 转发时会把请求体读完并关闭，
			//   第一次尝试之后请求体已被读空，
			//   第二次尝试发出去的是「Content-Length 声称有内容、
			//   实际 body 为空」的畸形请求，上游必然返回 400/502。
			//
			// IMPORTANT: 请求体不可重放时只发首跳（下面 break），
			//   绝不能把残缺请求体发给下一个上游——
			//   上游会把「内容缺失」误判成「参数错误」，排障方向被带偏。
			if attemptSeq > 0 {
				if !snapshot.replayable {
					h.log.Warn("请求体不可重放，终止降级重试",
						"request_id", requestID,
						"model", scope.model,
						"failed_upstream", cand.Name)
					break
				}
				snapshot.restore(r)
			}
			attemptSeq++
			outcome = h.attemptForward(r, w, cand, ids, scope, attemptSeq-1)
			if !outcome.failed {
				break
			}

			// 是否应该重试同一个上游？
			//
			// WHY 重试与降级要分开判定：
			//   重试是「同一个上游可能只是瞬时故障」，
			//   降级是「这个上游不行，换一个」——
			//   两者都失败时，先试完本上游的重试次数，
			//   再降级到下一个候选，
			//   这样瞬时故障不会白白浪费掉换上游的机会。
			if !h.retryPolicy.canRetry(outcome, attemptIdx) {
				break
			}

			// 退避等待。
			//
			// IMPORTANT: 等待期间必须丢弃本次的暂存响应，
			//   否则重试成功后客户端会先收到 5xx 错误体、
			//   再收到成功响应，两段内容交织。
			delay, ok := h.retryPolicy.waitBeforeRetry(
				r.Context(), attemptIdx, backoffSpent)
			if !ok {
				break
			}
			backoffSpent += delay

			if outcome.deferred != nil {
				outcome.deferred.discard()
			}

			h.metrics.IncRetry(cand.Name)
			h.log.Warn("上游尝试失败，退避后重试",
				"request_id", requestID,
				"upstream", cand.Name,
				"status", outcome.status,
				"attempt", attemptIdx+1,
				"backoff_ms", delay.Milliseconds())

			// 失败尝试逐条上报（P6-4 Fallback 链路可视化）。
			//
			// IMPORTANT: 中间失败的尝试也必须留痕——
			// 只有最终事件的话，链路上只剩「最后一次」，
			// 第 1 次挂在哪、挂在什么状态码这些证据就丢了。
			// 失败尝试没有真实 Token 用量（它没消耗模型能力），
			// 标记 UNKNOWN 且 Token 置零。
			// usage_records 按 attempt_id 幂等，重复上报不会重复累计。
			h.reportFailedAttempt(base, ids, scope, cand, attemptSeq, outcome.status)
		}
		if !outcome.failed {
			break
		}
		// 还有候选就继续降级重试。
		//
		// IMPORTANT: 三个「不能改派」的条件必须都检查，
		//   任何一个漏检都会让客户端收到两段内容交织的畸形响应。
		if idx+1 >= len(candidates) {
			// 已经是最后一个候选：把暂存的错误响应交给客户端。
			break
		}
		if !h.cfg.RouteRules.FallbackEnabled {
			// 降级关闭：同样要把暂存的错误响应交给客户端。
			break
		}
		if outcome.deferred != nil && outcome.deferred.passedThrough() {
			// 内容已透传给客户端，无法改派。
			break
		}

		// 丢弃本次失败尝试的响应（暂存在 deferredWriter 里），
		// 改派到下一个候选。
		//
		// IMPORTANT: 必须丢弃——不丢弃的话，客户端会先收到上游 A 的
		// 5xx 错误体，再收到上游 B 的成功响应，两段内容交织，
		// 客户端解析出来的 JSON 直接是坏的。
		if outcome.deferred != nil {
			outcome.deferred.discard()
		}

		h.log.Warn("上游尝试失败，降级到下一个候选",
			"request_id", requestID,
			"failed_upstream", cand.Name,
			"status", outcome.status,
			"next_upstream", candidates[idx+1].Name)

		// 失败尝试逐条上报（P6-4 Fallback 链路可视化）。
		h.reportFailedAttempt(base, ids, scope, cand, attemptSeq, outcome.status)
	}

	// 6.2 把最后一次尝试的暂存响应交付给客户端。
	//
	// WHY: 5xx 响应被暂存在 deferredWriter 里，
	//   循环结束时如果不管它，客户端会收到一个空响应（200 空体），
	//   完全看不到上游真实的失败原因——
	//   这是降级改造引入的坑，必须显式收口。
	//
	// NOTE: 成功路径下 deferred 已经透传（passedThrough=true），
	//   这里的 flush 是空操作。
	if outcome.deferred != nil {
		outcome.deferred.flush()
	}

	// 7. 记录结果并更新熔断器状态。
	//
	// NOTE: 熔断记账已在 attemptForward 内逐次完成
	// （每次真实的上游调用失败都入账一次），
	// 这里不再重复记账——重复记账会把失败计数放大一倍。
	latency := time.Since(start)
	status := outcome.status
	finalUpstream := outcome.upstreamName
	h.metrics.Observe(finalUpstream, r.URL.Path, status, latency)
	// span 的 upstream 维度：与遥测同源（最终成功的上游名）。
	spanUpstream = finalUpstream

	// 8. 记录 Token 用量与首 token 延迟。
	// IMPORTANT: 只用上游返回的真实 usage，绝不用估算值填充。
	// 上游未返回 usage 时 Found 为 false，此时不记录任何 Token 指标。
	usage := outcome.usage

	if usage.Found {
		model := scope.model
		if model == "" {
			model = "unknown"
		}
		h.metrics.AddTokens(finalUpstream, model,
			usage.InputTokens, usage.OutputTokens, usage.CachedTokens,
			usage.CacheWriteTokens, usage.ReasoningTokens)
	}

	// 首 token 延迟只在真正写出过字节时才有意义。
	//
	// IMPORTANT: 只统计流式请求。
	// 非流式响应是一次性返回的，首字节延迟 ≈ 完整响应延迟，
	// 混进 TTFT 直方图会让指标完全失真——
	// 看板上「首 token 很快」实际上只是「响应本来就小」。
	if scope.isStream && !outcome.firstWriteAt.IsZero() {
		h.metrics.ObserveFirstToken(finalUpstream, r.URL.Path,
			outcome.firstWriteAt.Sub(start))
	}

	// 9. 额度结算或释放。
	//
	// 规则：
	//   - 上游成功且返回了真实 usage → 用真实用量结算（多退少补）
	//   - 上游失败（4xx/5xx）→ 全额释放预占，用户没有消耗模型能力
	//   - 上游成功但没返回 usage → 不结算，额度保持冻结待回收任务归还
	//
	// IMPORTANT: 绝不用估算值结算。用估算值结算等于账本自己骗自己，
	// PRD 明令禁止伪造监控数据与调用状态。
	if h.quota != nil {
		switch {
		case status >= 200 && status < 300 && usage.Found:
			if err := h.quota.settle(r.Context(), resolved, ids.IdempotencyKey, quota.TokenUsage{
				// IMPORTANT: 额度权重按「互斥分桶」计算——
				// Input 只放未命中缓存、未写缓存的普通输入，
				// 缓存读写各自独立成桶。
				// 若把含缓存的总输入塞进 Input，
				// 缓存 Token 会被按输入价计一次、按缓存权重再计一次，
				// 等于重复扣额度。
				Input:      usage.billableInput(),
				Output:     usage.OutputTokens,
				Cached:     usage.CachedTokens,
				CacheWrite: usage.CacheWriteTokens,
			}); err != nil {
				h.log.Warn("额度结算失败", "request_id", requestID, "error", err)
			}
		case status >= 200 && status < 300:
			// 成功但无 usage：保持冻结，交给回收任务。
			h.log.Warn("上游未返回 usage，额度保持冻结待回收",
				"request_id", requestID, "upstream", finalUpstream)
		default:
			if err := h.quota.release(r.Context(), resolved, ids.IdempotencyKey); err != nil {
				h.log.Warn("额度释放失败", "request_id", requestID, "error", err)
			}
		}
	}

	// 9.5 TPM/RPM 窗口结算：用真实 usage 累计进滑动窗口。
	//
	// IMPORTANT: 只结算成功响应的请求（与额度结算同口径）：
	//   - 失败请求不消耗任何上游能力，进窗口会虚增用量，
	//     等于伪造计量数据（PRD 禁止）；
	//   - 成功但无 usage：RPM 维度仍结算 1 次（请求确实发生），
	//     TPM 维度不结算（没有真实用量可记，绝不估算填充）；
	//   - 结算失败只告警：窗口少了这条记录只会让限流略松，
	//     不能因此让已成功的响应变成失败。
	if h.tpmlimit != nil && ids.Consumer != "" && status >= 200 && status < 300 {
		var settleTokens int64
		if usage.Found {
			settleTokens = int64(usage.InputTokens + usage.OutputTokens)
		}
		if err := h.tpmlimit.Settle(r.Context(), ids.Consumer, scope.model,
			base.Class, ids.AttemptID, settleTokens); err != nil {
			h.log.Warn("TPM 窗口结算失败", "request_id", requestID, "error", err)
		}
	}

	// 上游熔断状态同步到指标。
	// NOTE: 背景上下文的理由同上——健康状态反映的是上游真实状态，
	// 不能因为客户端断开就查不出来。
	h.metrics.SetUpstreamHealth(finalUpstream, !outcome.breaker.isOpen(context.Background()))

	// 9.6 响应缓存回填（P2-2）。
	//
	// 说明：cacheKey 为空表示请求不可缓存（流式/非确定性/非推理端点）；
	// 内部还有 2xx + 真实 usage + 响应体完整三重校验。
	//
	// IMPORTANT: 空闲超时与响应体中断的响应绝不入缓存。
	//	此时响应体已被截断，回填进去的是**残缺内容**——
	//	后续命中缓存的请求会拿到坏 JSON，
	//	而且因为缓存命中会跳过上游，错误会持续放大。
	if !scope.upstreamIdleTimedOut && !scope.upstreamBodyAborted {
		h.maybeStoreToCache(r, status, outcome.uw, cacheKey)
	}

	// 10. 上报用量事件到控制面。
	//
	// IMPORTANT: 上报放在最后，确保拿到的是最终状态码与真实 usage。
	// 上报本身是非阻塞投递，不会拖慢本次响应。
	//
	// NOTE: deployment 用最终成功的上游名，
	// 让成本能归因到具体部署而不是首次尝试的那个。
	h.emitCompleted(base, outcome.uw, scope, status, latency, finalUpstream)

	// 11. 恢复「连接中断」语义（响应体传输中断的收尾）。
	//
	// WHY 在所有记账完成之后重新 panic：
	//	ErrAbortHandler 的原生语义是中断客户端连接——
	//	对已透传的流式响应（SSE），客户端读到 unexpected EOF，
	//	明确知道「响应不完整」；若不中断，net/http 会补写
	//	chunked 结束块，客户端把截断内容当成完整内容，
	//	静默截断比崩溃严重得多。
	//	此时熔断、额度、指标、遥测已全部记账完毕，
	//	中断连接零损失——这正是捕获 panic 换来的秩序。
	//
	// NOTE: 未透传的情形（5xx 被暂存）不需要中断：
	//	暂存的错误响应可以正常交付或改派，走常规失败路径。
	// NOTE: ServeHTTP 入口的 span 结算 defer 会先捕获本 panic、
	//	结算一条 Error 状态的 span，再原样 re-panic，
	//	最终仍直达 net/http 服务器的恢复点（中断语义不变）。
	if outcome.aborted && outcome.deferred != nil && outcome.deferred.passedThrough() {
		panic(http.ErrAbortHandler)
	}
} // newBaseEvent 构造用量事件的基线信息。
// 参数说明：
//   - ids: [RequestIDs] 请求标识集合
//   - start: [time.Time] 请求开始时刻
//
// 返回说明：
//   - [telemetry.Event] 事件基线
func (h *Handler) newBaseEvent(ids RequestIDs, traceID string, start time.Time) telemetry.Event {
	return telemetry.Event{
		RequestID: ids.RequestID,
		// trace_id 标识整条业务调用链，跨所有上游尝试保持不变。
		TraceID:   traceID,
		AttemptID: ids.AttemptID,
		// consumer 带上 "auth:" 前缀是数据面的原始形态，
		// 控制面会自行剥离前缀后按哈希反查租户。
		Consumer:     ids.Consumer,
		AttemptCount: 1,
		OccurredAt:   start,
	}
}

// reportFailedAttempt 上报一次失败的上游尝试。
//
// 参数说明：
//   - base: [telemetry.Event] 事件基线
//   - ids: [RequestIDs] 请求标识集合
//   - scope: [*requestScope] 请求作用域
//   - cand: [config.UpstreamConfig] 失败的上游配置
//   - attemptSeq: [int] 全局尝试序号（从 1 开始）
//   - status: [int] 本次尝试的 HTTP 状态码
//
// 说明：
//
//	重试与降级产生的失败尝试都要逐条留痕：
//	只有最终事件的话，链路上只剩「最后一次」，
//	「重试了几次」「每次挂在哪」这些排障证据就丢了。
//
//	失败尝试没有真实 Token 用量（它没成功消耗模型能力），
//	标记 UNKNOWN 且 Token 置零——绝不用估算值冒充真实用量。
//
//	attempt_id 由全局尝试序号生成：
//	usage_records 按 attempt_id 幂等，
//	序号必须跨「重试 + 降级」全局唯一，
//	否则后一条失败记录会被静默丢弃。
func (h *Handler) reportFailedAttempt(
	base telemetry.Event,
	ids RequestIDs,
	scope *requestScope,
	cand config.UpstreamConfig,
	attemptSeq int,
	status int,
) {
	if h.reporter == nil {
		return
	}
	failEvt := base
	failEvt.AttemptID = ids.RequestID + "-a" + itoa(int64(attemptSeq))
	failEvt.Model = scope.model
	failEvt.Provider = ""
	failEvt.Deployment = cand.Name
	failEvt.AttemptCount = attemptSeq
	failEvt.Status = telemetry.StatusFailed
	failEvt.HTTPStatus = status
	failEvt.ErrorCode = "upstream_failed"
	failEvt.MeasurementType = telemetry.MeasurementUnknown
	failEvt.InputTokens = 0
	failEvt.OutputTokens = 0
	failEvt.CachedTokens = 0
	h.reporter.Report(failEvt)
}

// emitRejected 上报一条被网关拒绝的请求事件。
//
// 参数说明：
//   - base: [telemetry.Event] 事件基线
//   - status: [int] HTTP 状态码
//   - errorCode: [string] 错误码
//
// 说明：
//
//	被拒绝的请求没有消耗上游模型能力，因此没有 Token 用量，
//	测量类型为 UNKNOWN，Token 数全部为 0。
func (h *Handler) emitRejected(base telemetry.Event, status int, errorCode string) {
	if h.reporter == nil {
		return
	}
	base.Status = telemetry.StatusRejected
	base.HTTPStatus = status
	base.ErrorCode = errorCode
	base.MeasurementType = telemetry.MeasurementUnknown
	h.reporter.Report(base)
}

// emitCompleted 上报一次已完成的请求事件。
//
// 参数说明：
//   - base: [telemetry.Event] 事件基线
//   - uw: [*usageWriter] 响应写入器（提供 usage 与首字节时刻）
//   - scope: [*requestScope] 请求元信息（提供请求时的模型名）
//   - status: [int] 最终 HTTP 状态码
//   - latency: [time.Duration] 端到端耗时
//   - upstream: [string] 上游名称
//
// 说明：
//
//	只有上游真实返回 usage 时才带 Token 数并标记 ACTUAL，
//	否则标记 UNKNOWN 且 Token 置零——绝不用估算值冒充真实用量。
//
//	模型标识取「请求时的逻辑模型名」而非上游响应里的真实模型名：
//	业务方按逻辑模型付费，价格表也是按逻辑模型配置的；
//	上游真实模型名是部署侧的属性，由控制面的模型部署映射负责。
func (h *Handler) emitCompleted(
	base telemetry.Event,
	uw *usageWriter,
	scope *requestScope,
	status int,
	latency time.Duration,
	upstream string,
) {
	if h.reporter == nil {
		return
	}

	usage := extractUsage(uw.tail)

	base.HTTPStatus = status
	base.LatencyMs = int(latency.Milliseconds())
	// 归因优先级：scope 里记录的是「本次请求命中的部署与供应商」，
	// 比上游名更精确（同一上游可承载多个部署）；未解析到时退回上游名。
	//
	// IMPORTANT: 不能只写 base.Deployment = upstream，
	// 那会丢掉模型部署维度的归因信息（用量表按部署归集成本）。
	base.Deployment = upstream
	if scope.deployment != "" {
		base.Deployment = scope.deployment
	}
	base.Provider = scope.provider
	// 尝试次数：以转发循环的真实计数为准（P6-4 修复）。
	// scope.attemptCount 由 attemptForward 逐次更新；
	// 未走到转发循环的路径（缓存命中、拒绝）保持初始值 1。
	if scope.attemptCount > base.AttemptCount {
		base.AttemptCount = scope.attemptCount
	}

	// 首字延迟：只在真正写出过字节时才有意义。
	// base.OccurredAt 是请求开始时刻，正好是 TTFT 的基准。
	//
	// IMPORTANT: 只统计流式请求。
	// 非流式响应一次性返回，首字节延迟 ≈ 完整响应延迟，
	// 记进 TTFT 字段会让遥测里的 TTFT 完全失真。
	if scope.isStream && !uw.firstWriteAt.IsZero() {
		base.TTFTMs = int(uw.firstWriteAt.Sub(base.OccurredAt).Milliseconds())
	}

	// 模型标识：请求时的逻辑模型名优先，
	// 缺失时退回上游响应里的真实模型名，仍缺失则标 unknown。
	base.Model = scope.model
	if base.Model == "" {
		base.Model = extractResponseModel(uw.head)
	}
	if base.Model == "" {
		base.Model = "unknown"
	}

	switch {
	case scope.upstreamIdleTimedOut:
		// 上游响应体空闲超时：响应已被截断，是一次失败。
		//
		// WHY 必须优先于状态码判定：
		//	空闲超时发生在响应头写出之后，状态码是 200。
		//	若按状态码判定会记成「成功」——
		//	业务方拿到的是不完整内容，遥测却说是成功，
		//	监控看板一片绿，实际业务在持续受损。
		//
		// NOTE: HTTPStatus 仍保留 200，
		//	因为这确实是客户端实际收到的状态码。
		//	失败信息由 Status 与 ErrorCode 承载。
		base.Status = telemetry.StatusFailed
		base.ErrorCode = "upstream_idle_timeout"
	case scope.upstreamBodyAborted:
		// 响应体在传输中途断掉：响应已被截断，是一次失败。
		//
		// WHY 需要独立于状态码的判定：
		//	中断发生在响应头写出之后，状态码可能是 200。
		//
		// NOTE: 与 upstream_idle_timeout 的区别：
		//	空闲超时是网关主动掐断的（上游装死），
		//	这里涵盖其余中断原因（上游连接重置等）。
		//	空闲超时分支在前：它更具体，优先归因。
		base.Status = telemetry.StatusFailed
		base.ErrorCode = "upstream_body_aborted"
	case status >= 200 && status < 300:
		base.Status = telemetry.StatusSuccess
	case status == http.StatusTooManyRequests || status == http.StatusForbidden:
		base.Status = telemetry.StatusRejected
		base.ErrorCode = "upstream_rejected"
	default:
		base.Status = telemetry.StatusFailed
		base.ErrorCode = "upstream_error"
	}

	if usage.Found {
		base.MeasurementType = telemetry.MeasurementActual
		base.InputTokens = int64(usage.InputTokens)
		base.OutputTokens = int64(usage.OutputTokens)
		base.CachedTokens = int64(usage.CachedTokens)
		base.CacheWriteTokens = int64(usage.CacheWriteTokens)
		base.ReasoningTokens = int64(usage.ReasoningTokens)
	} else {
		// 上游没给 usage：明确标记未知，而不是填 0 冒充「这次不消耗 Token」。
		base.MeasurementType = telemetry.MeasurementUnknown
	}

	h.reporter.Report(base)
}

// estimateReserveCost 估算本次请求的预占额度。
//
// 参数说明：
// - r: [*http.Request] 请求
//
// 返回说明：
// - [int64] 估算的额度消耗
//
// 说明：
//
//	请求发出前只有输入量与声明的输出上限可知，真实输出量不可知。
//	因此按「输入 Token 估算 + 声明的输出上限」预占，
//	倾向于多冻结而非少冻结——结算时用真实用量多退少补。
//
//	估算偏小不会导致超卖：结算时多消耗的部分会补记到桶里。
//	估算偏大只会让额度短暂多冻结，结算时退还。
func (h *Handler) estimateReserveCost(r *http.Request) int64 {
	scope, ok := r.Context().Value(ctxKeyScope).(*requestScope)
	if !ok || scope == nil {
		return 0
	}

	// 输入 Token 估算：字符数 / 2 是保守下界。
	// 说明：英文约 4 字符 1 token，中文约 1.5 字符 1 token，
	// 取 1/2 意味着偏保守（算多），不会低估输入量。
	inputEstimate := int64(scope.bodyBytes / 2)

	// 输出余量：客户端声明了 max_tokens 就用声明值，
	// 没声明则用默认值兜底。
	outputReserve := int64(scope.maxTokens)
	if outputReserve <= 0 {
		outputReserve = defaultMaxTokensReserve
	}

	return inputEstimate + outputReserve
}

// getProxy 获取上游对应的 ReverseProxy，缺失时按配置重建。
//
// 参数说明：
// - name: [string] 上游名称
// - up: [*config.UpstreamConfig] 上游配置
//
// 返回说明：
// - [*httputil.ReverseProxy] 反向代理实例
func (h *Handler) getProxy(name string, up *config.UpstreamConfig) *httputil.ReverseProxy {
	h.proxiesMu.RLock()
	rp, ok := h.proxies[name]
	h.proxiesMu.RUnlock()
	if ok {
		return rp
	}

	h.proxiesMu.Lock()
	defer h.proxiesMu.Unlock()
	if rp, ok = h.proxies[name]; ok {
		return rp
	}
	if up == nil {
		return &httputil.ReverseProxy{Director: func(r *http.Request) {}}
	}
	rp = h.buildProxy(*up)
	h.proxies[name] = rp
	return rp
}

// injectRequestIDMetadata 把统一请求 ID 写入请求体的 metadata 字段。
//
// 参数说明：
// - r: [*http.Request] 待转发的请求
//
// 说明：
//
//	跨组件关联不依赖 HTTP 头透传。New API 不会把自定义头转发给上游，
//	而 OpenAI 兼容协议的 metadata 字段会被 New API 与 LiteLLM 原样保留，
//	因此以它作为请求 ID 的可靠载体。
//	仅处理 JSON 请求体；非 JSON 或解析失败时保持原样，不影响主链路。
func injectRequestIDMetadata(r *http.Request) {
	requestID := strings.TrimSpace(r.Header.Get(HeaderRequestID))
	if requestID == "" || r.Body == nil {
		return
	}

	// 仅处理 JSON 类型的请求体。
	contentType := r.Header.Get("Content-Type")
	if !strings.Contains(strings.ToLower(contentType), "application/json") {
		return
	}

	// 请求体过大时不做改写，避免为注入一个 ID 而把大请求体读进内存。
	//
	// IMPORTANT: 上限按「实际读到的字节数」判定，不能只看 Content-Length。
	//	chunked 编码的请求 ContentLength 为 -1，
	//	只看声明长度等于完全不限体积。
	const maxInjectBodyBytes = 10 << 20
	raw, ok := readBodyUpTo(r, maxInjectBodyBytes)
	if !ok {
		// 超限：保持原样（readBodyUpTo 已还原请求体），不注入。
		return
	}

	// 还原请求体，保证后续解析失败时仍可正常转发。
	restore := func() {
		r.Body = io.NopCloser(bytes.NewReader(raw))
		r.ContentLength = int64(len(raw))
	}

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		restore()
		return
	}

	// 合并 metadata，保留客户端原有字段。
	metadata, ok := payload["metadata"].(map[string]any)
	if !ok {
		metadata = map[string]any{}
	}
	metadata["request_id"] = requestID
	payload["metadata"] = metadata

	encoded, err := json.Marshal(payload)
	if err != nil {
		restore()
		return
	}

	r.Body = io.NopCloser(bytes.NewReader(encoded))
	r.ContentLength = int64(len(encoded))
	r.Header.Set("Content-Length", strconv.Itoa(len(encoded)))
}

// resolveIdentity 解析限流维度标识：优先用 API Key，其次用客户端 IP。
//
// 参数说明：
// - r: [*http.Request] 请求
//
// 返回说明：
// - [string] 限流标识
func resolveIdentity(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); auth != "" {
		return "auth:" + auth
	}
	if key := r.Header.Get("X-Api-Key"); key != "" {
		return "key:" + key
	}
	host, err := splitHostPort(r.RemoteAddr)
	if err != nil {
		return "ip:" + r.RemoteAddr
	}
	return "ip:" + host
}

// splitHostPort 拆分 host:port，兼容缺失端口的情况。
//
// 参数说明：
// - addr: [string] 地址字符串
//
// 返回说明：
// - [string] host
// - [error] 解析错误
//
// 说明：端口当前不参与任何判定（限流按凭证而非按来源端口），
// 因此不返回端口值。
func splitHostPort(addr string) (string, error) {
	idx := strings.LastIndex(addr, ":")
	if idx < 0 {
		return addr, fmt.Errorf("缺少端口: %s", addr)
	}
	return addr[:idx], nil
}

// isFailureStatus 判断 HTTP 状态码是否计入熔断失败。
//
// 参数说明：
// - status: [int] HTTP 状态码
//
// 返回说明：
// - [bool] 是否视为失败
func isFailureStatus(status int) bool {
	return status >= 500
}

// statusRecorder 包装 http.ResponseWriter，记录最终状态码。
//
// IMPORTANT: 必须实现 http.Flusher，否则 SSE 流式响应会被缓冲，
// 客户端无法实时收到增量数据。
type statusRecorder struct {
	// http.ResponseWriter 是底层响应写入器。
	http.ResponseWriter
	// status 是捕获到的 HTTP 状态码。
	status int
	// wroteHeader 标记是否已写过响应头，避免重复写入。
	wroteHeader bool
}

// WriteHeader 记录状态码并透传给底层写入器。
//
// 参数说明：
// - code: [int] HTTP 状态码
func (r *statusRecorder) WriteHeader(code int) {
	// 1xx 是中间响应（如 100 Continue），不是最终状态码。
	// IMPORTANT: Go 的 ReverseProxy 会通过 ClientTrace.Got1xxResponse 把 1xx
	// 转发给客户端，若在此处记录会把指标污染成 status="100"，
	// 导致成功率统计失真。因此 1xx 只透传不记录。
	if code >= 100 && code < 200 {
		r.ResponseWriter.WriteHeader(code)
		return
	}

	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

// Write 写入响应体。
//
// 参数说明：
// - b: [[]byte] 数据
//
// 返回说明：
// - [int] 写入字节数
// - [error] 写入错误
func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wroteHeader {
		r.wroteHeader = true
	}
	return r.ResponseWriter.Write(b)
}

// Flush 立即刷新缓冲，保证 SSE 实时性。
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

type contextKey string

const (
	// ctxKeyScope 保存本次请求的可采集元信息（模型名等）。
	ctxKeyScope contextKey = "scope"
)
