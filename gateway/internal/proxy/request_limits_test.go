package proxy

// 本文件验证「入口请求体硬上限」真正生效。
//
// 覆盖的核心不变量：
//   - Content-Length 已知且超限时，网关在入口就拒绝，
//     请求体不会被读完、不会转发给上游；
//   - Content-Length 未知（chunked）且超限时，同样拒绝；
//   - 未超限时，请求正常通过且请求体内容完整
//     （不能因为加了上限就把正常请求的体读坏了）；
//   - 超限拒绝返回 413 而不是 400/502
//     （状态码语义必须精确，调用方才知道该缩小请求）。
//
// 为什么这个测试重要：
//
//	「有上限」和「上限真的拦得住」是两件事。
//	如果判定逻辑写错（比如只比较 Content-Length 而漏掉 chunked），
//	超限请求照样会进内存、照样会被转发——
//	配置看起来很安全，实际是纸糊的。

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/obsv"
)

// limitTestUpstream 是记录请求体到达情况的伪上游。
type limitTestUpstream struct {
	// server 是伪上游实例。
	server *httptest.Server
	// calls 记录上游被调用的次数。
	calls int
	// lastBody 是最近一次收到的请求体。
	lastBody string
}

// newLimitTestUpstream 构造一个记录请求体的伪上游。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//
// 返回说明：
//   - [*limitTestUpstream] 伪上游实例（调用方需调用 Close 关闭）
func newLimitTestUpstream(t *testing.T) *limitTestUpstream {
	t.Helper()
	up := &limitTestUpstream{}
	up.server = httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			up.calls++
			up.lastBody = string(raw)

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
		}))
	t.Cleanup(up.server.Close)
	return up
}

// newLimitHandler 构造一个带请求体上限的处理器。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - up: [*limitTestUpstream] 伪上游
//   - limit: [int64] 请求体上限（字节）；<= 0 表示不限制
//
// 返回说明：
//   - [*Handler] 处理器实例
func newLimitHandler(
	t *testing.T, up *limitTestUpstream, limit int64,
) *Handler {
	t.Helper()
	cfg := &config.Config{
		Upstreams: []config.UpstreamConfig{
			{Name: "up1", Target: up.server.URL},
		},
		Routes: []config.RouteConfig{
			{PathPrefix: "/v1/", Upstream: "up1"},
		},
		RequestLimits: config.RequestLimitsConfig{
			MaxBodyBytes: limit,
		},
	}
	return NewHandler(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)),
		obsv.New(), nil, nil, nil, nil, nil)
}

// assertTooLarge 断言响应是「请求体过大」的 413 拒绝。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - rec: [*httptest.ResponseRecorder] 响应记录器
//
// 使用示例：
//
//	assertTooLarge(t, rec)
func assertTooLarge(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("期望 413，请求体超限判定未生效；实际状态码=%d，响应体=%s",
			rec.Code, rec.Body.String())
	}
	// 错误体必须是 OpenAI 形状，否则 OpenAI SDK 读不到 message。
	var payload struct {
		Error struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("错误体不是合法 JSON：%v，原始内容=%s", err, rec.Body.String())
	}
	if payload.Error.Code != "request_body_too_large" {
		t.Fatalf("期望错误码 request_body_too_large，实际=%q", payload.Error.Code)
	}
}

// TestBodyLimitRejectsOversizedContentLength 验证 Content-Length 超限时入口拒绝。
//
// 使用示例：
//
//	go test -run TestBodyLimitRejectsOversizedContentLength ./internal/proxy/
func TestBodyLimitRejectsOversizedContentLength(t *testing.T) {
	up := newLimitTestUpstream(t)
	h := newLimitHandler(t, up, 1024)

	// 构造一个声明 4096 字节（超过 1024 上限）的请求。
	body := strings.Repeat("x", 4096)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(body))
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	assertTooLarge(t, rec)
	if up.calls != 0 {
		t.Fatalf("超限请求不应转发给上游；实际上游被调用 %d 次", up.calls)
	}
}

// TestBodyLimitRejectsChunkedOversizedBody 验证 chunked 编码超限时入口拒绝。
//
// 说明：
//
//	chunked 请求没有 Content-Length，只能靠实际读取判定。
//	这是「只比较 Content-Length」那种实现最典型的漏网场景。
//
// 使用示例：
//
//	go test -run TestBodyLimitRejectsChunkedOversizedBody ./internal/proxy/
func TestBodyLimitRejectsChunkedOversizedBody(t *testing.T) {
	up := newLimitTestUpstream(t)
	h := newLimitHandler(t, up, 1024)

	// chunked 请求：ContentLength 设为 -1（未知）。
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(strings.Repeat("x", 4096)))
	req.ContentLength = -1
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	assertTooLarge(t, rec)
	if up.calls != 0 {
		t.Fatalf("超限请求不应转发给上游；实际上游被调用 %d 次", up.calls)
	}
}

// TestBodyLimitAllowsNormalRequest 验证未超限请求正常通过且请求体完整。
//
// 说明：
//
//	加了上限不能把正常请求的体读坏——
//	这是最容易被忽略的副作用：
//	判定逻辑若把 body 读空却没还原，上游会收到空请求体。
//
// 使用示例：
//
//	go test -run TestBodyLimitAllowsNormalRequest ./internal/proxy/
func TestBodyLimitAllowsNormalRequest(t *testing.T) {
	up := newLimitTestUpstream(t)
	h := newLimitHandler(t, up, 1024*1024)

	payload := `{"model":"m1","messages":[{"role":"user","content":"hello"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(payload))
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("正常请求应返回 200，实际=%d，响应体=%s", rec.Code, rec.Body.String())
	}
	if up.calls != 1 {
		t.Fatalf("正常请求应转发给上游一次，实际=%d 次", up.calls)
	}
	// 请求体必须完整送达上游。
	if !strings.Contains(up.lastBody, "hello") {
		t.Fatalf("上游收到的请求体不完整：%q", up.lastBody)
	}
}

// TestBodyLimitAllowsChunkedNormalRequest 验证 chunked 未超限请求正常通过。
//
// 说明：
//
//	chunked 路径会实际读完请求体并换成内存副本，
//	这里验证它不会把请求体读丢。
//
// 使用示例：
//
//	go test -run TestBodyLimitAllowsChunkedNormalRequest ./internal/proxy/
func TestBodyLimitAllowsChunkedNormalRequest(t *testing.T) {
	up := newLimitTestUpstream(t)
	h := newLimitHandler(t, up, 1024*1024)

	payload := `{"model":"m1","messages":[{"role":"user","content":"chunked-hello"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(payload))
	req.ContentLength = -1
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("chunked 正常请求应返回 200，实际=%d，响应体=%s",
			rec.Code, rec.Body.String())
	}
	if !strings.Contains(up.lastBody, "chunked-hello") {
		t.Fatalf("chunked 请求体不完整：%q", up.lastBody)
	}
}

// TestBodyLimitDisabledSkipsCheck 验证上限为 0 时不做任何限制。
//
// 说明：
//
//	0 表示不限制——这是显式关闭该能力的开关，
//	行为必须与「引入本能力之前」完全一致。
//
// 使用示例：
//
//	go test -run TestBodyLimitDisabledSkipsCheck ./internal/proxy/
func TestBodyLimitDisabledSkipsCheck(t *testing.T) {
	up := newLimitTestUpstream(t)
	h := newLimitHandler(t, up, 0)

	body := strings.Repeat("x", 4096)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(body))
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("未配置上限时不应拒绝请求，实际=%d，响应体=%s",
			rec.Code, rec.Body.String())
	}
	if up.calls != 1 {
		t.Fatalf("未配置上限时请求应正常转发，实际=%d 次", up.calls)
	}
}

// TestIsBodyTooLargeErrDetectsWrappedError 验证超限错误能沿错误链被识别。
//
// 说明：
//
//	MaxBytesReader 的错误可能被传输层包装，
//	若只做类型断言（而不是 errors.As）就会漏判。
//
// 使用示例：
//
//	go test -run TestIsBodyTooLargeErrDetectsWrappedError ./internal/proxy/
func TestIsBodyTooLargeErrDetectsWrappedError(t *testing.T) {
	if isBodyTooLargeErr(nil) {
		t.Fatal("nil 错误不应被判定为超限")
	}
	if isBodyTooLargeErr(io.ErrUnexpectedEOF) {
		t.Fatal("普通 I/O 错误不应被判定为超限")
	}
	// 包装过的超限错误必须仍能识别。
	wrapped := &wrappedError{inner: &http.MaxBytesError{Limit: 100}}
	if !isBodyTooLargeErr(wrapped) {
		t.Fatal("包装过的 MaxBytesError 应被识别为超限")
	}
}

// wrappedError 是用于测试错误链包装的替身。
type wrappedError struct {
	// inner 是被包装的底层错误。
	inner error
}

// Error 返回底层错误的信息。
func (e *wrappedError) Error() string { return "wrapped: " + e.inner.Error() }

// Unwrap 返回底层错误，供 errors.As 沿链查找。
func (e *wrappedError) Unwrap() error { return e.inner }
