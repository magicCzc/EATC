package proxy

// 本文件实现「单次上游尝试」的封装，是 Fallback 降级能力的执行单元。
//
// 核心约束（三条，缺一不可）：
//
//  1. 每次尝试必须用独立的 attempt_id：
//     额度幂等键由 attempt_id 构成，若降级重试复用同一个键，
//     第二次尝试的预占会命中幂等检查不扣额度，
//     而上游照样真实消耗 —— 账上记 1 倍、上游花 N 倍，静默超卖。
//
//  2. 只有「还没写出响应体」的失败才能降级：
//     SSE 场景下一旦写出首字节，客户端已经在消费流，
//     再发第二个上游的响应会造成内容交织。
//
//  3. 降级只在上游侧失败时发生：
//     4xx 是调用方的问题（参数错、鉴权失败），
//     换个上游重试没有意义，只会放大错误。

import (
	"net/http"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/telemetry"
)

// attemptOutcome 是一次上游尝试的结果。
type attemptOutcome struct {
	// status 是本次尝试的 HTTP 状态码。
	status int
	// upstreamName 是本次尝试的上游名。
	upstreamName string
	// usage 是本次尝试采集到的 Token 用量。
	usage usageResult
	// firstWriteAt 是首个响应字节写出的时刻，零值表示没写出过。
	firstWriteAt time.Time
	// failed 表示本次尝试是否失败（可降级重试）。
	failed bool
	// breaker 是本次尝试对应上游的熔断器。
	breaker *breaker
	// uw 是本次尝试的响应写入器，缓存回填与遥测要用它的内容。
	uw *usageWriter
}

// attemptForward 对单个候选上游执行一次转发尝试。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - w: [http.ResponseWriter] 响应写入器
//   - cand: [config.UpstreamConfig] 候选上游配置
//   - ids: [RequestIDs] 请求标识集合
//   - scope: [*requestScope] 请求作用域
//   - base: [telemetry.Event] 用量事件基线
//   - start: [time.Time] 请求开始时刻
//   - attemptIdx: [int] 第几次尝试（从 0 开始）
//
// 返回说明：
//   - [attemptOutcome] 本次尝试的结果
//
// 说明：
//
//	熔断器检查在尝试之前：已熔断的上游直接跳过，
//	不在它身上浪费一次连接与额度预占。
func (h *Handler) attemptForward(
	r *http.Request,
	w http.ResponseWriter,
	cand config.UpstreamConfig,
	ids RequestIDs,
	scope *requestScope,
	base telemetry.Event,
	start time.Time,
	attemptIdx int,
) attemptOutcome {
	// 本次尝试的上游熔断器（按上游名隔离）。
	brk := h.breakers.get(cand.Name, h.cfg.CircuitBreaker)
	if brk.isOpen() {
		// 上游已熔断：直接判定失败，让调用方降级到下一个候选。
		h.log.Warn("上游处于熔断状态，跳过",
			"upstream", cand.Name, "request_id", ids.RequestID)
		return attemptOutcome{
			status:      http.StatusServiceUnavailable,
			upstreamName: cand.Name,
			failed:      true,
			breaker:     brk,
		}
	}

	// 模型名改写：调用方写的是逻辑模型名，上游只认自己的模型名。
	//
	// IMPORTANT: 改写要在转发前做，且只对本次尝试生效——
	// 不同候选的上游模型名可能不同。
	deployment, provider, upstreamModel := h.deploymentMeta(scope.model, cand.Name)
	if upstreamModel != "" {
		rewriteModelInBody(r, upstreamModel)
	}

	// 每次尝试一个独立的 attempt_id。
	//
	// IMPORTANT: 这是防超卖的关键——额度幂等键含 attempt_id，
	// 复用同一个键会让降级重试的预占被幂等检查吞掉。
	attemptIDs := ids
	if attemptIdx > 0 {
		attemptIDs.AttemptID = ids.RequestID + "-a" + itoa(int64(attemptIdx+1))
		attemptIDs.IdempotencyKey = ids.Consumer + idempotencySeparator + attemptIDs.AttemptID
	}

	rp := h.getProxy(cand.Name, &cand)

	recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	// usageWriter 包在 statusRecorder 外层，负责采集 Token 用量与首字节时刻。
	// IMPORTANT: 写入链为 ReverseProxy → usageWriter → statusRecorder → 客户端，
	// 三者不可交换位置。
	uw := &usageWriter{ResponseWriter: recorder}

	// 并发连接数：转发开始前加一，结束后减一。
	h.metrics.IncInFlight(cand.Name)
	defer h.metrics.DecInFlight(cand.Name)

	rp.ServeHTTP(uw, r)

	status := recorder.status
	usage := extractUsage(uw.tail)

	// 判定本次尝试是否失败（可降级）。
	//
	// 规则：
	//   - 5xx / 502 / 503 等上游侧错误 → 可降级；
	//   - 4xx 是调用方问题 → 不可降级（换上游同样会失败）；
	//   - 已写出响应体 → 不可降级（客户端已在消费流）。
	failed := isFailureStatus(status)
	if status >= 400 && status < 500 {
		failed = false
	}
	if !uw.firstWriteAt.IsZero() && status >= 400 {
		// 已经往客户端写过内容，不能再发第二个上游的响应。
		failed = false
	}

	// 记录部署归因信息，供遥测使用。
	//
	// IMPORTANT: 通过指针写入 scope.attemptCount（P6-4 修复）。
	// 此前 base 是值传递，这里对 AttemptCount 的修改传不回外层，
	// 导致 request_events.attempt_count 恒为 1——
	// 降级链明明发生了，账面上却永远是「只试了一次」。
	base.Deployment = deployment
	base.Provider = provider
	base.AttemptCount = attemptIdx + 1
	scope.attemptCount = attemptIdx + 1

	h.log.Debug("上游尝试完成",
		"request_id", ids.RequestID,
		"attempt", attemptIdx+1,
		"upstream", cand.Name,
		"status", status,
		"failed", failed)

	return attemptOutcome{
		status:       status,
		upstreamName: cand.Name,
		usage:        usage,
		firstWriteAt: uw.firstWriteAt,
		failed:       failed,
		breaker:      brk,
		uw:           uw,
	}
}
