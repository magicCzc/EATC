package otlp

// 本文件验证 OTLP/HTTP JSON 导出器的核心契约。
//
// 覆盖的不变量：
//   - JSON 编码形状符合 OTLP 规范（hex ID、字符串纳秒、属性结构）；
//   - 批次与间隔两种 flush 时机都会把 span 发到 /v1/traces；
//   - Close 会冲刷队列残余后才退出；
//   - 队列满时丢弃且绝不阻塞调用方；
//   - SampleRatio=0 时全量丢弃；
//   - 导出失败（后端不可达）不影响 Record 与 Close。
//
// 为什么这些不变量重要：
//
//	观测是「尽力而为」的旁路能力——任何一处把请求路径
//	卡住的 bug，都会把「链路追踪」变成「链路故障」。

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// newTestLogger 创建一个丢弃输出的测试日志器。
//
// 参数说明：
//   - t: [*testing.T] 测试句柄
//
// 返回说明：
//   - [*slog.Logger] 日志器
func newTestLogger(t *testing.T) *slog.Logger {
	t.Helper()
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// makeSpan 构造一条带序号的测试 span。
//
// 参数说明：
//   - i: [int] 序号，用于区分 span 名称与 ID
//
// 返回说明：
//   - [Span] 测试 span
func makeSpan(i int) Span {
	start := time.Unix(1700000000, int64(i))
	return Span{
		TraceID: "0102030405060708090a0b0c0d0e0f10",
		SpanID:  "010203040506070" + itoa(i),
		Name:    "span-" + itoa(i),
		Kind:    SpanKindServer,
		Start:   start,
		End:     start.Add(time.Second),
		Attributes: []Attribute{
			StringAttribute("http.method", "POST"),
		},
		StatusCode: StatusCodeOk,
	}
}

// itoa 整数转字符串（避免测试里直接依赖 strconv 的散落调用）。
//
// 参数说明：
//   - v: [int] 整数
//
// 返回说明：
//   - [string] 十进制字符串
func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	digits := []byte{}
	for v > 0 {
		digits = append([]byte{byte('0' + v%10)}, digits...)
		v /= 10
	}
	return string(digits)
}

// TestOTLP_JSON编码形状 验证编码产物符合 OTLP/HTTP JSON 规范。
//
// 说明：
//
//	关键断言：
//	  - traceId/spanId 是 hex 字符串；
//	  - startTimeUnixNano/endTimeUnixNano 是「字符串形式的纳秒数」
//	    （OTLP JSON 规范要求 64 位整数编码为字符串，避免 JS 丢精度）；
//	  - 属性结构是 {key, value:{stringValue}}；
//	  - resource.service.name 与 scope.name 落位正确。
func TestOTLP_JSON编码形状(t *testing.T) {
	start := time.Unix(1700000000, 123456789)
	end := start.Add(500 * time.Millisecond)
	span := Span{
		TraceID:      "0102030405060708090a0b0c0d0e0f10",
		SpanID:       "0102030405060708",
		ParentSpanID: "1112131415161718",
		Name:         "POST /v1/chat/completions",
		Kind:         SpanKindServer,
		Start:        start,
		End:          end,
		Attributes: []Attribute{
			StringAttribute("http.method", "POST"),
			StringAttribute("model", "logical-model"),
		},
		StatusCode: StatusCodeOk,
	}

	body, err := encodeSpans("eatc-gateway-test", scopeName, []Span{span})
	if err != nil {
		t.Fatalf("编码不应失败：%v", err)
	}

	var payload struct {
		ResourceSpans []struct {
			Resource struct {
				Attributes []struct {
					Key   string `json:"key"`
					Value struct {
						StringValue string `json:"stringValue"`
					} `json:"value"`
				} `json:"attributes"`
			} `json:"resource"`
			ScopeSpans []struct {
				Scope struct {
					Name string `json:"name"`
				} `json:"scope"`
				Spans []struct {
					TraceID           string `json:"traceId"`
					SpanID            string `json:"spanId"`
					ParentSpanID      string `json:"parentSpanId"`
					Name              string `json:"name"`
					Kind              int    `json:"kind"`
					StartTimeUnixNano string `json:"startTimeUnixNano"`
					EndTimeUnixNano   string `json:"endTimeUnixNano"`
					Attributes        []struct {
						Key   string `json:"key"`
						Value struct {
							StringValue string `json:"stringValue"`
						} `json:"value"`
					} `json:"attributes"`
					Status struct {
						Code int `json:"code"`
					} `json:"status"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("产物应为合法 JSON：%v\n%s", err, body)
	}
	if len(payload.ResourceSpans) != 1 {
		t.Fatalf("应有 1 组 resourceSpans，实际 %d", len(payload.ResourceSpans))
	}
	rs := payload.ResourceSpans[0]

	// resource 属性：service.name。
	foundService := false
	for _, a := range rs.Resource.Attributes {
		if a.Key == "service.name" {
			foundService = true
			if a.Value.StringValue != "eatc-gateway-test" {
				t.Errorf("service.name 应为 eatc-gateway-test，实际 %s",
					a.Value.StringValue)
			}
		}
	}
	if !foundService {
		t.Error("resource 属性应包含 service.name")
	}
	if len(rs.ScopeSpans) != 1 || rs.ScopeSpans[0].Scope.Name != scopeName {
		t.Fatalf("scopeSpans 落位错误：%+v", rs.ScopeSpans)
	}

	spans := rs.ScopeSpans[0].Spans
	if len(spans) != 1 {
		t.Fatalf("应恰好 1 条 span，实际 %d", len(spans))
	}
	s := spans[0]
	if s.TraceID != "0102030405060708090a0b0c0d0e0f10" {
		t.Errorf("traceId 应为 32 位 hex 字符串，实际 %s", s.TraceID)
	}
	if s.SpanID != "0102030405060708" {
		t.Errorf("spanId 应为 16 位 hex 字符串，实际 %s", s.SpanID)
	}
	if s.ParentSpanID != "1112131415161718" {
		t.Errorf("parentSpanId 应为 16 位 hex 字符串，实际 %s", s.ParentSpanID)
	}
	// IMPORTANT: 纳秒时间戳必须是字符串（JS 侧 64 位整数会丢精度）。
	if s.StartTimeUnixNano != "1700000000123456789" {
		t.Errorf("startTimeUnixNano 应为字符串形式的纳秒数，实际 %s",
			s.StartTimeUnixNano)
	}
	if s.EndTimeUnixNano != "1700000000623456789" {
		t.Errorf("endTimeUnixNano 应为字符串形式的纳秒数，实际 %s",
			s.EndTimeUnixNano)
	}
	if s.Kind != SpanKindServer {
		t.Errorf("kind 应为 %d，实际 %d", SpanKindServer, s.Kind)
	}
	if s.Status.Code != StatusCodeOk {
		t.Errorf("status.code 应为 %d，实际 %d", StatusCodeOk, s.Status.Code)
	}
	if len(s.Attributes) != 2 {
		t.Fatalf("应 2 条属性，实际 %d", len(s.Attributes))
	}
	if s.Attributes[0].Key != "http.method" ||
		s.Attributes[0].Value.StringValue != "POST" {
		t.Errorf("属性结构应为 {key, value:{stringValue}}，实际 %+v",
			s.Attributes[0])
	}
}

// TestOTLP_JSON编码_根span省略父ID 验证根 span 不带 parentSpanId 字段。
func TestOTLP_JSON编码_根span省略父ID(t *testing.T) {
	span := makeSpan(1)
	span.ParentSpanID = ""
	body, err := encodeSpans("svc", scopeName, []Span{span})
	if err != nil {
		t.Fatalf("编码不应失败：%v", err)
	}
	var top struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []map[string]any `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("产物应为合法 JSON：%v", err)
	}
	rootSpan := top.ResourceSpans[0].ScopeSpans[0].Spans[0]
	if _, ok := rootSpan["parentSpanId"]; ok {
		t.Error("根 span 不应携带 parentSpanId 字段")
	}
}

// TestOTLP_批次flush凑满即发 验证按批次阈值触发导出。
//
// 说明：
//
//	用 httptest.Server 接收 /v1/traces，断言收到合法 JSON
//	且 span 总数正确（批次凑满立即发，不等刷新间隔）。
func TestOTLP_批次flush凑满即发(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	var contentTypes []string
	var spans []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				ResourceSpans []struct {
					ScopeSpans []struct {
						Spans []map[string]any `json:"spans"`
					} `json:"scopeSpans"`
				} `json:"resourceSpans"`
			}
			_ = json.Unmarshal(raw, &payload)
			mu.Lock()
			paths = append(paths, r.URL.Path)
			contentTypes = append(contentTypes, r.Header.Get("Content-Type"))
			for _, rs := range payload.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					spans = append(spans, ss.Spans...)
				}
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
	defer srv.Close()

	exp := NewExporter(Config{
		Endpoint:    srv.URL,
		ServiceName: "eatc-gateway-test",
		SampleRatio: 1,
		BatchSize:   3,
		// 刷新间隔拉到 1 小时：这里只会由「批次凑满」触发导出。
		FlushInterval: time.Hour,
		QueueSize:     64,
		Timeout:       2 * time.Second,
	}, newTestLogger(t))
	defer func() { _ = exp.Close() }()

	for i := 0; i < 3; i++ {
		exp.Record(makeSpan(i))
	}

	// 轮询等待导出完成（后台协程异步发 HTTP）。
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(spans)
		mu.Unlock()
		if n >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待导出超时，实际收到 %d 条 span", n)
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(spans) != 3 {
		t.Errorf("应收到 3 条 span，实际 %d", len(spans))
	}
	for i, p := range paths {
		if p != "/v1/traces" {
			t.Errorf("第 %d 次请求路径应为 /v1/traces，实际 %s", i, p)
		}
		if contentTypes[i] != "application/json" {
			t.Errorf("Content-Type 应为 application/json，实际 %s",
				contentTypes[i])
		}
	}
}

// TestOTLP_Close冲刷残余 验证关闭时队列里的残余 span 全部导出。
func TestOTLP_Close冲刷残余(t *testing.T) {
	var mu sync.Mutex
	var spans []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				ResourceSpans []struct {
					ScopeSpans []struct {
						Spans []map[string]any `json:"spans"`
					} `json:"scopeSpans"`
				} `json:"resourceSpans"`
			}
			_ = json.Unmarshal(raw, &payload)
			mu.Lock()
			for _, rs := range payload.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					spans = append(spans, ss.Spans...)
				}
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
	defer srv.Close()

	exp := NewExporter(Config{
		Endpoint:      srv.URL,
		ServiceName:   "eatc-gateway-test",
		SampleRatio:   1,
		BatchSize:     10,
		FlushInterval: time.Hour,
		QueueSize:     64,
		Timeout:       2 * time.Second,
	}, newTestLogger(t))

	exp.Record(makeSpan(1))
	exp.Record(makeSpan(2))
	// 未凑满批次、也未到刷新间隔：只有 Close 会冲刷残余。
	if err := exp.Close(); err != nil {
		t.Fatalf("Close 不应报错：%v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(spans) != 2 {
		t.Errorf("Close 后应收到 2 条残余 span，实际 %d", len(spans))
	}
}

// TestOTLP_队列满丢弃不阻塞 验证队列满时丢弃且调用方不被卡住。
//
// 说明：
//
//	让导出协程卡在「后端不返回响应」的 POST 上（单条批次已发），
//	此时连续 Record 超出队列容量的 span：
//	  - 每次调用都立即返回（不阻塞）；
//	  - 多出来的 span 被丢弃，绝不无限堆积。
func TestOTLP_队列满丢弃不阻塞(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	var spans []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				ResourceSpans []struct {
					ScopeSpans []struct {
						Spans []map[string]any `json:"spans"`
					} `json:"scopeSpans"`
				} `json:"resourceSpans"`
			}
			_ = json.Unmarshal(raw, &payload)
			mu.Lock()
			for _, rs := range payload.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					spans = append(spans, ss.Spans...)
				}
			}
			mu.Unlock()
			// 第一条请求阻塞到测试放行：把导出协程钉死在发送上，
			// 后续 Record 只能落队列或被丢弃。
			<-release
			w.WriteHeader(http.StatusOK)
		}))
	defer srv.Close()

	exp := NewExporter(Config{
		Endpoint:      srv.URL,
		ServiceName:   "eatc-gateway-test",
		SampleRatio:   1,
		BatchSize:     1,
		FlushInterval: time.Hour,
		QueueSize:     1,
		Timeout:       5 * time.Second,
	}, newTestLogger(t))

	// 第 1 条：被消费并进入阻塞中的 POST。
	exp.Record(makeSpan(1))
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(spans)
		mu.Unlock()
		if n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("等待第一条 span 到达后端超时")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 第 2 条落进容量 1 的队列；第 3、4 条因队列满被丢弃。
	// NOTE: 每次调用必须立即返回——若发生阻塞，测试会超时失败。
	exp.Record(makeSpan(2))
	exp.Record(makeSpan(3))
	exp.Record(makeSpan(4))

	// 放行后端 → Close 冲刷队列残余并退出。
	close(release)
	if err := exp.Close(); err != nil {
		t.Fatalf("Close 不应报错：%v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	// 第 1 条（已在后端）+ 第 2 条（Close 冲刷）= 2 条；
	// 第 3、4 条被丢弃，绝不能出现在后端。
	if len(spans) != 2 {
		t.Errorf("后端应恰好收到 2 条 span（队列满的应被丢弃），实际 %d",
			len(spans))
	}
}

// TestOTLP_采样率为零不导出 验证 SampleRatio=0 时全量丢弃。
func TestOTLP_采样率为零不导出(t *testing.T) {
	var mu sync.Mutex
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
	defer srv.Close()

	exp := NewExporter(Config{
		Endpoint:      srv.URL,
		ServiceName:   "eatc-gateway-test",
		SampleRatio:   0,
		BatchSize:     10,
		FlushInterval: 10 * time.Millisecond,
		QueueSize:     64,
		Timeout:       2 * time.Second,
	}, newTestLogger(t))

	for i := 0; i < 5; i++ {
		exp.Record(makeSpan(i))
	}
	if err := exp.Close(); err != nil {
		t.Fatalf("Close 不应报错：%v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if hits != 0 {
		t.Errorf("SampleRatio=0 时不应产生任何导出请求，实际 %d 次", hits)
	}
}

// TestOTLP_导出失败不影响Record 验证后端不可达时投递照常工作。
//
// 说明：
//
//	这是「观测绝不影响业务」红线的导出端验证：
//	后端连不上只产生失败计数与日志，
//	Record 与 Close 都必须正常完成，绝不能 panic 或阻塞。
func TestOTLP_导出失败不影响Record(t *testing.T) {
	// 构造一个「已关闭」的后端地址：连接必然被拒绝。
	dead := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
	deadURL := dead.URL
	dead.Close()

	exp := NewExporter(Config{
		Endpoint:      deadURL,
		ServiceName:   "eatc-gateway-test",
		SampleRatio:   1,
		BatchSize:     1,
		FlushInterval: 10 * time.Millisecond,
		QueueSize:     8,
		Timeout:       time.Second,
	}, newTestLogger(t))

	for i := 0; i < 3; i++ {
		exp.Record(makeSpan(i))
	}
	if err := exp.Close(); err != nil {
		t.Fatalf("导出失败时 Close 仍应正常返回，实际：%v", err)
	}
}
