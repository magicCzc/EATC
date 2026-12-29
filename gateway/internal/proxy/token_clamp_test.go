package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// makeJSONRequest 构造一个带 JSON 请求体的请求，用于测试输出 Token 裁剪。
//
// 参数说明：
//   - body: [string] 请求体 JSON 文本
//
// 返回说明：
//   - [*http.Request] 请求对象
func makeJSONRequest(body string) *http.Request {
	r, _ := http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	r.Header.Set("Content-Type", "application/json")
	r.ContentLength = int64(len(body))
	return r
}

// readRequestBody 读取并关闭请求体。
//
// 参数说明：
//   - r: [*http.Request] 请求对象
//
// 返回说明：
//   - [string] 请求体文本
func readRequestBody(r *http.Request) string {
	raw, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	return string(raw)
}

// TestClampMaxTokensTrimsDeclaredValue 验证超限的 max_tokens 被裁剪到上限。
//
// 使用示例：
// >>> r := makeJSONRequest(`{"model":"gpt-4","max_tokens":8000}`)
// >>> declared, clamped := clampMaxTokensInBody(r, 4096, nil)
// >>> clamped == true
// >>> strings.Contains(readRequestBody(r), `"max_tokens":4096`)
func TestClampMaxTokensTrimsDeclaredValue(t *testing.T) {
	r := makeJSONRequest(`{"model":"gpt-4","max_tokens":8000}`)

	declared, clamped := clampMaxTokensInBody(r, 4096, nil)
	if !clamped {
		t.Fatalf("期望发生裁剪，实际未裁剪")
	}
	if declared != 4096 {
		t.Errorf("裁剪后声明值期望 4096，实际 %d", declared)
	}

	body := readRequestBody(r)
	if !strings.Contains(body, `"max_tokens":4096`) {
		t.Errorf("请求体应含裁剪后的 max_tokens，实际 %s", body)
	}
	// 其他字段不能被裁剪动作破坏。
	if !strings.Contains(body, `"model":"gpt-4"`) {
		t.Errorf("裁剪不应影响 model 字段，实际 %s", body)
	}
}

// TestClampMaxTokensKeepsWithinLimit 验证未超限时不改写请求体。
func TestClampMaxTokensKeepsWithinLimit(t *testing.T) {
	original := `{"model":"gpt-4","max_tokens":1024}`
	r := makeJSONRequest(original)

	_, clamped := clampMaxTokensInBody(r, 4096, nil)
	if clamped {
		t.Errorf("未超限不应裁剪")
	}
	if got := readRequestBody(r); got != original {
		t.Errorf("请求体应保持原样，实际 %s", got)
	}
}

// TestClampMaxTokensHandlesCompletionTokens 验证 max_completion_tokens 同样被裁剪。
func TestClampMaxTokensHandlesCompletionTokens(t *testing.T) {
	r := makeJSONRequest(`{"model":"o3","max_completion_tokens":9000}`)

	declared, clamped := clampMaxTokensInBody(r, 2000, nil)
	if !clamped {
		t.Fatalf("期望发生裁剪，实际未裁剪")
	}
	if declared != 2000 {
		t.Errorf("裁剪后声明值期望 2000，实际 %d", declared)
	}
	if body := readRequestBody(r); !strings.Contains(body, `"max_completion_tokens":2000`) {
		t.Errorf("请求体应含裁剪后的 max_completion_tokens，实际 %s", body)
	}
}

// TestClampMaxTokensSkipsUndeclared 验证未声明输出上限时不注入参数。
//
// 说明：
//
//	网关没有模型能力参数表，盲注 max_tokens 会让部分上游直接返回 400。
//	「限得更严」不能变成「服务不可用」。
func TestClampMaxTokensSkipsUndeclared(t *testing.T) {
	original := `{"model":"gpt-4","messages":[{"role":"user","content":"hi"}]}`
	r := makeJSONRequest(original)

	declared, clamped := clampMaxTokensInBody(r, 4096, nil)
	if clamped {
		t.Errorf("能力未知且未声明输出上限时不应改写请求体")
	}
	if declared != 0 {
		t.Errorf("未声明时声明值期望 0，实际 %d", declared)
	}
	if got := readRequestBody(r); got != original {
		t.Errorf("请求体应保持原样，实际 %s", got)
	}
}

// TestClampMaxTokensInjectsWhenCapabilityKnown 验证能力已知时注入输出上限。
//
// 说明：
//
//	这是「能力参数表」带来的新能力：
//	此前网关没有模型能力信息，只能在调用方已声明时裁剪，
//	调用方不声明就完全不受限——
//	控制面上配的「单请求最大输出 Token」形同虚设。
//
//	有了能力参数后，网关知道该用哪个参数名，可以主动注入。
func TestClampMaxTokensInjectsWhenCapabilityKnown(t *testing.T) {
	caps := map[string]any{capKeyOutputTokenParam: "max_tokens"}
	r := makeJSONRequest(`{"model":"gpt-4","messages":[{"role":"user","content":"hi"}]}`)

	declared, clamped := clampMaxTokensInBody(r, 4096, caps)
	if !clamped {
		t.Fatalf("能力已知时未声明应注入输出上限")
	}
	if declared != 4096 {
		t.Errorf("注入后声明值期望 4096，实际 %d", declared)
	}
	body := readRequestBody(r)
	if !strings.Contains(body, `"max_tokens":4096`) {
		t.Errorf("请求体应含注入的 max_tokens，实际 %s", body)
	}
}

// TestClampMaxTokensInjectsCompletionParam 验证按能力参数注入
// max_completion_tokens。
//
// 说明：
//
//	推理模型（o1/o3 系列）只认 max_completion_tokens，
//	往这类模型注入 max_tokens 会直接 400。
func TestClampMaxTokensInjectsCompletionParam(t *testing.T) {
	caps := map[string]any{capKeyOutputTokenParam: "max_completion_tokens"}
	r := makeJSONRequest(`{"model":"o3","messages":[{"role":"user","content":"hi"}]}`)

	declared, clamped := clampMaxTokensInBody(r, 2000, caps)
	if !clamped {
		t.Fatalf("能力已知时未声明应注入输出上限")
	}
	if declared != 2000 {
		t.Errorf("注入后声明值期望 2000，实际 %d", declared)
	}
	body := readRequestBody(r)
	if !strings.Contains(body, `"max_completion_tokens":2000`) {
		t.Errorf("请求体应含注入的 max_completion_tokens，实际 %s", body)
	}
	if strings.Contains(body, `"max_tokens"`) {
		t.Errorf("不应注入 max_tokens，实际 %s", body)
	}
}

// TestClampMaxTokensCappedByModelCapability 验证生效上限受模型自身能力约束。
//
// 说明：
//
//	策略允许 10 万输出，但模型只支持 4096——
//	注入 10 万会让上游直接返回 400，
//	「限得更严」的策略反而把服务搞挂了。
func TestClampMaxTokensCappedByModelCapability(t *testing.T) {
	caps := map[string]any{
		capKeyOutputTokenParam: "max_tokens",
		capKeyMaxOutputTokens:  float64(4096),
	}
	r := makeJSONRequest(`{"model":"gpt-4","messages":[{"role":"user","content":"hi"}]}`)

	declared, clamped := clampMaxTokensInBody(r, 100000, caps)
	if !clamped {
		t.Fatalf("期望注入输出上限")
	}
	if declared != 4096 {
		t.Errorf("生效上限期望取模型上限 4096，实际 %d", declared)
	}
	body := readRequestBody(r)
	if !strings.Contains(body, `"max_tokens":4096`) {
		t.Errorf("请求体应按模型能力上限注入，实际 %s", body)
	}
}

// TestClampMaxTokensModelCapNotAppliedWhenLarger 验证模型上限更大时仍用策略上限。
func TestClampMaxTokensModelCapNotAppliedWhenLarger(t *testing.T) {
	caps := map[string]any{
		capKeyOutputTokenParam: "max_tokens",
		capKeyMaxOutputTokens:  float64(128000),
	}
	r := makeJSONRequest(`{"model":"gpt-4","messages":[{"role":"user","content":"hi"}]}`)

	declared, clamped := clampMaxTokensInBody(r, 4096, caps)
	if !clamped {
		t.Fatalf("期望注入输出上限")
	}
	if declared != 4096 {
		t.Errorf("生效上限期望取策略上限 4096，实际 %d", declared)
	}
}

// TestClampMaxTokensRejectsIllegalParam 验证非法参数名不被注入。
//
// 说明：
//
//	能力参数是控制面下发的数据，不能假设它一定合法。
//	参数名不在白名单内时必须放弃注入，
//	否则会往请求体塞进上游根本不认识的字段。
func TestClampMaxTokensRejectsIllegalParam(t *testing.T) {
	caps := map[string]any{capKeyOutputTokenParam: "evil_param"}
	original := `{"model":"gpt-4","messages":[{"role":"user","content":"hi"}]}`
	r := makeJSONRequest(original)

	if _, clamped := clampMaxTokensInBody(r, 4096, caps); clamped {
		t.Errorf("非法参数名不应注入")
	}
	if got := readRequestBody(r); got != original {
		t.Errorf("请求体应保持原样，实际 %s", got)
	}
}

// TestClampMaxTokensSkipsNonJSON 验证非 JSON 请求体不被改动。
func TestClampMaxTokensSkipsNonJSON(t *testing.T) {
	r, _ := http.NewRequest(http.MethodPost, "/v1/chat/completions",
		bytes.NewReader([]byte("plain text body")))
	r.Header.Set("Content-Type", "text/plain")

	if _, clamped := clampMaxTokensInBody(r, 4096, nil); clamped {
		t.Errorf("非 JSON 请求体不应裁剪")
	}
}

// TestClampMaxTokensKeepsBodyReadable 验证裁剪后请求体仍可完整读取。
//
// 说明：
//
//	裁剪函数会重建请求体；若没有正确还原，
//	后续 ReverseProxy 转发时读到的是空体，上游返回 400。
func TestClampMaxTokensKeepsBodyReadable(t *testing.T) {
	r := makeJSONRequest(`{"model":"gpt-4","max_tokens":8000,"stream":true}`)

	if _, clamped := clampMaxTokensInBody(r, 4096, nil); !clamped {
		t.Fatalf("期望发生裁剪，实际未裁剪")
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(readRequestBody(r)), &payload); err != nil {
		t.Fatalf("裁剪后请求体不是合法 JSON: %v", err)
	}
	if payload["stream"] != true {
		t.Errorf("裁剪不应丢失 stream 字段，实际 %v", payload["stream"])
	}
}

// TestStripRoutePrefix 验证路径前缀剥离的各种边界。
func TestStripRoutePrefix(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		prefix string
		want   string
	}{
		{"正常剥离", "/v1/chat/completions", "/v1/", "/chat/completions"},
		{"前缀与路径相同", "/v1/", "/v1/", "/"},
		{"无前导斜杠补齐", "/v1/chat", "/v1", "/chat"},
		{"前缀不匹配原样返回", "/api/health", "/v1/", "/api/health"},
		{"空前缀原样返回", "/v1/chat", "", "/v1/chat"},
		{"根路径不匹配", "/", "/v1/", "/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripRoutePrefix(tc.path, tc.prefix); got != tc.want {
				t.Errorf("stripRoutePrefix(%q, %q) 期望 %q，实际 %q",
					tc.path, tc.prefix, tc.want, got)
			}
		})
	}
}
