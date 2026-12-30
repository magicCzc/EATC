package proxy

// 本文件实现「单次上游尝试」的封装，是 Fallback 降级能力的执行单元。
//
// 核心约束（三条，缺一不可）：
//
//  1. 额度预占在转发循环之外只做一次（见 proxy.go 的 reserve 调用），
//     因此降级重试不会重复扣额度——账上记 1 次预占、1 次结算。
//     IMPORTANT: attempt_id 只用于遥测归因（标记这是第几次尝试），
//     不参与额度幂等键。若未来改成「每次尝试各自预占」，
//     幂等键必须改用 attempt_id，否则第二次尝试的预占会命中幂等检查
//     不扣额度，而上游照样真实消耗 —— 账上记 1 倍、上游花 N 倍，静默超卖。
//
//  2. 只有「客户端还没收到内容」的失败才能降级：
//     5xx 响应会先暂存在网关内部（见 deferred_response.go），
//     确认能改派就丢弃、改派下一个上游；
//     只有最后一个候选失败时，才把暂存的错误响应交给客户端。
//     SSE 场景下一旦写出首字节，客户端已经在消费流，
//     再发第二个上游的响应会造成内容交织。
//
//  3. 降级只在上游侧失败时发生：
//     4xx 是调用方的问题（参数错、鉴权失败），
//     换个上游重试没有意义，只会放大错误。

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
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
	// skipped 表示本次因熔断被跳过，没有真正访问过上游。
	//
	// 说明：
	//
	//	用于区分「上游返回了错误」与「压根没打上游」，
	//	前者计入熔断器失败计数，后者不计入。
	skipped bool
	// breaker 是本次尝试对应上游的熔断器。
	breaker circuitBreaker
	// uw 是本次尝试的响应写入器，缓存回填与遥测要用它的内容。
	uw *usageWriter
	// deferred 是本次尝试的响应暂存器，决定了失败响应能否改派。
	//
	// 说明：
	//
	//	5xx 响应会先被它暂存起来，
	//	由调用方决定「丢弃改派」还是「交付客户端」。
	deferred *deferredWriter
	// aborted 表示本次尝试的响应体在传输中途断掉
	//（ReverseProxy 抛出的 ErrAbortHandler 已被本函数捕获）。
	//
	// 说明：
	//
	//	调用方（ServeHTTP 的转发段）据此在全部记账完成后
	//	重新 panic，恢复「中断客户端连接」的原生语义——
	//	顺序不能反：先记账后中断，否则记账又被 panic 跳过。
	aborted bool
}

// attemptForward 对单个候选上游执行一次转发尝试。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - w: [http.ResponseWriter] 响应写入器
//   - cand: [config.UpstreamConfig] 候选上游配置
//   - ids: [RequestIDs] 请求标识集合
//   - scope: [*requestScope] 请求作用域
//   - attemptIdx: [int] 第几次尝试（从 0 开始）
//
// 返回说明：
//   - [attemptOutcome] 本次尝试的结果
//
// 说明：
//
//	熔断器检查在尝试之前：已熔断的上游直接跳过，
//	不在它身上浪费一次连接与额度预占。
//
//	熔断记账在尝试之后（见函数末尾），
//	保证「每一次真实的上游调用失败都入账一次」。
func (h *Handler) attemptForward(
	r *http.Request,
	w http.ResponseWriter,
	cand config.UpstreamConfig,
	ids RequestIDs,
	scope *requestScope,
	attemptIdx int,
) attemptOutcome {
	// 本次尝试的上游熔断器（按上游名隔离）。
	brk := h.breakers.get(cand.Name, h.cfg.CircuitBreaker)
	// tryAcquire 占用半开探测名额。
	//
	// IMPORTANT: 不能用 isOpen 代替——isOpen 只做状态判断，
	// 真正发请求前必须由 tryAcquire 占用探测名额，
	// 否则半开期会同时放行一批请求压向还没恢复的上游。
	if !brk.tryAcquire(r.Context()) {
		// 上游已熔断：直接判定失败，让调用方降级到下一个候选。
		h.log.Warn("上游处于熔断状态，跳过",
			"upstream", cand.Name, "request_id", ids.RequestID)
		return attemptOutcome{
			status:       http.StatusServiceUnavailable,
			upstreamName: cand.Name,
			failed:       true,
			// skipped 标记本次没有真正访问过上游。
			// IMPORTANT: 上游压根没被请求过，不能算成它的失败——
			// 否则熔断器会把自己按得越来越死。
			skipped: true,
			breaker: brk,
			// deferred 携带一个 503 错误响应。
			//
			// WHY: 跳过分支没有上游响应可透传，
			//   若不提供响应体，客户端会收到一个 200 空响应，
			//   完全看不出「所有上游都不可用」这个事实——
			//   这是降级链路上的隐蔽坑：网关报了 200，调用方以为成功。
			deferred: h.newDeferredError(w, http.StatusServiceUnavailable,
				errTypeAPI, "upstream_unavailable",
				"所有上游当前均不可用", ids.RequestID),
		}
	}
	// 并发上限检查：超过上游的同时在途上限就跳过本次尝试。
	//
	// WHY: 限流管的是「一段时间内发多少」，
	//   并发上限管的是「此刻同时压多少」——
	//   慢上游在速率限制下仍会被瞬间堆积的请求压垮。
	//
	// IMPORTANT: 名额的释放要等到响应真正写完，
	//   所以放在 attemptForward 内部用 defer，
	//   不能在「收到响应头」时就释放。
	if !h.inflight.acquire(cand.Name) {
		h.log.Warn("上游并发已满，跳过",
			"upstream", cand.Name, "request_id", ids.RequestID,
			"current", h.inflight.current(cand.Name))
		return attemptOutcome{
			status:       http.StatusServiceUnavailable,
			upstreamName: cand.Name,
			failed:       true,
			// skipped 语义同上：本次没有真正访问过上游，
			// 不能计入熔断器的失败计数。
			skipped: true,
			breaker: brk,
			deferred: h.newDeferredError(w, http.StatusServiceUnavailable,
				errTypeRateLimit, "upstream_concurrency_limit",
				"上游并发已达上限，请稍后重试", ids.RequestID),
		}
	}
	// 响应写完后释放并发名额。
	//
	// NOTE: SSE 流式响应在 rp.ServeHTTP 返回时才算写完，
	// 所以名额在整个流式期间都被占着——
	// 这正是我们想要的：流式请求占用的上游资源比普通请求久。
	defer h.inflight.release(cand.Name)

	// 模型名改写：调用方写的是逻辑模型名，上游只认自己的模型名。
	//
	// IMPORTANT: 改写要在转发前做，且只对本次尝试生效——
	// 不同候选的上游模型名可能不同。
	deployment, provider, upstreamModel := h.deploymentMeta(scope.model, cand.Name)
	if upstreamModel != "" {
		rewriteModelInBody(r, upstreamModel)
	}

	rp := h.getProxy(cand.Name, &cand)

	// 响应暂存器：5xx 响应先暂存，等调用方决定是否改派。
	//
	// WHY: 若直接把响应写给客户端，判定出 5xx 时错误体已经发出，
	//   降级在真实失败场景下永远不触发。
	//
	// IMPORTANT: 暂存器必须在 statusRecorder 内层——
	//   statusRecorder 要先记下状态码（判断成败靠它），
	//   usageWriter 要先采集 usage 与首字节时刻。
	deferral := newDeferredWriter(w)

	recorder := &statusRecorder{ResponseWriter: deferral, status: http.StatusOK}
	// usageWriter 包在 statusRecorder 外层，负责采集 Token 用量与首字节时刻。
	// IMPORTANT: 写入链为 ReverseProxy → usageWriter → statusRecorder →
	// deferredWriter → 客户端，四者不可交换位置。
	uw := &usageWriter{ResponseWriter: recorder}

	// 并发连接数：转发开始前加一，结束后减一。
	h.metrics.IncInFlight(cand.Name)
	defer h.metrics.DecInFlight(cand.Name)

	// 捕获 ReverseProxy 在响应体复制失败时抛出的 ErrAbortHandler。
	//
	// 背景：ReverseProxy 的执行顺序是
	//「写响应头 → 复制响应体」，复制失败时 panic(http.ErrAbortHandler)：
	//   - 在真实 HTTP 服务器下 panic 必然触发
	//     （shouldPanicOnCopyError 依据 ServerContextKey 判定）；
	//   - 在 httptest.NewRecorder 路径下 panic 被抑制，
	//     代码假装正常返回。
	//
	// WHY 必须捕获而不是放任：
	//	panic 直接冒泡会跳过本函数之后的所有记账——
	//	熔断器看不到失败、额度不结算、遥测不上报，
	//	而客户端实际上拿到了被截断的响应，监控一片绿。
	//
	// WHY 不能吞掉 panic 了事：
	//	ErrAbortHandler 的语义是「中断客户端连接」——
	//	对已透传的流式响应（SSE），中断连接让客户端读到
	//	unexpected EOF，明确知道「响应不完整」；
	//	若吞掉 panic 让 handler 正常返回，net/http 会补写
	//	chunked 结束块，客户端误以为响应完整——静默截断更糟。
	//
	// 折中方案：这里只捕获并打标记，
	//	「重新 panic 恢复中断语义」放在 ServeHTTP 的记账全部完成之后
	//	（见 attemptOutcome.aborted 的注释）。
	bodyAborted := func() (aborted bool) {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				aborted = true
				return
			}
			// 非预期 panic：继续上抛，交由外层恢复机制处理。
			panic(rec)
		}()
		rp.ServeHTTP(uw, r)
		return false
	}()

	if bodyAborted {
		// 标记到请求作用域：遥测与缓存回填要靠它识别「响应被截断」。
		scope.upstreamBodyAborted = true
	}

	status := recorder.status
	usage := extractUsage(uw.tail)

	// upstreamFailed 表示本次上游调用本身是否失败。
	//
	// 说明：
	//
	//	与下面的 failed（是否可降级）是两个不同维度：
	//	  - upstreamFailed：上游健不健康（决定要不要计入熔断计数）；
	//	  - failed：要不要再试一个上游（决定降级链是否继续）。
	//
	//	4xx 属于「调用方的问题」，
	//	上游是健康的，不该计入它的失败计数。
	upstreamFailed := isFailureStatus(status)

	// 判定本次尝试是否失败（可降级）。
	//
	// 规则：
	//   - 5xx / 502 / 503 等上游侧错误 → 可降级；
	//   - 4xx 是调用方问题 → 不可降级（换上游同样会失败）；
	//   - 响应已透传给客户端 → 不可降级（客户端手上已有内容）。
	failed := isFailureStatus(status)
	if status >= 400 && status < 500 {
		failed = false
	}
	if deferral.passedThrough() && status >= 400 {
		// 已经往客户端写过内容，不能再发第二个上游的响应。
		failed = false
	}

	// 上游响应体空闲超时 → 本次上游调用算失败。
	//
	// WHY 必须单独判定：
	//	空闲超时发生在响应头写出之后，
	//	此时状态码是 200，按状态码判定会记成成功。
	//	但对网关而言这是一次**失败**——
	//	响应体被截断了，业务方拿到的是不完整的内容。
	//	不计入失败的话：
	//	  - 熔断器永远不触发（上游一直「成功」）；
	//	  - 遥测里看不到任何异常；
	//	  - 监控看板一片绿，实际业务在持续受损。
	//
	// IMPORTANT: 只影响 upstreamFailed，不影响 failed。
	//
	//	failed 的语义是「能否降级到下一个候选」，
	//	而空闲超时发生时响应头已经写给客户端了
	//	（deferredWriter 对 2xx 立即透传），
	//	此时再发第二个上游的响应会造成响应混杂。
	//	因此这里保持 failed 原值——
	//	降级链会因「内容已透传」而自然终止，
	//	这正是我们想要的行为。
	if scope.upstreamIdleTimedOut {
		upstreamFailed = true
	}

	// 响应体传输中断 → 本次上游调用算失败。
	//
	// WHY 必须单独判定：
	//	中断发生在响应头写出之后，状态码可能是 200，
	//	按状态码判定会记成成功——
	//	但响应体被截断，业务方拿到的是不完整内容，
	//	这是一次真实的上游侧失败，必须计入熔断统计。
	//
	// NOTE: 空闲超时最终也会走到这里（中断的一种），
	//	两个标记并存，谁触发都记失败。
	if bodyAborted {
		upstreamFailed = true
	}

	// 熔断记账：本次尝试的结果计入该上游的熔断状态。
	//
	// WHY 放在这里而不是转发循环外：
	//   熔断器统计的是「上游连续失败多少次」，
	//   每一次真实打向上游的调用都算一次。
	//   放在循环外只记最后一次会让阈值被放大：
	//     - 降级链上前面候选的失败从未入账，
	//       该上游的失败计数永远是 0，永远不会熔断；
	//     - 重试链上 N 次失败只记 1 次，
	//       实际阈值被放大成「N × 配置阈值」。
	//
	// IMPORTANT: 用背景上下文而不是 r.Context()：
	//   客户端可能在响应写完前断开（ctx 已取消），
	//   带着取消的 ctx 记账会丢掉这次真实的失败，
	//   熔断器的打开时刻被推迟。
	//
	// NOTE: 熔断跳过与并发满跳过的两个分支是提前 return，
	//   走不到这里——它们压根没访问上游，不能计入失败计数。
	//
	// IMPORTANT: 记账用 upstreamFailed 而不是 failed。
	//	两者的差别在于 4xx：
	//	  - 4xx 是调用方的问题（参数错、越权），
	//	    上游本身是健康的，不该计入它的失败计数；
	//	  - 但空闲超时是上游的问题，必须计入。
	if brk.record(context.Background(), upstreamFailed) {
		h.metrics.IncCircuitOpen(cand.Name)
	}

	// 记录部署归因信息，供遥测使用。
	//
	// IMPORTANT: 必须写进指针作用域（scope），不能写 base。
	// base 是 telemetry.Event 的值拷贝，写入在函数返回时即丢失，
	// 导致遥测里的 deployment/provider 恒为空（P6-4 同类缺陷）。
	scope.attemptCount = attemptIdx + 1
	scope.deployment = deployment
	scope.provider = provider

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
		deferred:     deferral,
		aborted:      bodyAborted,
	}
}
