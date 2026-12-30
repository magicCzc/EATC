package proxy

// 本文件在真实转发链路上验证响应体空闲超时的端到端行为。
//
// 覆盖的核心不变量：
//   - 上游「返回响应头后装死」时，网关会及时中断而不是无限期挂起；
//   - 空闲超时被记为上游失败（熔断器能看到它），而不是被 200 掩盖；
//   - 上游持续吐数据的流式响应不被误杀。
//
// 为什么这个测试重要：
//
//	单测只能证明「读包装器能超时」，
//	端到端才能证明「超时真的发生在真实链路上」，
//	且「熔断器真的收到了失败信号」——
//	后者是最容易漏的一环：
//	空闲超时发生在响应头之后，状态码是 200，
//	按状态码判定的老逻辑会把它记成成功。

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/obsv"
)

// stallingUpstream 是「返回响应头后装死」的伪上游。
//
// 说明：
//
//	它先写响应头并 flush（模拟 SSE 首帧已到），
//	然后永久阻塞在通道上不写任何数据。
type stallingUpstream struct {
	// server 是伪上游实例。
	server *httptest.Server
	// release 用于在测试结束时解除上游阻塞。
	release chan struct{}
}

// newStallingUpstream 构造一个「吐一帧后装死」的伪上游。
//
// 返回说明：
//   - [*stallingUpstream] 伪上游实例（调用方需调用 Close 关闭）
func newStallingUpstream() *stallingUpstream {
	up := &stallingUpstream{release: make(chan struct{})}
	up.server = httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			// 响应头 + 首帧，模拟流式响应已经开始。
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: 第一帧\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// 此后永久装死：不写数据，也不关闭连接。
			<-up.release
		}))
	return up
}

// Close 关闭伪上游并解除阻塞。
func (u *stallingUpstream) Close() {
	select {
	case <-u.release:
	default:
		close(u.release)
	}
	u.server.Close()
}

// newIdleTimeoutHandler 构造一个带空闲超时配置的处理器。
//
// 参数说明：
//   - upstreams: [[]config.UpstreamConfig] 上游配置列表
//     （空闲超时取自其中的 ResponseIdleTimeout 字段）
//   - breakerCfg: [config.CircuitBreakerConfig] 熔断器配置，
//     真实服务器测试用它开启熔断以便断言记账生效；
//     常规测试传零值（熔断关闭）
//
// 返回说明：
//   - [*Handler] 处理器实例
func newIdleTimeoutHandler(
	upstreams []config.UpstreamConfig, breakerCfg config.CircuitBreakerConfig,
) *Handler {
	cfg := &config.Config{
		Upstreams: upstreams,
		Routes: []config.RouteConfig{
			{PathPrefix: "/v1/", Upstream: upstreams[0].Name},
		},
		RouteRules:     config.RouteRulesConfig{Enabled: true},
		CircuitBreaker: breakerCfg,
	}
	return NewHandler(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)),
		obsv.New(), nil, nil, nil, nil, nil)
}

// TestIdleTimeout_上游装死时请求被中断 验证端到端的空闲超时。
//
// 说明：
//
//	这是本能力的存在理由：
//	上游返回响应头后装死，网关若不设保护，
//	这个请求会永远挂着——
//	连接槽被占、goroutine 泄漏、上游并发额度被慢慢吃光，
//	最终整个上游对网关彻底不可用，而监控看板一片绿。
//
//	生活化比喻：客人点了菜，厨房接了单就不动了。
//	没有「上菜超时」，餐馆会一直留着这个桌位，
//	其他客人来了没位子可坐。
func TestIdleTimeout_上游装死时请求被中断(t *testing.T) {
	up := newStallingUpstream()
	defer up.Close()

	h := newIdleTimeoutHandler([]config.UpstreamConfig{
		{
			Name:                "up-a",
			Target:              up.server.URL,
			ProviderSlug:        "p-single",
			ResponseIdleTimeout: 200 * time.Millisecond,
		},
	}, config.CircuitBreakerConfig{})
	applyRules(h, singleCandidateRules())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()

	select {
	case <-done:
		// 请求已完成（超时中断生效）。
	case <-time.After(5 * time.Second):
		t.Fatal("上游装死时请求未在预期时间内被中断")
	}

	// 客户端应拿到部分内容（首帧已透传），
	// 且能确认响应流确实结束了（不是挂死）。
	body := rec.Body.String()
	if body == "" {
		t.Error("首帧应已透传给客户端")
	}
}

// TestIdleTimeout_记为上游失败触发熔断 验证空闲超时进入熔断计数。
//
// 说明：
//
//	这是最容易漏的一环：
//	空闲超时发生在响应头写出之后，此时状态码是 200。
//	若按状态码判定上游健康度，这次截断会被记成「成功」——
//	  - 熔断器永远不触发；
//	  - 遥测里看不到异常；
//	  - 看板一片绿，业务方却在持续受损。
//
//	所以空闲超时必须独立标记并计入失败。
func TestIdleTimeout_记为上游失败触发熔断(t *testing.T) {
	up := newStallingUpstream()
	defer up.Close()

	// 熔断阈值设为 1：只要有一次失败就该熔断，便于断言。
	cfg := &config.Config{
		Upstreams: []config.UpstreamConfig{
			{
				Name:                "up-a",
				Target:              up.server.URL,
				ProviderSlug:        "p-single",
				ResponseIdleTimeout: 150 * time.Millisecond,
			},
		},
		Routes: []config.RouteConfig{
			{PathPrefix: "/v1/", Upstream: "up-a"},
		},
		RouteRules: config.RouteRulesConfig{Enabled: true},
		CircuitBreaker: config.CircuitBreakerConfig{
			Enabled:           true,
			FailureThreshold:  1,
			Cooldown:          30 * time.Second,
			HalfOpenMaxProbes: 1,
		},
	}
	h := NewHandler(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)),
		obsv.New(), nil, nil, nil, nil, nil)
	applyRules(h, singleCandidateRules())

	// 第一次请求：上游装死 → 空闲超时。
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	// 熔断器应已记录失败并打开。
	brk := h.breakers.get("up-a", cfg.CircuitBreaker)
	if !brk.isOpen(testCtx) {
		t.Error("空闲超时后上游应被熔断（未记为失败）")
	}
}

// TestIdleTimeout_持续吐数据不误杀 验证流式响应不被中断。
//
// 说明：
//
//	这是必须守住的红线：
//	空闲超时的价值在于「抓装死」，而不是「限时截断」。
//	若把正常的慢速流式响应也掐了，
//	那就是用一个新故障换掉了一个老问题。
func TestIdleTimeout_持续吐数据不误杀(t *testing.T) {
	// 上游每 30ms 吐一帧，共 8 帧，总时长约 240ms。
	// 空闲阈值设为 150ms——单帧间隔远小于阈值，
	// 但**总时长**超过了阈值。
	//
	// WHY 这个构造重要：
	//	若实现误用了「总时长超时」，
	//	这个请求会在第 150ms 被砍断——
	//	正好验证「空闲」而非「总时长」的实现方式。
	const frames = 8
	up := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			for i := 0; i < frames; i++ {
				_, _ = w.Write([]byte("data: 帧\n\n"))
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				time.Sleep(30 * time.Millisecond)
			}
		}))
	defer up.Close()

	h := newIdleTimeoutHandler([]config.UpstreamConfig{
		{
			Name:                "up-a",
			Target:              up.URL,
			ProviderSlug:        "p-single",
			ResponseIdleTimeout: 150 * time.Millisecond,
		},
	}, config.CircuitBreakerConfig{})
	applyRules(h, singleCandidateRules())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("流式响应未正常结束")
	}

	// 所有帧都应完整透传。
	if got := rec.Body.Len(); got < frames*len("data: 帧\n\n") {
		t.Errorf("流式响应应完整透传 %d 帧，实际字节 %d（可能被误截断）",
			frames, got)
	}
}
