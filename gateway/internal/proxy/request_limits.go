package proxy

// 本文件实现「入口请求体硬上限」，是网关的第一道身体力门槛。
//
// 问题（能力空转的典型样本）：
//
//	此前网关对请求体大小没有任何硬性约束。
//	唯一的尺寸约束是「降级重放上限」（10MB），
//	但它的语义是「超过就不做快照、降级不可用」——
//	请求体照样会被读完并转发给上游。
//
//	换句话说：一个 2GB 的请求体可以照常进入网关，
//	被完整读进内存、转发给上游、占用带宽与连接。
//	这既是内存耗尽（OOM）的入口，也是带宽被单点吃光的入口。
//
// 解决思路（用「行李寄存柜」比喻理解）：
//
//	机场行李寄存柜有尺寸上限，超过就退回去。
//	关键在于**在进入大厅之前就量尺寸**，
//	而不是让人把行李扛进大厅再发现塞不进柜子。
//
// 三条不可动摇的约束：
//
//  1. 判定必须发生在「消耗任何资源」之前。
//     超限请求不该消耗额度、不该建立上游连接、
//     不该占用上游并发名额——那些都是为「能处理的请求」准备的。
//  2. chunked 编码必须靠实际探测，不能只信 Content-Length。
//     Content-Length 缺失时长度未知，只有边读边判。
//  3. 超限请求必须返回 413，而不是 400 或 502。
//     413（Request Entity Too Large）的语义精确表达
//     「你的请求体太大」，调用方据此缩小请求即可。
//     400 会让调用方去检查参数，502 会让调用方以为上游坏了。
//
// 使用示例：
//
//	limit := h.cfg.RequestLimits.MaxBodyBytes
//	if err := h.enforceRequestBodyLimit(w, r, limit); err != nil {
//	    // 超限：写 413 并返回。
//	    return
//	}

import (
	"bytes"
	"errors"
	"io"
	"net/http"

	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/telemetry"
)

// errRequestBodyTooLarge 表示请求体超过入口硬上限。
//
// 说明：
//
//	用哨兵错误而非布尔值，是为了让调用方能区分
//	「超限拒绝」与「其他读取失败」——
//	两者的响应码与处置方式完全不同。
var errRequestBodyTooLarge = errors.New("请求体超过入口硬上限")

// enforceRequestBodyLimit 在入口处校验请求体大小。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 待校验的请求
//   - limit: [int64] 请求体上限（字节）；<= 0 表示不限制
//
// 返回说明：
//   - [int64] 实际请求体大小（字节）；长度未知且未超限时返回 -1
//   - [error] nil 表示校验通过；
//     errRequestBodyTooLarge 表示请求体超限（调用方应返回 413）
//
// 异常情况：
//   - 请求体读取失败（非超限）：视为校验通过，
//     让后续流程按原有的错误处理走——
//     网关不该在这里替上游做「拒绝」的决定。
//
// 说明：
//
//	判定分两条路径，按「代价从低到高」排列：
//
//	  - Content-Length 已知：直接比较，零成本、零读取。
//	    这是绝大多数正常客户端的形态（所有主流 SDK 都会带）。
//	  - Content-Length 未知（chunked）：实际探测。
//	    用 MaxBytesReader 边读边判，读到上限就中断。
//
//	两条路径之外还统一包了一层 MaxBytesReader：
//	防御「Content-Length 与实际长度不符」的畸形请求
//	（部分代理会改写该头），避免超量内容进入内存。
func (h *Handler) enforceRequestBodyLimit(
	w http.ResponseWriter, r *http.Request, limit int64,
) (int64, error) {
	if limit <= 0 || r == nil || r.Body == nil {
		return -1, nil
	}

	// 防御性包裹：任何后续读取点都不可能读到超过 limit 的内容。
	//
	// IMPORTANT: MaxBytesReader 传的是 ResponseWriter，
	//   它会在超限时把连接标记为「不可复用」——
	//   超限的请求体已经污染了连接，继续复用会导致响应错乱。
	r.Body = http.MaxBytesReader(w, r.Body, limit)

	// 第一条路径：Content-Length 已知且超限 → 立即拒绝。
	//
	// WHY 先看这个：
	//	绝大多数正常客户端都会带 Content-Length，
	//	这一判定能在不触碰请求体的情况下拒掉超大请求——
	//	超限内容一个字节都不会进入网关的内存。
	if r.ContentLength > limit {
		return r.ContentLength, errRequestBodyTooLarge
	}

	// 第二条路径：Content-Length 未知 → 实际探测。
	//
	// NOTE: ContentLength 为 -1 表示长度未知（chunked 编码）。
	//   此时只能靠实际读取判断——但读取是有界的：
	//   最多读到 limit+1 字节就能判定超限，
	//   超限内容不会全部进入内存。
	if r.ContentLength >= 0 {
		return -1, nil
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		// 读取失败：区分「因超限而中断」与「其他读取失败」。
		//
		// IMPORTANT: 超限必须与普通失败区分开。
		//   超限 → 413（调用方该缩小请求）；
		//   其他失败 → 交给后续流程按原样处理。
		if isBodyTooLargeErr(err) {
			return int64(len(raw)), errRequestBodyTooLarge
		}
		// 普通读取失败：把已读部分接回去，请求体尽量保持完整。
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), r.Body))
		return -1, nil
	}

	// 读到了 limit+1 字节：确定超限。
	if int64(len(raw)) > limit {
		return int64(len(raw)), errRequestBodyTooLarge
	}

	// 未超限：请求体已被完整读出，直接换成一个内存副本。
	//
	// WHY 用 bytes.NewReader 而不是 MultiReader：
	//	探测阶段已经把 body 读到 EOF，
	//	用 MultiReader 套一层空壳只会多一次间接。
	r.Body = io.NopCloser(bytes.NewReader(raw))
	return int64(len(raw)), nil
}

// isBodyTooLargeErr 判断错误是否由请求体超限引起。
//
// 参数说明：
//   - err: [error] 待判断的错误
//
// 返回说明：
//   - [bool] true 表示是超限错误
//
// 说明：
//
//	http.MaxBytesReader 超限时返回 *http.MaxBytesError，
//	但它可能被包装（io.Copy / 传输层会包一层），
//	所以要用 errors.As 沿错误链查找。
func isBodyTooLargeErr(err error) bool {
	if err == nil {
		return false
	}
	var tooLarge *http.MaxBytesError
	return errors.As(err, &tooLarge)
}

// rejectOversizedBody 拒绝超限请求并返回 413。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 触发超限的请求
//   - route: [*config.RouteConfig] 命中的路由
//   - base: [telemetry.Event] 遥测事件基线
//   - requestID: [string] 请求 ID
//   - limit: [int64] 请求体上限（字节）
//   - actual: [int64] 实际请求体大小（字节）；未知时传 -1
//
// 说明：
//
//	返回 413 而不是 400：
//	400 表示「请求格式非法」，会让调用方去检查参数；
//	413 表示「请求体太大」，调用方该做的是缩小请求。
//	两者对调用方的处置动作完全不同，不能混用。
func (h *Handler) rejectOversizedBody(
	w http.ResponseWriter,
	r *http.Request,
	route *config.RouteConfig,
	base telemetry.Event,
	requestID string,
	limit int64,
	actual int64,
) {
	h.log.Warn("请求体超过入口硬上限，已拒绝",
		"upstream", route.Upstream,
		"path", r.URL.Path,
		"limit_bytes", limit,
		"actual_bytes", actual,
		"request_id", requestID)

	// 指标与遥测：超限是可观测事件，必须能被监控发现。
	h.metrics.IncRequestTooLarge(route.Upstream)

	// NOTE: 超限请求没有打到上游，不计入上游失败统计——
	//   那会误伤上游的健康度（上游压根没收到这个请求）。
	h.emitRejected(base, http.StatusRequestEntityTooLarge, "request_body_too_large")

	writeOpenAIError(w, http.StatusRequestEntityTooLarge, errTypeInvalidRequest,
		"request_body_too_large",
		"请求体超过网关允许的大小上限", requestID)
}
