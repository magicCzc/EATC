// cache_guard.go 把响应缓存接入请求路径：命中回放 / 未命中采集回填。
//
// 编排规则（与额度守卫同风格）：
//
//	命中路径：在限流之后、额度预占之前查缓存——
//	  命中则直接回放响应，跳过上游调用与额度预占（零结算），
//	  遥测照常上报（cached_tokens = 输入 token，不重复计费）。
//	未命中路径：正常转发；响应完成后若满足缓存条件则回填。
//
// 三条不可动摇的规则：
//  1. 缓存故障 = 回源。Redis 抖动绝不能让请求失败（成本优化层，非正确性层）。
//  2. 只缓存带真实 usage 的 2xx 响应。没有 usage 的成功响应
//     无法证明「模型真的答了」，缓存它等于伪造调用（PRD 红线）。
//  3. 命中的遥测绝不标 ACTUAL。响应来自缓存而非本次模型调用，
//     token 数对「本次请求」而言是复用历史值，measurement=ESTIMATED
//     才能保住「成本台账 = 真实推理开销」的口径。
package proxy

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/respcache"
	"github.com/magicCzc/EATC/gateway/internal/telemetry"
	"github.com/magicCzc/EATC/gateway/internal/trace"
)

// safeRequestBody 安全读出请求体内容。
//
// 参数说明：
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - []byte: 请求体字节；请求体缺失或超限时返回 nil
//
// 说明：
//   captureRequestMeta 已把请求体读出并还原为 NopCloser（可重读），
//   这里再读一次不会消耗流。仍保留防御：Body 为 nil 或读失败时
//   返回 nil，调用方以「不可缓存」处理。
func safeRequestBody(r *http.Request) []byte {
	if r.Body == nil {
		return nil
	}
	const maxCacheScanBytes = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxCacheScanBytes+1))
	if err != nil {
		return nil
	}
	// 读完必须还原，后续转发（额度估算已完成，但 ReverseProxy 仍需读 body）。
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))
	if len(raw) > maxCacheScanBytes {
		return nil
	}
	return raw
}

// HeaderCacheHit 是缓存命中标记响应头。
//
// 说明：业务方可据此判断响应来自缓存（对账排障、客户端侧统计）。
const HeaderCacheHit = "X-Eatc-Cache"

// cacheNamespace 解析本次请求的缓存命名空间。
//
// 参数说明：
//   - consumer: [string] 消费方标识（auth:<hash>）
//
// 返回说明：
//   - string: 命名空间；无消费方标识时回退 "anon"
//
// 说明：
//   缓存按租户隔离。consumer 哈希与额度层的命名空间同源
//   （同一凭证在同一租户内），用它做命名空间即可实现
//   「同租户内共享缓存、跨租户绝不泄漏」。
func cacheNamespace(consumer string) string {
	if consumer == "" {
		return "anon"
	}
	return consumer
}

// tryServeFromCache 尝试用缓存直接回答请求。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求（请求体已被 captureRequestMeta 读出还原）
//   - ids: [RequestIDs] 请求标识
//   - scope: [*requestScope] 请求元信息（model / bodyBytes）
//   - start: [time.Time] 请求开始时刻
//
// 返回说明：
//   - bool: true 表示已回放缓存响应，调用方直接返回
//
// 说明：
//   命中路径的完整语义：
//   - 响应头回写请求标识（与转发路径一致），加 X-Eatc-Cache: HIT；
//   - 状态码、Content-Type、响应体按缓存条目原样回放；
//   - Token 指标计入 cached 维度（缓存命中率的分子）；
//   - 遥测事件：status=success、measurement=ESTIMATED、
//     cached_tokens=input_tokens（输入全部视为缓存命中），
//     latency 是本次网关处理耗时（微秒级，真实值）。
func (h *Handler) tryServeFromCache(
	w http.ResponseWriter,
	r *http.Request,
	ids RequestIDs,
	traceCtx trace.Context,
	scope *requestScope,
	start time.Time,
	entry *respcache.Entry,
) bool {
	latency := time.Since(start)

	// 回写请求标识：与转发路径完全一致，业务侧无感。
	w.Header().Set(HeaderRequestID, ids.RequestID)
	w.Header().Set(HeaderAttemptID, ids.AttemptID)
	w.Header().Set(HeaderConsumer, ids.Consumer)
	w.Header().Set(HeaderCacheHit, "HIT")
	// 追踪上下文已在入口统一回写，缓存命中路径同样带上。
	w.Header().Set("Content-Type", entry.ContentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(entry.Body)))
	w.WriteHeader(entry.Status)
	_, _ = w.Write(entry.Body)

	// 指标：请求数与 Token。cached 维度同时计入 input
	// （缓存的输入也是「输入」语义）与 cached（命中率分子）。
	model := scope.model
	if model == "" {
		model = entry.Model
	}
	if model == "" {
		model = "unknown"
	}
	h.metrics.Observe("cache", r.URL.Path, entry.Status, latency)
	h.metrics.AddTokens("cache", model, entry.Usage.InputTokens, 0, entry.Usage.InputTokens)

	// 遥测：命中事件照常入库，measurement=ESTIMATED 表明
	// 「这不是本次模型调用产生的真实用量」。
	if h.reporter != nil {
		base := h.newBaseEvent(ids, traceCtx.TraceID, start)
		base.HTTPStatus = entry.Status
		base.LatencyMs = int(latency.Milliseconds())
		base.Deployment = "cache"
		base.Model = model
		base.Status = telemetry.StatusSuccess
		base.MeasurementType = telemetry.MeasurementEstimated
		base.InputTokens = int64(entry.Usage.InputTokens)
		base.OutputTokens = int64(entry.Usage.OutputTokens)
		// 缓存命中的 token 全部记入 cached_tokens：
		// 成本核算侧按缓存价计费（远低于输入价），体现「省钱」。
		base.CachedTokens = int64(entry.Usage.InputTokens)
		h.reporter.Report(base)
	}
	return true
}

// maybeStoreToCache 响应完成后判断是否回填缓存。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - status: [int] 最终状态码
//   - uw: [*usageWriter] 响应采集器（提供完整 tail）
//   - scope: [*requestScope] 请求元信息
//   - key: [string] 缓存键（空串表示请求不可缓存）
//
// 说明：
//   回填条件（缺一不可）：
//   - 请求本身可缓存（非流式、确定性参数）；
//   - 响应 2xx 且带真实 usage（PRD 数据真实性红线）；
//   - 响应体可完整取得（tail 缓冲覆盖全响应时才可信——
//     超过 usageTailLimit 的响应已丢弃头部，不能缓存）。
func (h *Handler) maybeStoreToCache(
	r *http.Request,
	status int,
	uw *usageWriter,
	scope *requestScope,
	key string,
) {
	if key == "" || h.respcache == nil {
		return
	}
	if status < 200 || status >= 300 {
		return
	}

	usage := extractUsage(uw.tail)
	if !usage.Found {
		// 没有真实 usage 的成功响应不入缓存（红线：绝不伪造）。
		return
	}
	// tail 缓冲被截断过（响应体 > 32KB）说明拿不到完整响应体，
	// 无法整体回放——直接跳过（牺牲少量命中率换正确性）。
	if len(uw.tail) >= usageTailLimit || len(uw.head) >= usageHeadLimit {
		return
	}

	entry := &respcache.Entry{
		Status:      status,
		ContentType: r.Header.Get("Accept"),
		Body:        append([]byte(nil), uw.tail...),
		Model:       extractResponseModel(uw.head),
		Usage: respcache.UsageSnapshot{
			InputTokens:  usage.InputTokens,
			OutputTokens: usage.OutputTokens,
			CachedTokens: usage.CachedTokens,
		},
	}
	// Content-Type 取转发路径实际写出的值：上游设置在 ModifyResponse
	// 之后已被写进 recorder，这里从原始响应拿不到，用通用的 JSON 类型。
	entry.ContentType = "application/json"

	if err := h.respcache.Put(r.Context(), key, entry); err != nil {
		// 缓存写入失败只记日志：成本优化失败不影响本次响应。
		h.log.Debug("响应缓存写入失败", "request_id", r.Header.Get(HeaderRequestID), "error", err)
	}
}
