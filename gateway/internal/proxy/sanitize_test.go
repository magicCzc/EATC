package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// makeResponse 构造一个带响应体的上游响应，用于测试错误体清洗。
//
// 参数说明：
// - status: [int] HTTP 状态码
// - body: [string] 响应体
// - contentType: [string] Content-Type 头
//
// 返回说明：
// - [*http.Response] 响应对象
func makeResponse(status int, body, contentType string) *http.Response {
	header := http.Header{}
	if contentType != "" {
		header.Set("Content-Type", contentType)
	}
	return &http.Response{
		StatusCode:    status,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader([]byte(body))),
		ContentLength: int64(len(body)),
	}
}

// readBody 读取并关闭响应体。
//
// 参数说明：
// - resp: [*http.Response] 响应对象
//
// 返回说明：
// - [string] 响应体文本
func readBody(resp *http.Response) string {
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return string(raw)
}

// TestSanitizeErrorBodyRemovesInternals 验证内部实现细节被替换掉。
//
// 使用示例：
// >>> resp := makeResponse(408, `{"error":{"message":"litellm.Timeout: timeout value=5.0 ..."}}`, "application/json")
// >>> sanitizeErrorBody(resp)
// >>> !strings.Contains(readBody(resp), "timeout value=5.0")
func TestSanitizeErrorBodyRemovesInternals(t *testing.T) {
	body := `{"error":{"message":"litellm.Timeout: APITimeoutError - Request timed out. ` +
		`timeout value=5.0, time taken=5.01 seconds\n\nDeployment Info: request_timeout: None\n` +
		`LiteLLM: model group 'eatc-timeout' failed with the error above","type":"timeout"}}`

	resp := makeResponse(http.StatusRequestTimeout, body, "application/json")
	sanitizeErrorBody(resp)

	got := readBody(resp)
	if strings.Contains(got, "timeout value=5.0") {
		t.Errorf("内部超时配置值未清除: %s", got)
	}
	if strings.Contains(got, "Deployment Info") {
		t.Errorf("内部部署信息未清除: %s", got)
	}
	if strings.Contains(got, "eatc-timeout") {
		t.Errorf("内部模型组名未清除: %s", got)
	}
	if strings.Contains(got, "litellm.Timeout") {
		t.Errorf("内部异常类型未清除: %s", got)
	}
}

// TestSanitizeErrorBodyKeepsOpenAIShape 验证清洗后仍是 OpenAI 兼容形状。
func TestSanitizeErrorBodyKeepsOpenAIShape(t *testing.T) {
	body := `{"error":{"message":"litellm.Timeout: internal details","type":"timeout"}}`

	resp := makeResponse(http.StatusRequestTimeout, body, "application/json")
	sanitizeErrorBody(resp)

	got := readBody(resp)
	var payload map[string]any
	if err := json.Unmarshal([]byte(got), &payload); err != nil {
		t.Fatalf("清洗后不是合法 JSON: %v", err)
	}
	errObj, ok := payload["error"].(map[string]any)
	if !ok {
		t.Fatalf("清洗后缺少 error 对象: %s", got)
	}
	if errObj["type"] != "timeout" {
		t.Errorf("error.type 应保留，实际 %v", errObj["type"])
	}
	msg, _ := errObj["message"].(string)
	if msg != "上游模型服务超时" {
		t.Errorf("error.message 期望简洁描述，实际 %q", msg)
	}
}

// TestSanitizeErrorBodyKeepsUpstreamCode 验证上游自带的 error.code 被保留。
func TestSanitizeErrorBodyKeepsUpstreamCode(t *testing.T) {
	body := `{"error":{"message":"internal detail","code":"invalid_api_key"}}`

	resp := makeResponse(http.StatusUnauthorized, body, "application/json")
	sanitizeErrorBody(resp)

	got := readBody(resp)
	var payload map[string]any
	if err := json.Unmarshal([]byte(got), &payload); err != nil {
		t.Fatalf("清洗后不是合法 JSON: %v", err)
	}
	errObj, ok := payload["error"].(map[string]any)
	if !ok {
		t.Fatalf("清洗后缺少 error 对象: %s", got)
	}
	if errObj["code"] != "invalid_api_key" {
		t.Errorf("上游 error.code 应保留，实际 %v", errObj["code"])
	}
}

// TestSanitizeErrorBodyAddsCodeWhenAbsent 验证缺少 error.code 时补上状态码。
func TestSanitizeErrorBodyAddsCodeWhenAbsent(t *testing.T) {
	body := `{"error":{"message":"internal detail"}}`

	resp := makeResponse(http.StatusTooManyRequests, body, "application/json")
	sanitizeErrorBody(resp)

	got := readBody(resp)
	var payload map[string]any
	if err := json.Unmarshal([]byte(got), &payload); err != nil {
		t.Fatalf("清洗后不是合法 JSON: %v", err)
	}
	errObj, ok := payload["error"].(map[string]any)
	if !ok {
		t.Fatalf("清洗后缺少 error 对象: %s", got)
	}
	code, ok := errObj["code"].(float64)
	if !ok {
		t.Fatalf("error.code 应为数字，实际 %v", errObj["code"])
	}
	if int(code) != http.StatusTooManyRequests {
		t.Errorf("期望补上状态码 %d，实际 %v", http.StatusTooManyRequests, errObj["code"])
	}
}

// TestSanitizeErrorBodySkipsSuccess 验证成功响应不被改动。
func TestSanitizeErrorBodySkipsSuccess(t *testing.T) {
	original := `{"choices":[{"message":{"content":"hello"}}]}`

	resp := makeResponse(http.StatusOK, original, "application/json")
	sanitizeErrorBody(resp)

	if got := readBody(resp); got != original {
		t.Errorf("成功响应不应被修改，实际 %s", got)
	}
}

// TestSanitizeErrorBodySkipsNonJSON 验证非 JSON 错误体不被改动。
func TestSanitizeErrorBodySkipsNonJSON(t *testing.T) {
	original := `<html><body>502 Bad Gateway</body></html>`

	resp := makeResponse(http.StatusBadGateway, original, "text/html")
	sanitizeErrorBody(resp)

	if got := readBody(resp); got != original {
		t.Errorf("非 JSON 错误体不应被修改，实际 %s", got)
	}
}

// TestSanitizeErrorBodyKeepsNonStandardError 验证非标准错误结构原样透传。
func TestSanitizeErrorBodyKeepsNonStandardError(t *testing.T) {
	original := `{"detail":"some other shape"}`

	resp := makeResponse(http.StatusInternalServerError, original, "application/json")
	sanitizeErrorBody(resp)

	if got := readBody(resp); got != original {
		t.Errorf("非标准错误结构应原样透传，实际 %s", got)
	}
}

// TestConciseErrorMessage 验证状态码到描述的映射。
func TestConciseErrorMessage(t *testing.T) {
	cases := []struct {
		status int
		want   string
	}{
		{http.StatusBadRequest, "请求参数有误"},
		{http.StatusUnauthorized, "鉴权失败"},
		{http.StatusTooManyRequests, "触发限流，请降低请求速率后重试"},
		{http.StatusRequestTimeout, "上游模型服务超时"},
		{http.StatusServiceUnavailable, "上游模型服务暂不可用"},
		{http.StatusInternalServerError, "上游模型服务异常"},
	}
	for _, tc := range cases {
		if got := conciseErrorMessage(tc.status); got != tc.want {
			t.Errorf("状态码 %d 期望 %q，实际 %q", tc.status, tc.want, got)
		}
	}
}
