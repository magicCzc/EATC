package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/routing"
)

// TestInflightLimiterBasic 验证并发限流器的基本行为。
//
// 说明：
//
//	这是最基础的「占位-释放」语义：
//	达到上限就拒绝，释放后又能继续占用。
func TestInflightLimiterBasic(t *testing.T) {
	lim := newInflightLimiter(map[string]int{"up": 2})

	if !lim.acquire("up") {
		t.Fatal("第 1 次占用应成功")
	}
	if !lim.acquire("up") {
		t.Fatal("第 2 次占用应成功")
	}
	if lim.acquire("up") {
		t.Fatal("第 3 次占用应失败，已达上限 2")
	}
	if cur := lim.current("up"); cur != 2 {
		t.Errorf("当前在途数应为 2，实际 %d", cur)
	}

	lim.release("up")
	if !lim.acquire("up") {
		t.Fatal("释放后应能再次占用")
	}
}

// TestInflightLimiterUnlimited 验证未配置上限的上游不受限制。
func TestInflightLimiterUnlimited(t *testing.T) {
	lim := newInflightLimiter(map[string]int{})

	for i := 0; i < 100; i++ {
		if !lim.acquire("unlimited") {
			t.Fatalf("第 %d 次占用应成功，未配置上限时不限并发", i+1)
		}
	}
}

// TestInflightLimiterReleaseNoNegative 验证释放不会把计数压成负数。
//
// 说明：
//
//	负计数会让后续请求全部放行——
//	并发保护直接失效，比没有保护更危险。
func TestInflightLimiterReleaseNoNegative(t *testing.T) {
	lim := newInflightLimiter(map[string]int{"up": 1})

	// 未占用就释放：计数不应变成负数。
	lim.release("up")
	if cur := lim.current("up"); cur != 0 {
		t.Errorf("计数不应为负，实际 %d", cur)
	}
	if !lim.acquire("up") {
		t.Fatal("计数归零后应能正常占用")
	}
}

// TestInflightLimiterConcurrentSafe 验证并发场景下的计数正确性。
//
// 说明：
//
//	并发上限本身就是为了应对高并发，
//	限流器的计数如果不是原子的，保护就是假的。
func TestInflightLimiterConcurrentSafe(t *testing.T) {
	const limit = 10
	const goroutines = 100

	lim := newInflightLimiter(map[string]int{"up": limit})

	var mu sync.Mutex
	var peak int

	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !lim.acquire("up") {
				return
			}
			cur := lim.current("up")
			mu.Lock()
			if cur > peak {
				peak = cur
			}
			mu.Unlock()
			time.Sleep(time.Millisecond)
			lim.release("up")
		}()
	}
	wg.Wait()

	if peak > limit {
		t.Errorf("并发峰值 %d 超过上限 %d", peak, limit)
	}
	if cur := lim.current("up"); cur != 0 {
		t.Errorf("全部释放后在途数应为 0，实际 %d", cur)
	}
}

// slowUpstream 是一个响应缓慢的上游，用于制造在途请求堆积。
type slowUpstream struct {
	// server 是测试用 HTTP 服务。
	server *httptest.Server
	// release 是解除阻塞的信号通道。
	release chan struct{}
	// entered 记录已收到的请求数。
	mu sync.Mutex
	// count 是已收到的请求数。
	count int
}

// newSlowUpstream 创建响应缓慢的上游。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - delay: [time.Duration] 响应延迟
//
// 返回说明：
//   - [*slowUpstream] 慢上游实例
func newSlowUpstream(t *testing.T, delay time.Duration) *slowUpstream {
	t.Helper()

	u := &slowUpstream{release: make(chan struct{})}
	u.server = httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			u.mu.Lock()
			u.count++
			u.mu.Unlock()
			time.Sleep(delay)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
		}))
	t.Cleanup(u.server.Close)
	return u
}

// received 返回已收到的请求数。
func (u *slowUpstream) received() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.count
}

// TestUpstreamConcurrencyLimit 验证并发超限时返回 503 而不是压垮上游。
//
// 说明：
//
//	这是并发上限的端到端验证：
//	上游处理很慢，第一个请求占住名额，
//	第二个请求因超过上限被拒。
//
//	IMPORTANT: 被拒的请求必须拿到明确的 503，
//	而不是 200 空响应——
//	否则调用方会把「被限流」误判成「调用成功」。
func TestUpstreamConcurrencyLimit(t *testing.T) {
	slow := newSlowUpstream(t, 300*time.Millisecond)

	rules := routing.Ruleset{
		Revision: "v1",
		Routes: []routing.Rule{
			{
				ModelSlug: "slow-model",
				Deployments: []routing.Deployment{
					{ProviderSlug: "p-slow", DeploymentName: "d1",
						Priority: 10, Weight: 1},
				},
			},
		},
	}
	h := newFallbackHandler(rules, []config.UpstreamConfig{
		{
			Name:          "up-slow",
			Target:        slow.server.URL,
			ProviderSlug:  "p-slow",
			MaxConcurrent: 1,
		},
	})

	// 第一个请求：占用唯一的名额，慢上游正在处理。
	firstDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"slow-model"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		firstDone <- rec.Code
	}()

	// 等第一个请求真正打到上游。
	time.Sleep(80 * time.Millisecond)

	// 第二个请求：并发已满，应被拒。
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"slow-model"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("并发超限时状态码应为 503，实际 %d", rec.Code)
	}
	// 响应体必须是可解析的错误 JSON，而不是空响应。
	body := rec.Body.String()
	if !strings.Contains(body, "upstream_concurrency_limit") {
		t.Errorf("响应体应包含并发超限错误码，实际：%q", body)
	}

	// 第一个请求应正常成功。
	select {
	case code := <-firstDone:
		if code != http.StatusOK {
			t.Errorf("第一个请求应成功，实际 %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("第一个请求超时未完成")
	}

	// 上游只应被访问 1 次——第二个请求根本没发出去。
	if n := slow.received(); n != 1 {
		t.Errorf("上游应只被访问 1 次，实际 %d 次", n)
	}
}

// TestUpstreamConcurrencyLimitReleasesSlot 验证名额在响应完成后被释放。
//
// 说明：
//
//	名额不释放的话，并发上限会随着请求累积越来越紧，
//	最终把所有请求都拒掉——
//	这是「限流器泄漏」类 bug 的典型表现。
func TestUpstreamConcurrencyLimitReleasesSlot(t *testing.T) {
	up := newFallbackUpstream(http.StatusOK)

	rules := routing.Ruleset{
		Revision: "v1",
		Routes: []routing.Rule{
			{
				ModelSlug: "quick-model",
				Deployments: []routing.Deployment{
					{ProviderSlug: "p-quick", DeploymentName: "d1",
						Priority: 10, Weight: 1},
				},
			},
		},
	}
	h := newFallbackHandler(rules, []config.UpstreamConfig{
		{
			Name:          "up-quick",
			Target:        up.server.URL,
			ProviderSlug:  "p-quick",
			MaxConcurrent: 1,
		},
	})

	// 顺序发 5 个请求，每个都必须成功——
	// 说明前一个的名额已被正确释放。
	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"quick-model"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 个请求应成功，实际 %d", i+1, rec.Code)
		}
	}
}
