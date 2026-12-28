package proxy

// 本文件验证 TTFT（首 token 延迟）的口径限定。
//
// 说明：
//
//	TTFT 只对流式响应有意义。
//	非流式响应是一次性返回的，首字节延迟 ≈ 完整响应延迟，
//	把它记进 TTFT 直方图会让指标完全失真——
//	看板上「首 token 很快」实际上只是「响应本来就小」。
//
//	另一个被修正的缺陷是「缓存把 temperature 缺省当确定性」：
//	OpenAI 兼容接口的 temperature 缺省值是 1.0 而非 0，
//	不传 temperature 就是随机输出，缓存住等于伪造模型调用。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/magicCzc/EATC/gateway/internal/respcache"
)

// TestExtractStreamFlag 验证流式标志的解析。
//
// 判定矩阵：
//   - 未声明 stream → 非流式（OpenAI 兼容接口缺省即非流式）
//   - stream=false  → 非流式
//   - stream=true   → 流式
//   - 非法 JSON     → 非流式（宁可少记，不可记错）
func TestExtractStreamFlag(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{"未声明stream", `{"model":"gpt-4"}`, false},
		{"显式stream_false", `{"model":"gpt-4","stream":false}`, false},
		{"显式stream_true", `{"model":"gpt-4","stream":true}`, true},
		{"非法JSON", `{not-json`, false},
		{"空请求体", ``, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractStreamFlag([]byte(tt.body)); got != tt.want {
				t.Errorf("extractStreamFlag(%s) = %v, want %v", tt.body, got, tt.want)
			}
		})
	}
}

// TestCaptureRequestMetaDetectsStream 验证请求元信息采集能识别流式请求。
func TestCaptureRequestMetaDetectsStream(t *testing.T) {
	scope := &requestScope{}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4","stream":true}`))
	r.Header.Set("Content-Type", "application/json")
	r = r.WithContext(context.WithValue(r.Context(), ctxKeyScope, scope))

	captureRequestMeta(r)

	if !scope.isStream {
		t.Errorf("流式请求应被识别为流式")
	}
	if scope.model != "gpt-4" {
		t.Errorf("模型名应为 gpt-4，实际 %s", scope.model)
	}
}

// TestCaptureRequestMetaNonStream 验证非流式请求不被标记为流式。
func TestCaptureRequestMetaNonStream(t *testing.T) {
	scope := &requestScope{}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4"}`))
	r.Header.Set("Content-Type", "application/json")
	r = r.WithContext(context.WithValue(r.Context(), ctxKeyScope, scope))

	captureRequestMeta(r)

	if scope.isStream {
		t.Errorf("未声明 stream 的请求不应被标记为流式")
	}
}

// TestCaptureRequestMetaReadsStreamAfterBodyConsumed 验证请求体被读取后仍能识别流式。
//
// 说明：
//
//	captureRequestMeta 会读取并还原请求体。
//	判定流式标志必须在同一次读取里完成——
//	否则请求体已被消费，再读一次就拿不到 stream 字段了。
func TestCaptureRequestMetaReadsStreamAfterBodyConsumed(t *testing.T) {
	scope := &requestScope{}
	original := `{"model":"gpt-4","stream":true,"messages":[]}`
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(original))
	r.Header.Set("Content-Type", "application/json")
	r = r.WithContext(context.WithValue(r.Context(), ctxKeyScope, scope))

	captureRequestMeta(r)

	if !scope.isStream {
		t.Errorf("流式请求应被识别为流式")
	}
	// 请求体必须被还原，否则后续转发会拿到空体。
	restored := make([]byte, len(original))
	n, _ := r.Body.Read(restored)
	if n != len(original) {
		t.Errorf("请求体应被完整还原，实际读出 %d 字节", n)
	}
}

// TestCacheableRequestTemperatureSemantics 验证缓存的 temperature 口径。
//
// 说明：
//
//	这是「缓存把 temperature 缺省当确定性」的回归防护。
//	缺省按 1.0 处理（OpenAI 兼容接口的真实缺省值），
//	只有显式声明 0 才是确定性的、可缓存的。
func TestCacheableRequestTemperatureSemantics(t *testing.T) {
	// 缺省 temperature：不可缓存。
	if respcache.CacheableRequest(http.MethodPost, "/v1/chat/completions",
		[]byte(`{"model":"gpt-4","messages":[]}`)) {
		t.Errorf("缺省 temperature 不应可缓存")
	}
	// 显式 0：可缓存。
	if !respcache.CacheableRequest(http.MethodPost, "/v1/chat/completions",
		[]byte(`{"model":"gpt-4","messages":[],"temperature":0}`)) {
		t.Errorf("显式 temperature=0 应可缓存")
	}
	// 显式 0.7：不可缓存。
	if respcache.CacheableRequest(http.MethodPost, "/v1/chat/completions",
		[]byte(`{"model":"gpt-4","messages":[],"temperature":0.7}`)) {
		t.Errorf("temperature=0.7 不应可缓存")
	}
}
