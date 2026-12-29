package proxy

// 本文件验证「重试」在真实转发链路上的端到端行为。
//
// 覆盖的核心不变量：
//   - 瞬时故障（502/503）时，网关确实会重试同一个上游；
//   - 重试的第二次尝试收到的是「完整请求体」，
//     而不是被前一次尝试读空后的空体
//     （这是重试链路必然失败的根因）；
//   - 重试成功后客户端只收到一份干净的成功响应（不交织）；
//   - 4xx 这类确定性错误不重试（重试纯属浪费上游调用）；
//   - 重试次数用尽后才降级到下一个候选；
//   - 退避确实拉长了请求耗时（没有退避的重试等于立即轰击）。
//
// 为什么这个测试重要：
//
//	重试能力的价值全在「第二次尝试上游能不能真的收到请求」。
//	如果第二次发出去的是空体，上游会返回 400/502，
//	业务方看到的是「重试了但还是失败」，
//	而配置里 retry.enabled 显示为 true——
//	典型的「宣称与交付不符」。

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
	"github.com/magicCzc/EATC/gateway/internal/routing"
)

// retryUpstream 是可编排行为的伪上游。
//
// 说明：
//
//	它按调用序号返回预设的状态码序列，
//	用来精确构造「第一次失败、第二次成功」这类场景。
type retryUpstream struct {
	// server 是伪上游实例。
	server *httptest.Server
	// mu 保护 bodies 与 callTimes。
	mu sync.Mutex
	// bodies 记录每次尝试收到的请求体，按到达顺序排列。
	bodies []string
	// callTimes 记录每次调用的到达时刻，用于验证退避是否生效。
	callTimes []time.Time
	// statuses 是按调用序号返回的状态码序列；
	// 序号用尽后重复最后一个。
	statuses []int
}

// newRetryUpstream 构造一个按状态码序列响应的伪上游。
//
// 参数说明：
//   - statuses: [[]int] 状态码序列，按调用顺序消费
//
// 返回说明：
//   - [*retryUpstream] 伪上游实例（调用方需调用 Close 关闭）
func newRetryUpstream(statuses ...int) *retryUpstream {
	up := &retryUpstream{statuses: statuses}
	up.server = httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)

			up.mu.Lock()
			idx := len(up.bodies)
			up.bodies = append(up.bodies, string(raw))
			up.callTimes = append(up.callTimes, time.Now())
			status := http.StatusInternalServerError
			if idx < len(up.statuses) {
				status = up.statuses[idx]
			} else if len(up.statuses) > 0 {
				status = up.statuses[len(up.statuses)-1]
			}
			up.mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			// 成功与失败返回不同的响应体：
			// 成功时是正常的对话响应，失败时是错误体。
			//
			// WHY 必须区分：
			//	若成功时也返回含 error 字段的 JSON，
			//	「客户端是否收到失败尝试的错误体」这个断言
			//	就永远成立，测不出任何东西——
			//	断言必须只在真正发生响应交织时失败。
			if status >= 400 {
				_, _ = w.Write([]byte(`{"error":{"message":"upstream failure"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
		}))
	return up
}

// received 返回该上游历次收到的请求体副本。
//
// 返回说明：
//   - [[]string] 请求体列表
func (u *retryUpstream) received() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]string, len(u.bodies))
	copy(out, u.bodies)
	return out
}

// callCount 返回该上游被调用的次数。
//
// 返回说明：
//   - [int] 调用次数
func (u *retryUpstream) callCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.bodies)
}

// gapBetweenCalls 返回第 2 次与第 1 次调用的时间间隔。
//
// 返回说明：
//   - [time.Duration] 间隔；调用不足 2 次时返回 0
func (u *retryUpstream) gapBetweenCalls() time.Duration {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.callTimes) < 2 {
		return 0
	}
	return u.callTimes[1].Sub(u.callTimes[0])
}

// newRetryHandler 构造一个开启重试的处理器。
//
// 参数说明：
//   - upstreams: [[]config.UpstreamConfig] 网关侧上游配置
//   - retryCfg: [config.RetryConfig] 重试配置
//   - fallback: [bool] 是否开启降级
//
// 返回说明：
//   - [*Handler] 处理器实例
func newRetryHandler(
	upstreams []config.UpstreamConfig,
	retryCfg config.RetryConfig,
	fallback bool,
) *Handler {
	cfg := &config.Config{
		Upstreams: upstreams,
		Routes: []config.RouteConfig{
			{PathPrefix: "/v1/", Upstream: upstreams[0].Name},
		},
		RouteRules: config.RouteRulesConfig{
			Enabled:         true,
			FallbackEnabled: fallback,
		},
		Retry: retryCfg,
	}
	return NewHandler(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)),
		obsv.New(), nil, nil, nil, nil, nil)
}

// singleCandidateRules 构造只含一个部署的路由规则集。
//
// 返回说明：
//   - [routing.Ruleset] 规则集
func singleCandidateRules() routing.Ruleset {
	return routing.Ruleset{
		Revision: "v1",
		Routes: []routing.Rule{
			{
				ModelSlug: "logical-model",
				Deployments: []routing.Deployment{
					{ProviderSlug: "p-single", DeploymentName: "d1",
						Priority: 10, Weight: 1},
				},
			},
		},
	}
}

// applyRules 把规则集装配到处理器的路由表。
//
// 参数说明：
//   - h: [*Handler] 处理器
//   - rules: [routing.Ruleset] 规则集
func applyRules(h *Handler, rules routing.Ruleset) {
	table := routing.NewTable()
	table.Apply(&rules)
	h.routes = table
}

// TestRetryRetriesSameUpstreamOnTransientFailure 验证瞬时故障时
// 网关重试同一个上游。
func TestRetryRetriesSameUpstreamOnTransientFailure(t *testing.T) {
	// 第一次 503，第二次 200——典型的瞬时故障。
	up := newRetryUpstream(http.StatusServiceUnavailable, http.StatusOK)
	defer up.server.Close()

	h := newRetryHandler([]config.UpstreamConfig{
		{Name: "up-a", Target: up.server.URL, ProviderSlug: "p-single"},
	}, config.RetryConfig{
		Enabled:         true,
		MaxAttempts:     2,
		InitialBackoff:  10 * time.Millisecond,
		MaxBackoff:      20 * time.Millisecond,
		Multiplier:      1,
		JitterRatio:     0,
		RetryableStatus: []int{503},
	}, false)
	applyRules(h, singleCandidateRules())

	prompt := strings.Repeat("X", 512)
	payload := `{"model":"logical-model","messages":[` +
		`{"role":"user","content":"` + prompt + `"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	// 上游必须被访问 2 次（首次 + 1 次重试）。
	if got := up.callCount(); got != 2 {
		t.Fatalf("上游应被访问 2 次，实际 %d 次", got)
	}
	// 重试成功后客户端应拿到 200。
	if rec.Code != http.StatusOK {
		t.Errorf("重试成功后状态码应为 200，实际 %d", rec.Code)
	}
	// 每次尝试都必须收到完整请求体。
	bodies := up.received()
	assertBodyIntact(t, bodies[0], prompt)
	assertBodyIntact(t, bodies[1], prompt)
}

// TestRetrySuccessDeliversSingleCleanResponse 验证重试成功后
// 客户端只收到一份干净的成功响应。
//
// 说明：
//
//	这是「响应暂存器」在重试路径上的核心理由：
//	若第一次尝试的 503 错误体直接写给客户端，
//	客户端会先收到错误体、再收到成功响应，两段内容交织。
func TestRetrySuccessDeliversSingleCleanResponse(t *testing.T) {
	up := newRetryUpstream(http.StatusBadGateway, http.StatusOK)
	defer up.server.Close()

	h := newRetryHandler([]config.UpstreamConfig{
		{Name: "up-a", Target: up.server.URL, ProviderSlug: "p-single"},
	}, config.RetryConfig{
		Enabled:         true,
		MaxAttempts:     2,
		InitialBackoff:  5 * time.Millisecond,
		MaxBackoff:      10 * time.Millisecond,
		Multiplier:      1,
		JitterRatio:     0,
		RetryableStatus: []int{502},
	}, false)
	applyRules(h, singleCandidateRules())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	// 响应体必须是可解析的单一 JSON。
	body := rec.Body.String()
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("客户端收到的响应体不是合法 JSON（响应交织）：%v\n内容：%q",
			err, body)
	}
	if _, hasErr := payload["error"]; hasErr {
		t.Errorf("客户端收到了失败尝试的错误体，响应被交织：%q", body)
	}
}

// TestRetryDoesNotRetryClientError 验证 4xx 不重试。
//
// 说明：
//
//	4xx 是调用方的问题（参数错、鉴权错），
//	同一个上游重试多少次结果都一样——
//	重试纯属浪费上游调用与网关额度。
func TestRetryDoesNotRetryClientError(t *testing.T) {
	up := newRetryUpstream(http.StatusBadRequest, http.StatusOK)
	defer up.server.Close()

	h := newRetryHandler([]config.UpstreamConfig{
		{Name: "up-a", Target: up.server.URL, ProviderSlug: "p-single"},
	}, config.RetryConfig{
		Enabled:         true,
		MaxAttempts:     3,
		InitialBackoff:  5 * time.Millisecond,
		MaxBackoff:      10 * time.Millisecond,
		Multiplier:      1,
		JitterRatio:     0,
		RetryableStatus: []int{502, 503, 504},
	}, false)
	applyRules(h, singleCandidateRules())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if got := up.callCount(); got != 1 {
		t.Errorf("4xx 不应重试，上游应被访问 1 次，实际 %d 次", got)
	}
}

// TestRetryExhaustedThenFallback 验证重试次数用尽后才降级。
//
// 说明：
//
//	顺序必须是「先把这个上游的重试机会用完，再换上游」：
//	瞬时故障不该白白浪费掉换上游的机会，
//	而确定性故障也不该在同一个上游上反复试。
func TestRetryExhaustedThenFallback(t *testing.T) {
	// 首选上游一直 503；备选上游 200。
	primary := newRetryUpstream(http.StatusServiceUnavailable)
	defer primary.server.Close()
	backup := newRetryUpstream(http.StatusOK)
	defer backup.server.Close()

	rules := routing.Ruleset{
		Revision: "v1",
		Routes: []routing.Rule{
			{
				ModelSlug: "logical-model",
				Deployments: []routing.Deployment{
					{ProviderSlug: "p-primary", DeploymentName: "d1",
						Priority: 10, Weight: 1},
					{ProviderSlug: "p-backup", DeploymentName: "d2",
						Priority: 20, Weight: 1},
				},
			},
		},
	}
	h := newRetryHandler([]config.UpstreamConfig{
		{Name: "up-primary", Target: primary.server.URL, ProviderSlug: "p-primary"},
		{Name: "up-backup", Target: backup.server.URL, ProviderSlug: "p-backup"},
	}, config.RetryConfig{
		Enabled:         true,
		MaxAttempts:     2, // 首次 + 1 次重试
		InitialBackoff:  5 * time.Millisecond,
		MaxBackoff:      10 * time.Millisecond,
		Multiplier:      1,
		JitterRatio:     0,
		RetryableStatus: []int{503},
	}, true)
	applyRules(h, rules)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	// 首选上游应被访问 2 次（首次 + 1 次重试）后才降级。
	if got := primary.callCount(); got != 2 {
		t.Errorf("首选上游应被访问 2 次后才降级，实际 %d 次", got)
	}
	// 备选上游被访问 1 次并成功。
	if got := backup.callCount(); got != 1 {
		t.Errorf("备选上游应被访问 1 次，实际 %d 次", got)
	}
	if rec.Code != http.StatusOK {
		t.Errorf("降级成功后状态码应为 200，实际 %d", rec.Code)
	}
}

// TestRetryAppliesBackoffDelay 验证退避确实拉长了两次尝试的间隔。
//
// 说明：
//
//	没有退避的重试等于「立即轰击」：
//	故障上游通常需要时间恢复，立刻再打一次大概率还是失败，
//	还会把上游的恢复时间进一步推迟。
//	这个断言锁住「退避真的在生效」，防止退避被误改成 0。
func TestRetryAppliesBackoffDelay(t *testing.T) {
	up := newRetryUpstream(http.StatusServiceUnavailable, http.StatusServiceUnavailable)
	defer up.server.Close()

	const backoff = 120 * time.Millisecond
	h := newRetryHandler([]config.UpstreamConfig{
		{Name: "up-a", Target: up.server.URL, ProviderSlug: "p-single"},
	}, config.RetryConfig{
		Enabled:         true,
		MaxAttempts:     2,
		InitialBackoff:  backoff,
		MaxBackoff:      backoff,
		Multiplier:      1,
		JitterRatio:     0,
		RetryableStatus: []int{503},
	}, false)
	applyRules(h, singleCandidateRules())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	gap := up.gapBetweenCalls()
	if gap < backoff {
		t.Errorf("两次尝试间隔应至少 %v（退避生效），实际 %v", backoff, gap)
	}
}

// TestRetryDisabledDoesNotRetry 验证关闭开关时不重试。
//
// 说明：
//
//	默认配置必须保持「一次尝试」的原有行为，
//	升级不能悄悄改变线上请求的上游调用次数。
func TestRetryDisabledDoesNotRetry(t *testing.T) {
	up := newRetryUpstream(http.StatusServiceUnavailable, http.StatusOK)
	defer up.server.Close()

	h := newRetryHandler([]config.UpstreamConfig{
		{Name: "up-a", Target: up.server.URL, ProviderSlug: "p-single"},
	}, config.RetryConfig{
		Enabled:         false,
		MaxAttempts:     3,
		InitialBackoff:  5 * time.Millisecond,
		MaxBackoff:      10 * time.Millisecond,
		Multiplier:      1,
		JitterRatio:     0,
		RetryableStatus: []int{503},
	}, false)
	applyRules(h, singleCandidateRules())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if got := up.callCount(); got != 1 {
		t.Errorf("开关关闭时上游应被访问 1 次，实际 %d 次", got)
	}
}

// TestRetryAllFailedDeliversLastError 验证全部尝试失败时，
// 客户端拿到的是最后一个真实错误且响应不交织。
func TestRetryAllFailedDeliversLastError(t *testing.T) {
	up := newRetryUpstream(http.StatusBadGateway, http.StatusBadGateway,
		http.StatusBadGateway)
	defer up.server.Close()

	h := newRetryHandler([]config.UpstreamConfig{
		{Name: "up-a", Target: up.server.URL, ProviderSlug: "p-single"},
	}, config.RetryConfig{
		Enabled:         true,
		MaxAttempts:     3,
		InitialBackoff:  5 * time.Millisecond,
		MaxBackoff:      10 * time.Millisecond,
		Multiplier:      1,
		JitterRatio:     0,
		RetryableStatus: []int{502},
	}, false)
	applyRules(h, singleCandidateRules())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"logical-model"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	// 上游应被访问 3 次（首次 + 2 次重试）。
	if got := up.callCount(); got != 3 {
		t.Errorf("上游应被访问 3 次，实际 %d 次", got)
	}
	// 客户端拿到的应是可解析的单一 JSON。
	body := rec.Body.String()
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("客户端收到的响应体不是合法 JSON（响应交织）：%v\n内容：%q",
			err, body)
	}
}
