package proxy

// 本文件实现「响应暂存器」，为 Fallback 降级争取回旋余地。
//
// WHY（为什么必须有它）：
//
//	降级的判定依据是「上游返回了 5xx」。
//	但如果上游响应直接写给客户端，
//	等网关看到 5xx 时，错误响应体已经发出去了——
//	此时再发第二个上游的响应，客户端会收到两段内容交织的畸形响应。
//
//	更要命的是，这会让降级在真实场景下「永远不触发」：
//	每一个 5xx 都伴随一个响应体，
//	每一次 5xx 都已经写给了客户端，
//	于是每一次都被判定为「已写出响应体，不可降级」。
//	Fallback 开关是开的，能力却是空转的。
//
// 解决思路（用「快递 analogy」理解）：
//
//	降级像「快递投递失败就改派下一家快递公司」。
//	关键在于**东西还没送到客户手里之前**才能改派：
//	- 如果已经送到客户手上（已透传给客户端），改派会让客户收到两份货；
//	- 所以要把「5xx 响应」先暂存在网关内部（暂存区），
//	  确认能改派就丢弃暂存区、直接改派，
//	  确认不能改派（已经是最后一个候选）才把暂存区交给客户。
//
// 三条不变量：
//  1. 只有 5xx 会被暂存。2xx 与 4xx 直接透传——
//     2xx 是成功（没有降级必要），4xx 是调用方的问题（换上游也没用）。
//  2. 暂存的响应体有上限。超过上限说明这不是一个「错误响应」而是异常大响应，
//     放弃改派、直接透传（宁可不能降级，也不能截断响应）。
//  3. 2xx 响应全程直通，不做任何缓冲——
//     SSE 流式响应的实时性是第一优先，缓冲会毁掉它。

import (
	"bytes"
	"encoding/json"
	"net/http"
)

// maxHeldResponseBytes 是可暂存的响应体上限（字节）。
//
// 说明：
//
//	暂存区是网关的内存开销，必须封顶。
//	超过上限即放弃暂存、直接透传（见 deferredWriter.Write）。
const maxHeldResponseBytes = 1 << 20

// deferredWriter 暂存上游响应，为降级重试保留回旋余地。
//
// 使用示例：
//
//	dw := newDeferredWriter(w)
//	// ...把它交给 ReverseProxy...
//	if attemptFailed && hasNextCandidate {
//	    dw.discard() // 丢弃，改派下一个上游
//	} else {
//	    dw.flush()   // 交给客户端
//	}
type deferredWriter struct {
	// target 是真实客户端写入器。
	target http.ResponseWriter
	// header 是本次尝试独立持有的响应头。
	//
	// IMPORTANT: 必须独立持有，不能直接用客户端的 header map。
	//   否则第一次尝试的 5xx 响应头会污染第二次尝试的响应——
	//   上游 A 的 Content-Type / X-Request-Id 会残留在
	//   上游 B 的成功响应里，客户端拿到的是「张冠李戴」的响应。
	header http.Header
	// body 是暂存的响应体。
	body bytes.Buffer
	// status 是暂存的状态码。
	status int
	// wroteHeader 标记是否已经收到过 WriteHeader 调用。
	wroteHeader bool
	// passed 标记是否已透传给客户端。
	//
	// 说明：
	//
	//	一旦透传，客户端手上就有了内容，不能再改派——
	//	这是降级的硬边界。
	passed bool
	// discarded 标记暂存区已被丢弃。
	discarded bool
	// limit 是暂存上限（字节）。
	limit int
}

// newDeferredWriter 创建一个响应暂存器。
//
// 参数说明：
//   - target: [http.ResponseWriter] 真实客户端写入器
//
// 返回说明：
//   - [*deferredWriter] 暂存器实例
func newDeferredWriter(target http.ResponseWriter) *deferredWriter {
	return &deferredWriter{
		target: target,
		header: make(http.Header),
		status: http.StatusOK,
		limit:  maxHeldResponseBytes,
	}
}

// Header 返回本次尝试独立持有的响应头。
//
// 参数说明：
//   - 无
//
// 返回说明：
//   - [http.Header] 响应头映射
func (d *deferredWriter) Header() http.Header {
	return d.header
}

// WriteHeader 处理上游响应头。
//
// 参数说明：
//   - code: [int] HTTP 状态码
//
// 说明：
//
//	5xx → 暂存（保留改派余地）；
//	其他（2xx/3xx/4xx）→ 直接透传给客户端。
func (d *deferredWriter) WriteHeader(code int) {
	if d.wroteHeader {
		return
	}
	d.wroteHeader = true
	d.status = code

	if code < http.StatusInternalServerError {
		// 成功或调用方错误：没有改派必要，直接透传。
		d.passThrough()
		return
	}
	// 5xx：暂存，等调用方决定「丢弃改派」还是「交付客户端」。
}

// Write 写入响应体。
//
// 参数说明：
//   - b: [[]byte] 数据
//
// 返回说明：
//   - [int] 写入字节数
//   - [error] 写入错误
func (d *deferredWriter) Write(b []byte) (int, error) {
	if d.discarded {
		// 暂存区已丢弃：数据无处可去，假装写成功（上游已收到响应）。
		return len(b), nil
	}
	if d.passed {
		return d.target.Write(b)
	}
	if !d.wroteHeader {
		// 没有显式 WriteHeader 就开始写体：按 HTTP 语义这是 200 成功响应，
		// 不能暂存（暂存成功响应毫无意义），直接透传。
		d.wroteHeader = true
		d.passThrough()
		return d.target.Write(b)
	}
	// 暂存模式下超过上限：放弃改派，直接透传。
	//
	// WHY: 宁可「不能降级」也不能「截断响应」——
	//	截断的成功响应比不能降级严重得多。
	if d.body.Len()+len(b) > d.limit {
		d.passThrough()
		return d.target.Write(b)
	}
	return d.body.Write(b)
}

// Flush 刷新缓冲。
//
// 说明：
//
//	透传模式下转发真实的 Flush；
//	暂存模式下是空操作——错误响应不需要实时性，
//	而且此时还没决定要不要交给客户端。
func (d *deferredWriter) Flush() {
	if !d.passed {
		return
	}
	if f, ok := d.target.(http.Flusher); ok {
		f.Flush()
	}
}

// passThrough 把暂存的内容透传给客户端，并转入透传模式。
//
// 说明：
//
//	此后响应头与响应体都直通客户端，不再保留改派余地。
func (d *deferredWriter) passThrough() {
	if d.passed {
		return
	}
	d.passed = true
	// 复制暂存的响应头到客户端（覆盖同名头，不清空客户端已有的头）。
	for key, values := range d.header {
		d.target.Header()[key] = values
	}
	d.target.WriteHeader(d.status)
	if d.body.Len() > 0 {
		_, _ = d.target.Write(d.body.Bytes())
		d.body.Reset()
	}
}

// discard 丢弃暂存区，表示本次尝试的响应作废、可以改派。
//
// 说明：
//
//	丢弃后本次尝试的响应不会到达客户端。
func (d *deferredWriter) discard() {
	if d.passed {
		// 已经透传过了，客户端手上已有内容，无法作废。
		return
	}
	d.discarded = true
	d.body.Reset()
}

// flush 把暂存区交付给客户端。
//
// 说明：
//
//	用于「已经是最后一个候选，没有改派余地」的场景：
//	把暂存的上游错误原样交给客户端，让业务方看到真实的失败原因。
func (d *deferredWriter) flush() {
	if d.passed || d.discarded {
		return
	}
	d.passThrough()
}

// passedThrough 报告响应是否已经透传给客户端。
//
// 返回说明：
//   - [bool] true 表示客户端手上已经有内容，不能再改派
func (d *deferredWriter) passedThrough() bool {
	return d.passed
}

// newDeferredError 构造一个携带 OpenAI 形状错误体的暂存响应。
//
// 参数说明：
//   - w: [http.ResponseWriter] 真实的目标写入器（客户端）
//   - status: [int] HTTP 状态码
//   - errType: [string] 错误类型，如 api_error
//   - code: [string] 具体错误码
//   - message: [string] 错误描述
//   - requestID: [string] 请求 ID
//
// 返回说明：
//   - [*deferredWriter] 携带错误响应体的暂存器
//
// 说明：
//
//	用于「本次尝试压根没打到上游」的分支：
//
//	  - 上游熔断跳过；
//	  - 上游并发已满跳过。
//
//	这些分支没有上游响应可透传，
//	但客户端必须收到明确的错误响应而不是 200 空响应。
//
//	注意错误体同样走暂存——
//	若后面还有候选能成功，这个错误体要被丢弃；
//	否则客户端会收到「错误体 + 成功响应」交织的畸形响应。
func (h *Handler) newDeferredError(
	w http.ResponseWriter, status int, errType, code, message, requestID string,
) *deferredWriter {
	d := newDeferredWriter(w)

	payload := openAIError{
		Error: openAIErrorDetail{
			Message:   message,
			Type:      errType,
			Param:     "",
			Code:      code,
			RequestID: requestID,
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		// 编码失败概率极低（结构体全是字符串），退化为纯文本错误。
		encoded = []byte(`{"error":{"message":"内部错误","type":"api_error"}}`)
	}

	d.header.Set("Content-Type", "application/json")
	d.header.Set(HeaderRequestID, requestID)
	d.status = status
	d.wroteHeader = true
	_, _ = d.body.Write(encoded)
	return d
}
