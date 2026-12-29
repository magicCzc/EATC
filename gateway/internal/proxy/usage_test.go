package proxy

import (
	"testing"
)

// TestExtractUsageNonStream 验证非流式 JSON 响应中的 usage 解析。
//
// 使用示例：
// >>> result := extractUsage([]byte(`{"model":"m","usage":{"prompt_tokens":5,"completion_tokens":6,"total_tokens":11}}`))
// >>> result.Found == true
func TestExtractUsageNonStream(t *testing.T) {
	raw := []byte(`{"id":"x","model":"eatc-main","object":"chat.completion",` +
		`"choices":[{"finish_reason":"stop","index":0}],` +
		`"usage":{"completion_tokens":5,"prompt_tokens":5,"total_tokens":10}}`)

	got := extractUsage(raw)
	if !got.Found {
		t.Fatal("期望解析到 usage，实际未找到")
	}
	if got.InputTokens != 5 {
		t.Errorf("输入 Token 期望 5，实际 %d", got.InputTokens)
	}
	if got.OutputTokens != 5 {
		t.Errorf("输出 Token 期望 5，实际 %d", got.OutputTokens)
	}
}

// TestExtractUsageSSE 验证流式 SSE 响应尾部 usage 帧的解析。
//
// 使用示例：
// >>> result := extractUsage([]byte("data: {...\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":6}}\n\ndata: [DONE]"))
// >>> result.Found == true
func TestExtractUsageSSE(t *testing.T) {
	raw := []byte("data: {\"id\":\"c\",\"model\":\"eatc-main\",\"object\":\"chat.completion.chunk\"," +
		"\"choices\":[],\"usage\":{\"completion_tokens\":6,\"prompt_tokens\":6,\"total_tokens\":12," +
		"\"completion_tokens_details\":{\"reasoning_tokens\":0,\"text_tokens\":6}}}\n\ndata: [DONE]\n")

	got := extractUsage(raw)
	if !got.Found {
		t.Fatal("期望解析到 usage，实际未找到")
	}
	if got.InputTokens != 6 {
		t.Errorf("输入 Token 期望 6，实际 %d", got.InputTokens)
	}
	if got.OutputTokens != 6 {
		t.Errorf("输出 Token 期望 6，实际 %d", got.OutputTokens)
	}
}

// TestExtractUsageNestedDetails 验证 usage 内含嵌套对象时大括号配对正确。
//
// 说明：
//
//	completion_tokens_details 是嵌套对象，若配对逻辑写成非贪婪正则会截断。
func TestExtractUsageNestedDetails(t *testing.T) {
	raw := []byte(`{"usage":{"prompt_tokens":10,"completion_tokens":20,` +
		`"completion_tokens_details":{"reasoning_tokens":5,"text_tokens":15}}}`)

	got := extractUsage(raw)
	if !got.Found {
		t.Fatal("期望解析到 usage，实际未找到")
	}
	if got.InputTokens != 10 {
		t.Errorf("输入 Token 期望 10，实际 %d", got.InputTokens)
	}
	if got.OutputTokens != 20 {
		t.Errorf("输出 Token 期望 20，实际 %d", got.OutputTokens)
	}
}

// TestExtractUsageCachedTokens 验证提示词缓存命中数的解析。
func TestExtractUsageCachedTokens(t *testing.T) {
	raw := []byte(`{"usage":{"prompt_tokens":100,"completion_tokens":5,` +
		`"prompt_tokens_details":{"cached_tokens":80}}}`)

	got := extractUsage(raw)
	if !got.Found {
		t.Fatal("期望解析到 usage，实际未找到")
	}
	if got.CachedTokens != 80 {
		t.Errorf("缓存 Token 期望 80，实际 %d", got.CachedTokens)
	}
	// 普通输入 = 总输入 - 缓存读 - 缓存写 = 100 - 80 - 0 = 20。
	if billable := got.billableInput(); billable != 20 {
		t.Errorf("普通输入 Token 期望 20，实际 %d", billable)
	}
}

// TestExtractUsageReasoningTokens 验证推理 Token 的解析。
//
// 说明：
//
//	推理 Token 必须能单独取出，否则无法回答
//	「这次调用有多少 Token 花在思考上」。
func TestExtractUsageReasoningTokens(t *testing.T) {
	raw := []byte(`{"usage":{"prompt_tokens":100,"completion_tokens":50,` +
		`"completion_tokens_details":{"reasoning_tokens":32}}}`)

	got := extractUsage(raw)
	if !got.Found {
		t.Fatal("期望解析到 usage，实际未找到")
	}
	if got.ReasoningTokens != 32 {
		t.Errorf("推理 Token 期望 32，实际 %d", got.ReasoningTokens)
	}
	// 推理 Token 已含在输出里，不参与普通输入的扣减。
	if billable := got.billableInput(); billable != 100 {
		t.Errorf("普通输入 Token 期望 100，实际 %d", billable)
	}
}

// TestExtractUsageAnthropicNativeCache 验证 Anthropic 原生缓存字段的解析。
//
// 说明：
//
//	Anthropic 把缓存拆成 cache_creation_input_tokens（写）
//	与 cache_read_input_tokens（读）两个独立字段，
//	与 OpenAI 的 prompt_tokens_details.cached_tokens 语义完全不同。
//
//	更关键的是：Anthropic 的 input_tokens **不含**缓存部分，
//	所以总输入需要补齐缓存读写，否则计价会少算。
func TestExtractUsageAnthropicNativeCache(t *testing.T) {
	raw := []byte(`{"usage":{"input_tokens":30,"output_tokens":10,` +
		`"cache_creation_input_tokens":200,"cache_read_input_tokens":500}}`)

	got := extractUsage(raw)
	if !got.Found {
		t.Fatal("期望解析到 usage，实际未找到")
	}
	if got.CachedTokens != 500 {
		t.Errorf("缓存读 Token 期望 500，实际 %d", got.CachedTokens)
	}
	if got.CacheWriteTokens != 200 {
		t.Errorf("缓存写 Token 期望 200，实际 %d", got.CacheWriteTokens)
	}
	// 总输入 = 30 + 500 + 200 = 730。
	if got.InputTokens != 730 {
		t.Errorf("总输入 Token 期望 730，实际 %d", got.InputTokens)
	}
	// 普通输入 = 730 - 500 - 200 = 30。
	if billable := got.billableInput(); billable != 30 {
		t.Errorf("普通输入 Token 期望 30，实际 %d", billable)
	}
}

// TestExtractUsageAnthropicCacheCreationBreakdown 验证 Anthropic 分档缓存明细的解析。
func TestExtractUsageAnthropicCacheCreationBreakdown(t *testing.T) {
	raw := []byte(`{"usage":{"input_tokens":10,"output_tokens":5,` +
		`"cache_creation":{"ephemeral_5m_input_tokens":100,` +
		`"ephemeral_1h_input_tokens":20}}}`)

	got := extractUsage(raw)
	if !got.Found {
		t.Fatal("期望解析到 usage，实际未找到")
	}
	if got.CacheWriteTokens != 120 {
		t.Errorf("缓存写 Token 期望 120，实际 %d", got.CacheWriteTokens)
	}
	// 总输入 = 10 + 0（无缓存读）+ 120 = 130。
	if got.InputTokens != 130 {
		t.Errorf("总输入 Token 期望 130，实际 %d", got.InputTokens)
	}
}

// TestExtractUsageOpenAICacheReadNotDoubleCounted 验证 OpenAI 格式下
// 缓存不会被重复计入总输入。
//
// 说明：
//
//	OpenAI 的 prompt_tokens 已含缓存命中部分，
//	若再补一次缓存量，总输入就会翻倍。
func TestExtractUsageOpenAICacheReadNotDoubleCounted(t *testing.T) {
	raw := []byte(`{"usage":{"prompt_tokens":1000,"completion_tokens":20,` +
		`"prompt_tokens_details":{"cached_tokens":900}}}`)

	got := extractUsage(raw)
	if !got.Found {
		t.Fatal("期望解析到 usage，实际未找到")
	}
	if got.InputTokens != 1000 {
		t.Errorf("总输入 Token 期望 1000（不应叠加缓存），实际 %d", got.InputTokens)
	}
	if got.CacheWriteTokens != 0 {
		t.Errorf("OpenAI 格式不应有缓存写，实际 %d", got.CacheWriteTokens)
	}
	if billable := got.billableInput(); billable != 100 {
		t.Errorf("普通输入 Token 期望 100，实际 %d", billable)
	}
}

// TestExtractUsageAltFieldNames 验证供应商使用 input_tokens/output_tokens 命名时的兼容。
func TestExtractUsageAltFieldNames(t *testing.T) {
	raw := []byte(`{"usage":{"input_tokens":11,"output_tokens":22,"total_tokens":33}}`)

	got := extractUsage(raw)
	if !got.Found {
		t.Fatal("期望解析到 usage，实际未找到")
	}
	if got.InputTokens != 11 {
		t.Errorf("输入 Token 期望 11，实际 %d", got.InputTokens)
	}
	if got.OutputTokens != 22 {
		t.Errorf("输出 Token 期望 22，实际 %d", got.OutputTokens)
	}
}

// TestExtractUsageAbsent 验证响应中没有 usage 时返回未找到。
func TestExtractUsageAbsent(t *testing.T) {
	raw := []byte(`{"error":{"message":"upstream failed","type":"server_error"}}`)

	got := extractUsage(raw)
	if got.Found {
		t.Fatal("期望未找到 usage，实际却解析成功")
	}
}

// TestExtractUsageTruncated 验证 usage 对象被截断时不误判。
//
// 说明：
//
//	响应被切断时右括号不配对，必须返回未找到而不是部分数据。
func TestExtractUsageTruncated(t *testing.T) {
	raw := []byte(`{"usage":{"prompt_tokens":10,"completion_tokens":20`)

	got := extractUsage(raw)
	if got.Found {
		t.Fatal("期望未找到 usage（对象被截断），实际却解析成功")
	}
}

// TestExtractModelName 验证模型名解析。
func TestExtractModelName(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"正常模型名", `{"model":"eatc-main","messages":[]}`, "eatc-main"},
		{"带空格的模型名", `{"model":" eatc-backup "}`, "eatc-backup"},
		{"缺少模型字段", `{"messages":[]}`, ""},
		{"非法 JSON", `{invalid`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractModelName([]byte(tc.raw)); got != tc.want {
				t.Errorf("模型名期望 %q，实际 %q", tc.want, got)
			}
		})
	}
}
