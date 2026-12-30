package proxy

// 本文件在真实转发链路上验证「OTLP 链路追踪 span」的端到端行为。
//
// 覆盖的核心不变量：
//   - 一次成功转发恰好产出 1 条 span，attributes 带全
//     upstream / model / class 等归因维度；
//   - 响应体中断（ErrAbortHandler）场景下：
//       1. span 仍被结算（defer 先记账再 re-panic，不被 panic 跳过）；
//       2. span 状态为 Error 且带 error.type 归因；
//       3. 中断语义原样保留（客户端读到 unexpected EOF）。
//
// 为什么这个测试重要：
//
//	span 结算 defer 是「在 panic 路径上记账」的最后一道关口——
//	若实现吞掉了 panic，客户端会把截断的响应当成完整内容
//	（静默截断比崩溃严重得多）；若实现忘了 re-panic 或漏记账，
//	链路后端里最需要排查的失败请求反而没有 span。
//
//	测试不需要任何测试钩子：伪 Collector（httptest.Server）+
//	BatchSize=1 的即时导出，轮询等待即可确定性断言。

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/obsv"
	"github.com/magicCzc/EATC/gateway/internal/otlp"
)

// collectedSpan 是从导出请求里解析出的单条 span（测试视图）。
//
// 说明：
//
//	只声明测试关心的字段；OTLP JSON 的完整结构见 otlp 包。
type collectedSpan struct {
	// TraceID 是调用链 ID（32 位 hex 字符串）。
	TraceID string `json:"traceId"`
	// SpanID 是本操作 ID（16 位 hex 字符串）。
	SpanID string `json:"spanId"`
	// Name 是 span 名称。
	Name string `json:"name"`
	// Kind 是 span 种类（服务端 span 应为 2）。
	Kind int `json:"kind"`
	// Attributes 是归因维度属性列表。
	Attributes []struct {
		Key   string `json:"key"`
		Value struct {
			StringValue string `json:"stringValue"`
		} `json:"value"`
	} `json:"attributes"`
	// Status 是 span 状态（code: 0=Unset 1=Ok 2=Error）。
	Status struct {
		Code int `json:"code"`
	} `json:"status"`
}

// spanCollector 是接收 OTLP 导出请求的伪 Collector。
type spanCollector struct {
	// server 是伪 Collector 实例（调用方需调用 Close 关闭）。
	server *httptest.Server

	// mu 保护 spans 与 paths 的并发访问。
	mu sync.Mutex
	// spans 是已收到的全部 span，按到达顺序排列。
	spans []collectedSpan
	// paths 是已收到的请求路径列表（应为 /v1/traces）。
	paths []string
}

// newSpanCollector 启动伪 Collector 并开始记录导出请求。
//
// 参数说明：
//   - t: [*testing.T] 测试句柄（收到非法 JSON 时直接报错）
//
// 返回说明：
//   - [*spanCollector] 伪 Collector（调用方需调用 Close 关闭）
func newSpanCollector(t *testing.T) *spanCollector {
	t.Helper()
	c := &spanCollector{}
	c.server = httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				ResourceSpans []struct {
					ScopeSpans []struct {
						Spans []collectedSpan `json:"spans"`
					} `json:"scopeSpans"`
				} `json:"resourceSpans"`
			}
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Errorf("Collector 收到非法 JSON：%v\n%s", err, raw)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.URL.Path != "/v1/traces" {
				t.Errorf("导出路径应为 /v1/traces，实际 %s", r.URL.Path)
			}
			c.mu.Lock()
			c.paths = append(c.paths, r.URL.Path)
			for _, rs := range payload.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					c.spans = append(c.spans, ss.Spans...)
				}
			}
			c.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
	return c
}

// snapshot 返回已收到 span 的副本。
//
// 返回说明：
//   - [[]collectedSpan] span 快照
func (c *spanCollector) snapshot() []collectedSpan {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]collectedSpan, len(c.spans))
	copy(out, c.spans)
	return out
}

// waitForSpans 轮询等待至少 1 条 span 到达（后台导出是异步的）。
//
// 参数说明：
//   - t: [*testing.T] 测试句柄
//   - timeout: [time.Duration] 最长等待时长
//
// 返回说明：
//   - [[]collectedSpan] 已收到的 span 快照
//
// 异常情况：
//   - 超时未到达：直接 Fatal 终止测试。
func (c *spanCollector) waitForSpans(t *testing.T, timeout time.Duration) []collectedSpan {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		spans := c.snapshot()
		if len(spans) >= 1 {
			return spans
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 span 超时（%s），后端未收到任何导出请求", timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// attrValue 读取 span 属性里指定 key 的字符串值，缺失返回空串。
func attrValue(s collectedSpan, key string) string {
	for _, a := range s.Attributes {
		if a.Key == key {
			return a.Value.StringValue
		}
	}
	return ""
}

// TestSpanExporter_转发成功产出一条span 验证成功路径的 span 内容。
//
// 说明：
//
//	注入 exporter 走一次完整转发，断言：
//	  - 恰好 1 条 span；
//	  - trace/span ID 形状正确（hex 长度）；
//	  - attributes 带齐 upstream / model / http.method /
//	    http.route / class / status 维度；
//	  - 成功请求的 span 状态为 Ok。
func TestSpanExporter_转发成功产出一条span(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
		}))
	defer up.Close()

	col := newSpanCollector(t)
	defer col.server.Close()

	// BatchSize=1：每条 span 即时导出，测试可轮询确定性断言。
	exp := otlp.NewExporter(otlp.Config{
		Endpoint:      col.server.URL,
		ServiceName:   "eatc-gateway-test",
		SampleRatio:   1,
		BatchSize:     1,
		FlushInterval: 10 * time.Millisecond,
		QueueSize:     64,
		Timeout:       2 * time.Second,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer func() { _ = exp.Close() }()

	cfg := &config.Config{
		Upstreams: []config.UpstreamConfig{{Name: "up-a", Target: up.URL}},
		Routes: []config.RouteConfig{
			{PathPrefix: "/v1/", Upstream: "up-a"},
		},
	}
	h := NewHandler(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)),
		obsv.New(), nil, nil, nil, nil, nil)
	h.WithSpanExporter(exp)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model","messages":[`+
			`{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	spans := col.waitForSpans(t, 2*time.Second)
	if len(spans) != 1 {
		t.Fatalf("一次请求应恰好产出 1 条 span，实际 %d", len(spans))
	}
	s := spans[0]

	// ID 形状：W3C Trace Context 的 hex 字符串。
	if len(s.TraceID) != 32 {
		t.Errorf("traceId 应为 32 位 hex，实际 %q", s.TraceID)
	}
	if len(s.SpanID) != 16 {
		t.Errorf("spanId 应为 16 位 hex，实际 %q", s.SpanID)
	}
	if s.Kind != otlp.SpanKindServer {
		t.Errorf("kind 应为服务端 %d，实际 %d", otlp.SpanKindServer, s.Kind)
	}

	// 归因维度：与遥测同源。
	if got := attrValue(s, "upstream"); got != "up-a" {
		t.Errorf("attributes 应含 upstream=up-a，实际 %q", got)
	}
	if got := attrValue(s, "model"); got != "logical-model" {
		t.Errorf("attributes 应含 model=logical-model，实际 %q", got)
	}
	if got := attrValue(s, "http.method"); got != "POST" {
		t.Errorf("attributes 应含 http.method=POST，实际 %q", got)
	}
	if got := attrValue(s, "http.route"); got != "/v1/" {
		t.Errorf("attributes 应含 http.route=/v1/，实际 %q", got)
	}
	if got := attrValue(s, "class"); got != "chat" {
		t.Errorf("attributes 应含 class=chat，实际 %q", got)
	}
	if got := attrValue(s, "status"); got != "200" {
		t.Errorf("attributes 应含 status=200，实际 %q", got)
	}
	if s.Status.Code != otlp.StatusCodeOk {
		t.Errorf("成功请求的 span 状态应为 Ok(%d)，实际 %d",
			otlp.StatusCodeOk, s.Status.Code)
	}
}

// TestSpanExporter_响应中断时span为Error 验证中断路径的记账与语义。
//
// 说明：
//
//	上游吐首帧后装死 → 网关空闲超时中断响应。
//	这是 defer 结算最关键的回归点：
//	  - span 必须被结算（不能被 panic 跳过）；
//	  - span 状态必须是 Error 并带 error.type 归因；
//	  - 客户端仍必须读到 unexpected EOF（中断语义原样保留）。
func TestSpanExporter_响应中断时span为Error(t *testing.T) {
	upstream, release := setupAbortingUpstream()
	defer upstream.Close()
	// 先解除上游阻塞、再关服务器（注册顺序决定执行顺序）。
	defer close(release)

	col := newSpanCollector(t)
	defer col.server.Close()

	exp := otlp.NewExporter(otlp.Config{
		Endpoint:      col.server.URL,
		ServiceName:   "eatc-gateway-test",
		SampleRatio:   1,
		BatchSize:     1,
		FlushInterval: 10 * time.Millisecond,
		QueueSize:     64,
		Timeout:       2 * time.Second,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer func() { _ = exp.Close() }()

	cfg := &config.Config{
		Upstreams: []config.UpstreamConfig{{
			Name:                "up-a",
			Target:              upstream.URL,
			ProviderSlug:        "p-single",
			ResponseIdleTimeout: 200 * time.Millisecond,
		}},
		Routes: []config.RouteConfig{
			{PathPrefix: "/v1/", Upstream: "up-a"},
		},
	}
	h := NewHandler(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)),
		obsv.New(), nil, nil, nil, nil, nil)
	h.WithSpanExporter(exp)

	gw := httptest.NewServer(h)
	defer gw.Close()

	// 客户端必须感知到连接被中断（unexpected EOF 而非干净 EOF）。
	err := abortRequest(t, gw.Listener.Addr().String(),
		`{"model":"logical-model","stream":true}`)
	if err == nil || err.Error() == "EOF" {
		t.Fatalf("客户端应感知到连接中断，实际错误：%v", err)
	}

	spans := col.waitForSpans(t, 3*time.Second)
	if len(spans) != 1 {
		t.Fatalf("中断请求应恰好产出 1 条 span，实际 %d", len(spans))
	}
	s := spans[0]

	// 关键断言：span 状态为 Error，且带中断归因。
	if s.Status.Code != otlp.StatusCodeError {
		t.Errorf("响应中断的 span 状态应为 Error(%d)，实际 %d",
			otlp.StatusCodeError, s.Status.Code)
	}
	if got := attrValue(s, "error.type"); got != "upstream_idle_timeout" {
		t.Errorf("中断 span 应带 error.type=upstream_idle_timeout，实际 %q", got)
	}
	// 中断路径同样要有上游归因（记账发生在 re-panic 之前）。
	if got := attrValue(s, "upstream"); got != "up-a" {
		t.Errorf("中断 span 也应带 upstream=up-a，实际 %q", got)
	}
}
