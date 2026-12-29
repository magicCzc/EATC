// Package main 是 Phase 0 的协议测试桩上游。
//
// 用途：为链路验证提供一个 OpenAI 兼容的模型端点，使 Higress/New API/LiteLLM
// 的转发、SSE、Token 统计、错误码透传、Fallback 等行为可被真实观测。
//
// 重要边界：
//   - 本程序只用于 Phase 0 集成验证，不是真实模型，不产生真实推理结果。
//   - 返回的 usage 是按固定规则计算的确定性数值，用于验证两侧统计口径是否一致。
//   - 严禁在生产链路中启用。
//
// 运行示例：
// >>> go run ./main.go -listen 127.0.0.1:4100
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// 桩上游的行为开关，通过模型名区分。
const (
	// ModelNormal 正常返回。
	ModelNormal = "mock-gpt-4o"
	// ModelFail 始终返回 500，用于触发 LiteLLM 的 fallback 与熔断路径。
	ModelFail = "mock-fail"
	// ModelSlow 响应较慢，用于验证超时行为。
	ModelSlow = "mock-slow"
)

// 错误码场景模型名，用于验证上游错误码是否原样透传给客户端。
//
// 说明：
//
//	PRD 2.4 节要求验证「上游错误码」。5xx 会被 LiteLLM 的 fallback
//	机制吃掉（转成 200 或 500），因此 4xx 必须单独验证透传路径。
const (
	// ModelErr400 上游返回 400 参数错误。
	ModelErr400 = "mock-err400"
	// ModelErr401 上游返回 401 鉴权失败。
	ModelErr401 = "mock-err401"
	// ModelErr429 上游返回 429 限流。
	ModelErr429 = "mock-err429"
)

// slowDelay 是 slow 模型的人为延迟时长。
//
// 说明：
//
//	必须大于 LiteLLM 侧为该模型配置的 timeout，才能触发超时路径。
const slowDelay = 30 * time.Second

// errorScenes 是模型名到上游错误码的映射。
var errorScenes = map[string]int{
	ModelErr400: http.StatusBadRequest,
	ModelErr401: http.StatusUnauthorized,
	ModelErr429: http.StatusTooManyRequests,
}

func main() {
	listen := flag.String("listen", "127.0.0.1:4100", "监听地址")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", handleModels)
	mux.HandleFunc("/v1/chat/completions", handleChatCompletions)
	// 多模态端点：用于验证端点分类能力。
	//
	// WHY 需要它们：
	//	网关按请求路径判定端点类别（chat/embedding/image/audio/moderation），
	//	没有这些端点就验证不了「图像/音频/审核请求被正确归类」，
	//	端点分类能力只能停留在「看起来对」的层面。
	mux.HandleFunc("/v1/embeddings", handleEmbeddings)
	mux.HandleFunc("/v1/images/generations", handleImageGenerations)
	mux.HandleFunc("/v1/audio/speech", handleAudioSpeech)
	mux.HandleFunc("/v1/audio/transcriptions", handleAudioTranscriptions)
	mux.HandleFunc("/v1/moderations", handleModerations)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"status":"ok"}`)
	})

	srv := &http.Server{
		Addr:         *listen,
		Handler:      mux,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 0, // SSE 需要长连接
	}
	log.Printf("协议测试桩上游已启动: http://%s", *listen)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

// lookupErrorScene 按模型名查找对应的上游错误码。
//
// 参数说明：
// - model: [string] 请求的模型名
//
// 返回说明：
// - [int] HTTP 错误码，未命中场景时返回 0
// - [bool] 是否命中错误码场景
func lookupErrorScene(model string) (int, bool) {
	for name, code := range errorScenes {
		if strings.Contains(model, name) {
			return code, true
		}
	}
	return 0, false
}

// errorTypeName 把 HTTP 状态码映射为 OpenAI 兼容的错误类型名。
//
// 参数说明：
// - code: [int] HTTP 状态码
//
// 返回说明：
// - [string] 错误类型名
func errorTypeName(code int) string {
	switch code {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	default:
		return "api_error"
	}
}

// handleModels 返回模型列表，模拟供应商的 /v1/models。
//
// 参数说明：
// - w: [http.ResponseWriter] 响应写入器
// - r: [*http.Request] 请求
func handleModels(w http.ResponseWriter, r *http.Request) {
	// 预分配容量：固定模型 3 个 + 每个错误场景 1 个。
	models := make([]map[string]any, 0, 3+len(errorScenes))
	models = append(models,
		map[string]any{"id": ModelNormal, "object": "model", "owned_by": "mock"},
		map[string]any{"id": ModelFail, "object": "model", "owned_by": "mock"},
		map[string]any{"id": ModelSlow, "object": "model", "owned_by": "mock"},
	)
	for name := range errorScenes {
		models = append(models, map[string]any{
			"id": name, "object": "model", "owned_by": "mock",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   models,
	})
}

// chatRequest 是 OpenAI 兼容的请求体（仅取本桩需要的字段）。
type chatRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
	Stream bool             `json:"stream"`
	Tools  []map[string]any `json:"tools"`
}

// handleChatCompletions 处理聊天补全请求，兼容非流式与 SSE 流式。
//
// 参数说明：
// - w: [http.ResponseWriter] 响应写入器
// - r: [*http.Request] 请求
func handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{"message": fmt.Sprintf("请求体解析失败: %v", err), "type": "invalid_request_error"},
		})
		return
	}

	// 上游请求 ID：模拟真实供应商回传自己的请求编号。
	// 这是打通「New API upstream_request_id ← LiteLLM ← 供应商」链路的关键。
	upstreamRequestID := fmt.Sprintf("mockup-%d", time.Now().UnixNano())
	w.Header().Set("x-request-id", upstreamRequestID)

	// 失败模型：用于验证 Fallback 与错误码透传。
	if strings.Contains(req.Model, "fail") {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": map[string]any{"message": "桩上游模拟的内部错误", "type": "server_error"},
		})
		return
	}

	// 可配置错误码场景：用于验证上游 4xx 错误码是否原样透传。
	// IMPORTANT: 这些场景不能走 fallback，否则错误码会被 5xx 路径覆盖。
	if code, ok := lookupErrorScene(req.Model); ok {
		// 回显用户最后一条消息：模拟真实供应商把请求原文拼进错误
		// 消息的行为（如「invalid content: <原文>」）。
		// 该回显是 P2-3 PII 脱敏护栏的端到端验证载体——
		// 若用户消息含手机号/身份证，网关日志里的 detail 必须已脱敏。
		lastContent := ""
		if len(req.Messages) > 0 {
			lastContent = req.Messages[len(req.Messages)-1].Content
		}
		writeJSON(w, code, map[string]any{
			"error": map[string]any{
				"message": fmt.Sprintf("桩上游模拟的 %d 错误, 收到内容: %s", code, lastContent),
				"type":    errorTypeName(code),
				"code":    code,
			},
		})
		return
	}

	if strings.Contains(req.Model, "slow") {
		time.Sleep(slowDelay)
	}

	// Function Calling 请求：返回工具调用结构，用于验证协议兼容性。
	if len(req.Tools) > 0 {
		handleFunctionCall(w, req, upstreamRequestID)
		return
	}

	if req.Stream {
		handleStream(w, req)
		return
	}
	handleNonStream(w, req, upstreamRequestID)
}

// handleNonStream 返回非流式响应。
//
// 参数说明：
// - w: [http.ResponseWriter] 响应写入器
// - req: [chatRequest] 请求体
// - upstreamRequestID: [string] 上游请求 ID
func handleNonStream(w http.ResponseWriter, req chatRequest, upstreamRequestID string) {
	content := "这是协议测试桩返回的固定回复内容。"
	promptTokens := estimateTokens(req.Messages)
	completionTokens := estimateTokensText(content)

	writeJSON(w, http.StatusOK, map[string]any{
		"id":                 fmt.Sprintf("chatcmpl-mock-%d", time.Now().UnixNano()),
		"object":             "chat.completion",
		"created":            time.Now().Unix(),
		"model":              req.Model,
		"system_fingerprint": "fp_mock",
		"choices": []map[string]any{
			{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": content},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     promptTokens,
			"completion_tokens": completionTokens,
			"total_tokens":      promptTokens + completionTokens,
		},
		// 把上游请求 ID 放进响应体，便于日志比对。
		"mock_upstream_request_id": upstreamRequestID,
	})
}

// handleFunctionCall 返回 Function Calling 结构响应。
//
// 参数说明：
// - w: [http.ResponseWriter] 响应写入器
// - req: [chatRequest] 请求体
// - upstreamRequestID: [string] 上游请求 ID
func handleFunctionCall(w http.ResponseWriter, req chatRequest, upstreamRequestID string) {
	promptTokens := estimateTokens(req.Messages)

	writeJSON(w, http.StatusOK, map[string]any{
		"id":      fmt.Sprintf("chatcmpl-mock-fc-%d", time.Now().UnixNano()),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   req.Model,
		"choices": []map[string]any{
			{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": nil,
					"tool_calls": []map[string]any{
						{
							"id":   "call_mock_001",
							"type": "function",
							"function": map[string]any{
								"name":      "get_weather",
								"arguments": `{"city":"Beijing"}`,
							},
						},
					},
				},
				"finish_reason": "tool_calls",
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     promptTokens,
			"completion_tokens": 10,
			"total_tokens":      promptTokens + 10,
		},
		"mock_upstream_request_id": upstreamRequestID,
	})
}

// handleStream 返回 SSE 流式响应。
//
// IMPORTANT: 最后一个 data 帧必须带 usage，否则下游无法统计 Token。
// 该行为与 OpenAI 官方 stream_options.include_usage 的语义一致。
//
// 参数说明：
// - w: [http.ResponseWriter] 响应写入器
// - req: [chatRequest] 请求体
func handleStream(w http.ResponseWriter, req chatRequest) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	flusher, ok := w.(http.Flusher)
	if !ok {
		log.Println("响应写入器不支持 Flush，SSE 无法正常工作")
		return
	}

	chunks := []string{"这是", "协议测试桩", "返回的", "流式", "内容"}
	promptTokens := estimateTokens(req.Messages)
	completionTokens := 0

	for i, chunk := range chunks {
		completionTokens += estimateTokensText(chunk)
		frame := map[string]any{
			"id":      fmt.Sprintf("chatcmpl-mock-stream-%d", time.Now().UnixNano()),
			"object":  "chat.completion.chunk",
			"created": time.Now().Unix(),
			"model":   req.Model,
			"choices": []map[string]any{
				{
					"index":         0,
					"delta":         map[string]any{"content": chunk},
					"finish_reason": nil,
				},
			},
		}
		writeSSE(w, frame)
		flusher.Flush()
		time.Sleep(120 * time.Millisecond)
		_ = i
	}

	// 结束帧
	writeSSE(w, map[string]any{
		"id":      "chatcmpl-mock-stream-end",
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"model":   req.Model,
		"choices": []map[string]any{
			{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"},
		},
	})
	flusher.Flush()

	// 携带 usage 的统计帧
	writeSSE(w, map[string]any{
		"id":      "chatcmpl-mock-stream-usage",
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"model":   req.Model,
		"choices": []map[string]any{},
		"usage": map[string]any{
			"prompt_tokens":     promptTokens,
			"completion_tokens": completionTokens,
			"total_tokens":      promptTokens + completionTokens,
		},
	})
	flusher.Flush()

	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

// writeSSE 写入一个 SSE 事件帧。
//
// 参数说明：
// - w: [http.ResponseWriter] 响应写入器
// - payload: [any] 事件负载
func writeSSE(w http.ResponseWriter, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "data: %s\n\n", data)
}

// writeJSON 写出 JSON 响应。
//
// 参数说明：
// - w: [http.ResponseWriter] 响应写入器
// - status: [int] HTTP 状态码
// - payload: [any] 负载
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// estimateTokens 按固定规则估算请求侧 Token 数（每 4 个字符 1 Token）。
//
// 参数说明：
// - messages: [chatRequest 中的消息列表] 消息列表
//
// 返回说明：
// - [int] 估算的 prompt token 数
func estimateTokens(messages []struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}) int {
	total := 0
	for _, m := range messages {
		total += estimateTokensText(m.Role) + estimateTokensText(m.Content)
	}
	if total == 0 {
		return 1
	}
	return total
}

// estimateTokensText 按固定规则估算文本 Token 数（每 4 个字符 1 Token，最小 1）。
//
// 参数说明：
// - text: [string] 文本
//
// 返回说明：
// - [int] 估算的 token 数
func estimateTokensText(text string) int {
	if text == "" {
		return 0
	}
	n := len([]rune(text))/4 + 1
	return n
}

// ============================================================
// 多模态端点
//
// WHY 单独一节：
//	网关按请求路径判定端点类别，
//	这些端点是「分类是否正确」的可观测载体。
//	没有它们，端点分类就只能靠读代码确认，无法端到端验证。
// ============================================================

// handleEmbeddings 返回向量嵌入响应。
//
// 参数说明：
// - w: [http.ResponseWriter] 响应写入器
// - r: [*http.Request] 请求
//
// 说明：
//
//	usage 里只报 prompt_tokens（嵌入没有输出 Token），
//	与 OpenAI 的 embeddings 响应结构一致。
func handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model string `json:"model"`
		Input string `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{
				"message": fmt.Sprintf("请求体解析失败: %v", err),
				"type":    "invalid_request_error",
			},
		})
		return
	}

	promptTokens := estimateTokensText(req.Input)
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"model":  req.Model,
		"data": []map[string]any{
			{"object": "embedding", "index": 0, "embedding": []float64{0.1, 0.2, 0.3}},
		},
		"usage": map[string]any{
			"prompt_tokens": promptTokens,
			"total_tokens":  promptTokens,
		},
	})
}

// handleImageGenerations 返回图像生成响应。
//
// 参数说明：
// - w: [http.ResponseWriter] 响应写入器
// - r: [*http.Request] 请求
//
// 说明：
//
//	图像生成没有 Token 计量口径（按张计费），
//	因此响应里不带 usage——
//	这正好验证网关在无 usage 时会走「估算」而非「漏记」。
func handleImageGenerations(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model  string `json:"model"`
		Prompt string `json:"prompt"`
		N      int    `json:"n"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{
				"message": fmt.Sprintf("请求体解析失败: %v", err),
				"type":    "invalid_request_error",
			},
		})
		return
	}

	n := req.N
	if n <= 0 {
		n = 1
	}
	data := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		data = append(data, map[string]any{
			"url": fmt.Sprintf("https://mock.local/image-%d.png", i),
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"created": time.Now().Unix(),
		"model":   req.Model,
		"data":    data,
	})
}

// handleAudioSpeech 返回语音合成响应。
//
// 参数说明：
// - w: [http.ResponseWriter] 响应写入器
// - r: [*http.Request] 请求
//
// 说明：
//
//	返回二进制音频而非 JSON——
//	音频合成的响应体是音频流，这与其它端点都不同，
//	需要验证网关不会试图把响应体当 JSON 解析。
func handleAudioSpeech(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model string `json:"model"`
		Input string `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{
				"message": fmt.Sprintf("请求体解析失败: %v", err),
				"type":    "invalid_request_error",
			},
		})
		return
	}

	w.Header().Set("Content-Type", "audio/mpeg")
	w.WriteHeader(http.StatusOK)
	// 返回一小段伪音频字节，足够验证透传链路。
	_, _ = w.Write([]byte("MOCK-AUDIO-DATA"))
}

// handleAudioTranscriptions 返回语音识别响应。
//
// 参数说明：
// - w: [http.ResponseWriter] 响应写入器
// - r: [*http.Request] 请求
//
// 说明：
//
//	语音识别是 multipart/form-data 上传（不是 JSON），
//	需要验证网关的请求体处理对 multipart 同样成立。
func handleAudioTranscriptions(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		// 非 multipart 请求也允许按普通表单处理。
		_ = r.ParseForm()
	}

	model := r.FormValue("model")
	writeJSON(w, http.StatusOK, map[string]any{
		"text":  "这是协议测试桩返回的固定转写文本。",
		"model": model,
		"usage": map[string]any{
			// 音频按秒计费，这里用 token 字段承载时长以便观测。
			"prompt_tokens": 10,
			"total_tokens":  10,
		},
	})
}

// handleModerations 返回内容审核响应。
//
// 参数说明：
// - w: [http.ResponseWriter] 响应写入器
// - r: [*http.Request] 请求
//
// 说明：
//
//	审核结果是平台的合规义务，
//	默认判定为「安全」，用于验证审核端点的分类与透传。
func handleModerations(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model string `json:"model"`
		Input string `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{
				"message": fmt.Sprintf("请求体解析失败: %v", err),
				"type":    "invalid_request_error",
			},
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":    fmt.Sprintf("modr-mock-%d", time.Now().UnixNano()),
		"model": req.Model,
		"results": []map[string]any{
			{
				"flagged":         false,
				"categories":      map[string]any{},
				"category_scores": map[string]any{},
			},
		},
	})
}
