package proxy

// 本文件验证数据面错误响应的形状统一。
//
// 【问题背景】
//
//	上游连接失败时走 ReverseProxy 的 ErrorHandler，
//	此前它输出的是 EATC 统一结构 {code,message,data}，
//	而上游返回 4xx/5xx 时走 ModifyResponse 输出 OpenAI 形状。
//	同一个网关吐出两种错误格式，
//	OpenAI SDK 读 error.message 拿到空值，业务方只看到 "unknown error"，
//	排障信息全丢——而且只有「连不上」这一类故障会这样，
//	最难复现的那一类。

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

// newErrorShapeHandler 构造一个只含一个不可达上游的 Handler。
//
// 参数说明：
//   - t: 测试上下文
//
// 返回说明：
//   - *Handler: Handler 实例
//
// 说明：
//
//	上游地址指向一个必定连接失败的端口，
//	用来触发 ReverseProxy 的 ErrorHandler 分支。
func newErrorShapeHandler(t *testing.T) *Handler {
	t.Helper()

	cfg := &config.Config{
		Upstreams: []config.UpstreamConfig{
			{
				Name:   "unreachable",
				Target: "http://127.0.0.1:1",
			},
		},
		Routes: []config.RouteConfig{
			{
				PathPrefix:   "/v1/",
				Upstream:     "unreachable",
				AuthRequired: false,
			},
		},
	}
	cfg.Quota.Enabled = false

	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	metrics := obsv.New()

	return NewHandler(cfg, log, metrics, nil, nil, nil, nil, nil)
}

// TestUpstreamErrorUsesOpenAIShape 验证上游不可达时返回 OpenAI 形状的错误。
func TestUpstreamErrorUsesOpenAIShape(t *testing.T) {
	h := newErrorShapeHandler(t)

	body := strings.NewReader(`{"model":"gpt-4","messages":[{"role":"user","content":"hi"}]}`)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	r.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("期望状态码 502，实际 %d", w.Code)
	}

	raw := w.Body.String()

	// OpenAI SDK 读的是 error.message / error.type / error.code。
	var payload struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("错误响应不是合法 JSON: %v，原始内容=%s", err, raw)
	}
	if payload.Error.Message == "" {
		t.Errorf("error.message 不应为空（SDK 读不到就是空错误信息），原始内容=%s", raw)
	}
	if payload.Error.Type == "" {
		t.Errorf("error.type 不应为空，原始内容=%s", raw)
	}
	if payload.Error.Code == "" {
		t.Errorf("error.code 不应为空，原始内容=%s", raw)
	}

	// 旧格式的顶层 code/message 字段不应再出现——
	// 出现说明有路径漏改，两种形状混用的问题没解决。
	var legacy map[string]any
	if err := json.Unmarshal([]byte(raw), &legacy); err == nil {
		if _, hasLegacyCode := legacy["code"]; hasLegacyCode {
			t.Errorf("不应再有顶层 code 字段（EATC 旧格式），原始内容=%s", raw)
		}
		if _, hasLegacyData := legacy["data"]; hasLegacyData {
			t.Errorf("不应再有顶层 data 字段（EATC 旧格式），原始内容=%s", raw)
		}
	}
}

// TestUpstreamErrorCarriesRequestID 验证错误响应带上请求 ID。
func TestUpstreamErrorCarriesRequestID(t *testing.T) {
	h := newErrorShapeHandler(t)

	body := strings.NewReader(`{"model":"gpt-4","messages":[]}`)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(HeaderRequestID, "req_shape_test_001")

	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if got := w.Header().Get(HeaderRequestID); got != "req_shape_test_001" {
		t.Errorf("响应头应回显请求 ID，实际=%q", got)
	}

	raw := w.Body.String()
	if !strings.Contains(raw, "req_shape_test_001") {
		t.Errorf("错误体应含请求 ID，原始内容=%s", raw)
	}
}

// TestUpstreamErrorDoesNotLeakInternalDetail 验证错误体不泄漏上游错误细节。
//
// 说明：
//
//	上游错误信息可能包含内部拓扑、凭证片段。
//	细节进日志，响应体只给调用方可读的安全描述。
func TestUpstreamErrorDoesNotLeakInternalDetail(t *testing.T) {
	h := newErrorShapeHandler(t)

	body := strings.NewReader(`{"model":"gpt-4","messages":[]}`)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	r.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	raw := w.Body.String()
	// 127.0.0.1:1 是本测试用的上游地址，不应出现在响应体里。
	if strings.Contains(raw, "127.0.0.1") {
		t.Errorf("响应体不应泄漏上游地址，原始内容=%s", raw)
	}
}

// newPathEchoHandler 构造一个回显上游收到的路径的 Handler。
//
// 参数说明：
//   - t: 测试上下文
//   - stripPrefix: [bool] 路由是否要求剥离路径前缀
//   - received: *[string] 接收上游实际收到的路径
//
// 返回说明：
//   - *Handler: Handler 实例
func newPathEchoHandler(t *testing.T, stripPrefix bool, received *string) *Handler {
	t.Helper()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*received = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	t.Cleanup(upstream.Close)

	cfg := &config.Config{
		Upstreams: []config.UpstreamConfig{
			{Name: "echo", Target: upstream.URL},
		},
		Routes: []config.RouteConfig{
			{
				PathPrefix:   "/v1/",
				Upstream:     "echo",
				AuthRequired: false,
				StripPrefix:  stripPrefix,
			},
		},
	}
	cfg.Quota.Enabled = false

	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	return NewHandler(cfg, log, obsv.New(), nil, nil, nil, nil, nil)
}

// TestStripPrefixApplied 验证路由开启剥离后上游收到的是去前缀路径。
//
// 说明：
//
//	strip_prefix 此前定义了却从不生效——
//	控制面/配置里打开它，上游收到的仍是带前缀的原始路径。
func TestStripPrefixApplied(t *testing.T) {
	var received string
	h := newPathEchoHandler(t, true, &received)

	body := strings.NewReader(`{"model":"gpt-4","messages":[]}`)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	r.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if received != "/chat/completions" {
		t.Errorf("上游应收到去前缀路径 /chat/completions，实际=%q", received)
	}
}

// TestStripPrefixDisabled 验证未开启剥离时上游收到原始路径。
func TestStripPrefixDisabled(t *testing.T) {
	var received string
	h := newPathEchoHandler(t, false, &received)

	body := strings.NewReader(`{"model":"gpt-4","messages":[]}`)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	r.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if received != "/v1/chat/completions" {
		t.Errorf("上游应收到原始路径 /v1/chat/completions，实际=%q", received)
	}
}
