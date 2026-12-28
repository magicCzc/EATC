package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// usageTailLimit 是响应尾部扫描缓冲的上限（字节）。
//
// 说明：
//
//	OpenAI 兼容协议把 usage 放在响应末尾：非流式是 JSON 体的最后一段，
//	流式是 [DONE] 之前的那一帧。因此只需保留尾部若干字节即可取到真实用量，
//	无需为统计而把整个响应体留在内存里。
const usageTailLimit = 32 << 10

// usageHeadLimit 是响应头部缓冲的上限（字节）。
//
// 说明：
//
//	OpenAI 兼容响应里的 "model" 字段位于 JSON 体开头
//	（非流式）或第一帧（流式），因此需要保留响应头部若干字节，
//	才能拿到上游真实返回的模型标识——它可能与请求时的模型名不同
//	（模型名映射 / Fallback 场景）。
const usageHeadLimit = 4 << 10

// usageWriter 包装响应写入器，用于采集 Token 用量与首字节时刻。
//
// IMPORTANT: 必须实现 http.Flusher，否则 SSE 流式响应会被缓冲，
// 客户端无法实时收到增量数据。
type usageWriter struct {
	// http.ResponseWriter 是底层响应写入器。
	http.ResponseWriter
	// tail 是响应尾部滚动缓冲，用于扫描 usage 字段。
	tail []byte
	// head 是响应头部缓冲，用于扫描上游真实返回的 model 字段。
	head []byte
	// firstWriteAt 记录首个响应字节写出的时刻，用于计算首 token 延迟。
	firstWriteAt time.Time
	// wroteHeader 标记是否已写过响应头。
	wroteHeader bool
}

// Write 写入响应体并同步采集尾部数据。
//
// 参数说明：
// - b: [[]byte] 数据
//
// 返回说明：
// - [int] 写入字节数
// - [error] 写入错误
func (w *usageWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.wroteHeader = true
	}
	// 首个字节时刻即首 token 到达时刻（流式场景下首个数据帧近似 TTFT）。
	if w.firstWriteAt.IsZero() {
		w.firstWriteAt = time.Now()
	}
	w.appendTail(b)
	w.appendHead(b)
	return w.ResponseWriter.Write(b)
}

// WriteHeader 透传状态码。
//
// 参数说明：
// - code: [int] HTTP 状态码
func (w *usageWriter) WriteHeader(code int) {
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(code)
}

// Flush 立即刷新缓冲，保证 SSE 实时性。
func (w *usageWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// appendTail 把新数据追加到尾部滚动缓冲，超出上限时丢弃最旧的部分。
//
// 参数说明：
// - b: [[]byte] 新数据
func (w *usageWriter) appendTail(b []byte) {
	w.tail = append(w.tail, b...)
	if len(w.tail) > usageTailLimit {
		// 保留最新的 usageTailLimit 字节，usage 必定落在其中。
		w.tail = w.tail[len(w.tail)-usageTailLimit:]
	}
}

// appendHead 把新数据追加到头部缓冲，超出上限时丢弃多余部分。
//
// 参数说明：
// - b: [[]byte] 新数据
//
// 说明：
//
//	头部缓冲只保留响应最初的一段内容，用于提取 model 字段。
func (w *usageWriter) appendHead(b []byte) {
	if len(w.head) >= usageHeadLimit {
		return
	}
	remaining := usageHeadLimit - len(w.head)
	if len(b) > remaining {
		b = b[:remaining]
	}
	w.head = append(w.head, b...)
}

// extractResponseModel 从响应体中解析上游真实返回的模型名。
//
// 参数说明：
// - raw: [[]byte] 响应体头部字节
//
// 返回说明：
// - [string] 模型名，未找到返回空串
//
// 说明：
//
//	请求时的模型名可能是映射别名（如 "eatc-main"），
//	上游实际服务的模型（如 "gpt-4o"）只有在响应里才有。
//	成本核算必须用真实模型对应的价格，否则会算错账。
func extractResponseModel(raw []byte) string {
	idx := bytes.Index(raw, []byte(`"model"`))
	if idx < 0 {
		return ""
	}
	rest := raw[idx+len(`"model"`):]
	colon := bytes.IndexByte(rest, ':')
	if colon < 0 {
		return ""
	}
	rest = bytes.TrimLeft(rest[colon+1:], " \t\r\n")
	if len(rest) == 0 || rest[0] != '"' {
		return ""
	}
	// 找到闭合引号。
	end := bytes.IndexByte(rest[1:], '"')
	if end < 0 {
		return ""
	}
	return string(rest[1 : end+1])
}

// usageResult 保存从响应中解析出的 Token 用量。
type usageResult struct {
	// InputTokens 是输入（提示词）Token 数。
	InputTokens int
	// OutputTokens 是输出（补全）Token 数。
	OutputTokens int
	// CachedTokens 是命中上游提示词缓存的 Token 数。
	CachedTokens int
	// Found 表示是否成功解析到 usage。
	Found bool
}

// usagePayload 是 usage 字段的兼容解析结构。
//
// NOTE: 同时兼容 OpenAI 的 prompt_tokens/completion_tokens 与
// 部分供应商使用的 input_tokens/output_tokens 两种命名。
type usagePayload struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	TotalTokens      int `json:"total_tokens"`
	PromptDetails    struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

// extractUsage 从响应体尾部解析 Token 用量。
//
// 参数说明：
// - raw: [[]byte] 响应体尾部字节
//
// 返回说明：
// - [usageResult] 解析出的用量，Found 为 false 表示未找到 usage
//
// 说明：
//
//	采用「定位 usage 键 → 大括号配对 → 解析该子对象」的方式，
//	而非对整个响应体做 JSON 反序列化。这样对 SSE 与非流式 JSON 通用，
//	且不受嵌套结构影响。
func extractUsage(raw []byte) usageResult {
	idx := bytes.Index(raw, []byte(`"usage"`))
	if idx < 0 {
		return usageResult{}
	}

	// 从 "usage" 之后定位冒号与左花括号。
	rest := raw[idx+len(`"usage"`):]
	colon := bytes.IndexByte(rest, ':')
	if colon < 0 {
		return usageResult{}
	}
	rest = rest[colon+1:]

	// 跳过空白后应���左花括号。
	rest = bytes.TrimLeft(rest, " \t\r\n")
	if len(rest) == 0 || rest[0] != '{' {
		return usageResult{}
	}

	// 大括号配对，注意 usage 内可能还有嵌套对象（如 completion_tokens_details）。
	depth := 0
	end := -1
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return usageResult{}
	}

	var payload usagePayload
	if err := json.Unmarshal(rest[:end+1], &payload); err != nil {
		return usageResult{}
	}

	result := usageResult{Found: true}
	result.InputTokens = payload.PromptTokens
	if result.InputTokens == 0 {
		result.InputTokens = payload.InputTokens
	}
	result.OutputTokens = payload.CompletionTokens
	if result.OutputTokens == 0 {
		result.OutputTokens = payload.OutputTokens
	}
	result.CachedTokens = payload.PromptDetails.CachedTokens
	if result.CachedTokens == 0 {
		result.CachedTokens = payload.InputDetails.CachedTokens
	}
	return result
}

// internalDetailHeader 是承载上游错误原始细节的内部响应头。
//
// 说明：
//
//	仅用于把上游原始错误信息带到服务端日志，
//	会在回传客户端前被 filterInternalHeaders 剔除。
const internalDetailHeader = "X-Eatc-Internal-Detail"

// sanitizeErrorBody 清洗上游错误响应体中的内部实现细节。
//
// 参数说明：
// - resp: [*http.Response] 上游响应
//
// 说明：
//
//	LiteLLM 在异常时会把内部细节拼进 error.message，例如：
//	  "litellm.Timeout: APITimeoutError - Request timed out.
//	   timeout value=5.0 ... Deployment Info: request_timeout: None
//	   ... LiteLLM: model group 'eatc-timeout' failed ..."
//	这些内容包含超时配置值、模型组名、组件内部字段名，
//	对调用方无用，还泄漏了内部拓扑。
//
//	处理方式：保留 OpenAI 兼容的错误形状（error.type / error.code /
//	error.message），但把 message 换成按 HTTP 状态码归类的简洁描述。
//	原始细节只写进网关日志，不返回给业务方。
//
//	IMPORTANT: 只对 4xx/5xx 且 Content-Type 为 JSON 的响应生效。
//	成功响应与流式响应一律不动。
func sanitizeErrorBody(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	if resp.StatusCode < 400 {
		return
	}
	contentType := resp.Header.Get("Content-Type")
	if !strings.Contains(strings.ToLower(contentType), "application/json") {
		return
	}

	// 错误体通常很小，但设上限避免异常上游塞入超大响应体。
	const maxErrorBodyBytes = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	_ = resp.Body.Close()
	if err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return
	}

	// 解析失败说明不是标准错误结构，原样透传，不做臆测改写。
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		resp.ContentLength = int64(len(raw))
		return
	}

	errObj, ok := payload["error"].(map[string]any)
	if !ok {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		resp.ContentLength = int64(len(raw))
		return
	}

	// 原始 message 保留在内部，供调用方写日志。
	originalMessage, _ := errObj["message"].(string)
	errObj["message"] = conciseErrorMessage(resp.StatusCode)
	// 若上游给了 error.code，保留它（那是供应商侧的错误码，有排查价值）。
	if _, hasCode := errObj["code"]; !hasCode {
		errObj["code"] = resp.StatusCode
	}
	// 把原始细节挂到响应头，供代理层记录日志。
	// IMPORTANT: 该头只存在于服务端内存中的 resp 对象上，
	// 不会随响应回传客户端——回传前会被 filterInternalHeaders 剔除。
	resp.Header.Set(internalDetailHeader, originalMessage)

	cleaned, err := json.Marshal(payload)
	if err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		resp.ContentLength = int64(len(raw))
		return
	}
	resp.Body = io.NopCloser(bytes.NewReader(cleaned))
	resp.ContentLength = int64(len(cleaned))
	resp.Header.Set("Content-Length", strconv.Itoa(len(cleaned)))
}

// conciseErrorMessage 按 HTTP 状态码生成简洁的错误描述。
//
// 参数说明：
// - status: [int] HTTP 状态码
//
// 返回说明：
// - [string] 简洁的中文错误描述
func conciseErrorMessage(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "请求参数有误"
	case http.StatusUnauthorized:
		return "鉴权失败"
	case http.StatusForbidden:
		return "无权访问该资源"
	case http.StatusNotFound:
		return "请求的资源不存在"
	case http.StatusRequestTimeout:
		return "上游模型服务超时"
	case http.StatusTooManyRequests:
		return "触发限流，请降低请求速率后重试"
	case http.StatusServiceUnavailable:
		return "上游模型服务暂不可用"
	case http.StatusBadGateway:
		return "下游组件错误"
	case http.StatusGatewayTimeout:
		return "上游模型服务超时"
	default:
		if status >= 500 {
			return "上游模型服务异常"
		}
		return "请求处理失败"
	}
}

// extractModelName 从请求体中解析模型名。
//
// 参数说明：
// - raw: [[]byte] 请求体字节
//
// 返回说明：
// - [string] 模型名，解析失败返回空串
func extractModelName(raw []byte) string {
	var payload struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.Model)
}

// extractMaxTokens 从请求体解析声明的最大输出 Token 数。
//
// 参数说明：
// - raw: [[]byte] 请求体字节
//
// 返回说明：
// - [int] 声明的最大输出 Token 数，未声明时为 0
//
// 说明：
//
//	OpenAI 兼容协议里这个字段有两个名字：max_tokens（传统）
//	与 max_completion_tokens（新推理模型）。两个都认。
func extractMaxTokens(raw []byte) int {
	var payload struct {
		MaxTokens           int `json:"max_tokens"`
		MaxCompletionTokens int `json:"max_completion_tokens"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0
	}
	if payload.MaxTokens > 0 {
		return payload.MaxTokens
	}
	return payload.MaxCompletionTokens
}

// requestScope 承载单次请求的可采集元信息。
//
// 说明：
//
//	ReverseProxy 内部会克隆请求对象，Director 与 ServeHTTP 之间
//	无法直接共享局部变量，因此通过 context 传递。
type requestScope struct {
	// model 是本次请求的模型名，用于 Token 指标的维度标签。
	model string
	// bodyBytes 是请求体字节数，用于额度预占的输入量估算。
	bodyBytes int
	// maxTokens 是请求声明的最大输出 Token 数。
	//
	// 说明：请求体里有 max_tokens 时用它估算输出余量，
	// 没有则按默认值估算。输出量在请求发出前不可知，
	// 只能按声明上限预占——这是保守做法，倾向于多冻结而非少冻结。
	maxTokens int
	// tenantID 是调用方所属企业 ID，0 表示未解析到。
	//
	// 说明：来自凭证鉴权结果（可信），用于智能体熔断的匹配键。
	//
	// IMPORTANT: 必须挂在请求作用域上，不能挂在 Handler 上——
	// Handler 是所有请求共享的，挂在上面会出现并发竞态
	//（请求 A 解析出的租户被并发请求 B 覆盖，导致熔断误判）。
	tenantID int64
	// agentSlug 是本次请求声明的智能体标识，空表示未声明。
	//
	// 说明：用途有二——
	//   1. 熔断判定；
	//   2. 随用量事件上报到控制面，落到行为审计流水。
	agentSlug string
	// attemptCount 是 Fallback 循环已执行的尝试次数。
	//
	// 说明：P6-4 引入。attemptForward 每完成一次尝试就更新它，
	// 外层转发循环结束后读它作为最终 attempt_count 上报——
	// 修复此前「值传递导致计数恒为 1」的缺陷。
	attemptCount int
	// deployment 是本次请求实际命中的部署名，空表示未解析到。
	//
	// 说明：与 attemptCount 同理，必须挂在指针作用域上。
	// 此前 attemptForward 把归因信息写进值拷贝的 base，
	// 写入在函数返回时即丢失，遥测里的 deployment/provider 恒为空。
	deployment string
	// provider 是本次请求实际命中的供应商标识，空表示未解析到。
	provider string
	// stripPrefix 是本次请求转发前需要剥离的路径前缀，空表示不剥离。
	//
	// 说明：来自路由规则的 strip_prefix 配置。
	//
	// IMPORTANT: 必须挂在请求作用域上，不能在 Director 里重新查路由。
	//   Director 处理的是 ReverseProxy 克隆出来的请求，
	//   它拿到的 URL 可能已被改写，重新匹配会命中错误的路由。
	stripPrefix string
	// isStream 是本次请求是否声明了流式响应。
	//
	// 说明：TTFT（首 token 延迟）只对流式响应有意义。
	// 非流式响应一次性返回，首字节延迟 ≈ 完整响应延迟，
	// 把它记进 TTFT 直方图会让指标完全失真。
	isStream bool
}

// 默认输出 Token 预估值。
//
// 说明：客户端未声明 max_tokens 时用这个值兜底。
// 宁可多冻结额度（结算时退还），也不能少冻结导致超发。
const defaultMaxTokensReserve = 1024

// captureRequestMeta 从请求体解析元信息并写入请求作用域。
//
// 参数说明：
// - r: [*http.Request] 待转发的请求
//
// 说明：
//
//	读取请求体后会原样还原，不影响后续转发。
//	非 JSON 或解析失败时静默跳过，模型名退化为 unknown。
//
// IMPORTANT: 必须在额度预占之前调用。
// 预占额度要按输入量与输出余量估算，这些信息只在请求体里，
// 转发之后才采集就来不及了。
func captureRequestMeta(r *http.Request) {
	scope, ok := r.Context().Value(ctxKeyScope).(*requestScope)
	if !ok || r.Body == nil {
		return
	}

	contentType := r.Header.Get("Content-Type")
	if !strings.Contains(strings.ToLower(contentType), "application/json") {
		return
	}

	const maxScanBodyBytes = 1 << 20
	if r.ContentLength > maxScanBodyBytes {
		return
	}

	raw, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		r.Body = io.NopCloser(bytes.NewReader(raw))
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))

	scope.model = extractModelName(raw)
	scope.bodyBytes = len(raw)
	scope.maxTokens = extractMaxTokens(raw)
	scope.isStream = extractStreamFlag(raw)
}

// extractStreamFlag 从请求体解析是否流式响应。
//
// 参数说明：
// - raw: [[]byte] 请求体字节
//
// 返回说明：
// - [bool] 是否声明了 stream=true
//
// 说明：
//
//	TTFT（首 token 延迟）只对流式响应有意义：
//	非流式响应是一次性返回的，首字节延迟 ≈ 完整响应延迟，
//	混进 TTFT 直方图会让指标完全失真。
//
//	判定口径：
//	  - 显式 stream=true → 流式
//	  - 显式 stream=false → 非流式
//	  - 未声明 → 非流式（OpenAI 兼容接口的缺省就是非流式）
//
//	解析失败按非流式处理：宁可少记 TTFT，不可记错。
func extractStreamFlag(raw []byte) bool {
	var payload struct {
		Stream *bool `json:"stream"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false
	}
	return payload.Stream != nil && *payload.Stream
}
