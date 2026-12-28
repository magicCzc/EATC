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
// >>> declared, clamped := clampMaxTokensInBody(r, 4096)
// >>> clamped == true
// >>> strings.Contains(readRequestBody(r), `"max_tokens":4096`)
func TestClampMaxTokensTrimsDeclaredValue(t *testing.T) {
	r := makeJSONRequest(`{"model":"gpt-4","max_tokens":8000}`)

	declared, clamped := clampMaxTokensInBody(r, 4096)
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

	_, clamped := clampMaxTokensInBody(r, 4096)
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

	declared, clamped := clampMaxTokensInBody(r, 2000)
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

	declared, clamped := clampMaxTokensInBody(r, 4096)
	if clamped {
		t.Errorf("未声明输出上限时不应裁剪")
	}
	if declared != 0 {
		t.Errorf("未声明时声明值期望 0，实际 %d", declared)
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

	if _, clamped := clampMaxTokensInBody(r, 4096); clamped {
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

	if _, clamped := clampMaxTokensInBody(r, 4096); !clamped {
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
