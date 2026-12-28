package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestResolveRequestID_沿用客户端ID 验证客户端传入的请求 ID 被沿用。
//
// 说明：客户端传同一个 id 走多次，是端到端关联（对账、链路追踪）的基础，
// 必须保证不被服务端改写。
func TestResolveRequestID_沿用客户端ID(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Header.Set(HeaderRequestID, "req_client_abc123")

	got := resolveRequestID(r)
	if got != "req_client_abc123" {
		t.Fatalf("期望沿用客户端请求 ID，实际=%q", got)
	}
}

// TestResolveRequestID_缺失时自生成 验证未传 ID 时服务端自行生成。
func TestResolveRequestID_缺失时自生成(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	got := resolveRequestID(r)
	if got == "" {
		t.Fatal("期望生成请求 ID，实际为空")
	}
	if !strings.HasPrefix(got, "req_") {
		t.Fatalf("期望以 req_ 开头，实际=%q", got)
	}
}

// TestResolveRequestID_超长截断 验证超长 ID 被截断，防止撑爆下游 key 空间。
func TestResolveRequestID_超长截断(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	longID := strings.Repeat("a", maxIDLength+100)
	r.Header.Set(HeaderRequestID, longID)

	got := resolveRequestID(r)
	if len(got) != maxIDLength {
		t.Fatalf("期望截断到 %d 字符，实际长度=%d", maxIDLength, len(got))
	}
}

// TestResolveRequestID_控制字符清洗 验证控制字符被替换，避免破坏日志与 key。
func TestResolveRequestID_控制字符清洗(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Header.Set(HeaderRequestID, "req_bad\x00\x1fid")

	got := resolveRequestID(r)
	if strings.ContainsAny(got, "\x00\x1f") {
		t.Fatalf("期望控制字符被清洗，实际=%q", got)
	}
}

// TestAttemptID_每次唯一 验证每次请求的 attempt_id 都不同。
//
// 这是防「重试放大超卖」的基础：若 attempt_id 重复，
// 第二次上游尝试会命中额度幂等检查而不扣额度，但上游照样真实消耗。
func TestAttemptID_每次唯一(t *testing.T) {
	const rounds = 1000
	seen := make(map[string]struct{}, rounds)

	for i := 0; i < rounds; i++ {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ids := resolveRequestIDs(r)
		if _, dup := seen[ids.AttemptID]; dup {
			t.Fatalf("attempt_id 重复: %q（第 %d 次）", ids.AttemptID, i)
		}
		seen[ids.AttemptID] = struct{}{}
	}
}

// TestAttemptID_并发唯一 验证并发场景下 attempt_id 仍唯一。
//
// 计数器是原子操作，但这条测试能防止将来有人改成非原子实现。
func TestAttemptID_并发唯一(t *testing.T) {
	const workers = 16
	const perWorker = 100

	var mu sync.Mutex
	seen := make(map[string]struct{}, workers*perWorker)
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				ids := resolveRequestIDs(r)
				mu.Lock()
				seen[ids.AttemptID] = struct{}{}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if len(seen) != workers*perWorker {
		t.Fatalf("期望 %d 个唯一 attempt_id，实际=%d", workers*perWorker, len(seen))
	}
}

// TestRequestID_跨尝试稳定 验证同一逻辑请求的所有尝试共享 request_id。
//
// 这是额度幂等与观测关联的分工基础：request_id 稳定，attempt_id 变化。
func TestRequestID_跨尝试稳定(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Header.Set(HeaderRequestID, "req_stable_001")

	first := resolveRequestIDs(r)
	second := resolveRequestIDs(r)

	if first.RequestID != second.RequestID {
		t.Fatalf("同一请求的 request_id 应稳定，实际=%q vs %q", first.RequestID, second.RequestID)
	}
	if first.AttemptID == second.AttemptID {
		t.Fatalf("同一请求的两次尝试 attempt_id 应不同，实际都是 %q", first.AttemptID)
	}
}

// TestIdempotencyKey_绑定消费方 验证额度幂等键与消费方绑定。
//
// 防伪造超卖的关键：若幂等键只用 request_id，恶意客户端重复提交
// 同一个 id 就能反复获得免费额度。
func TestIdempotencyKey_绑定消费方(t *testing.T) {
	r1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r1.Header.Set("Authorization", "Bearer tenant-a-key")
	r1.Header.Set(HeaderRequestID, "req_same_id")

	r2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r2.Header.Set("Authorization", "Bearer tenant-b-key")
	r2.Header.Set(HeaderRequestID, "req_same_id")

	ids1 := resolveRequestIDs(r1)
	ids2 := resolveRequestIDs(r2)

	if ids1.IdempotencyKey == ids2.IdempotencyKey {
		t.Fatalf("不同消费方不应产生相同幂等键，实际都是 %q", ids1.IdempotencyKey)
	}
	if !strings.Contains(ids1.IdempotencyKey, idempotencySeparator) {
		t.Fatalf("幂等键应包含分隔符，实际=%q", ids1.IdempotencyKey)
	}
}

// TestConsumer_凭证脱敏 验证凭证不明文出现在消费方标识里。
func TestConsumer_凭证脱敏(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Header.Set("Authorization", "Bearer super-secret-token-value")

	got := resolveConsumer(r)
	if strings.Contains(got, "super-secret-token-value") {
		t.Fatalf("消费方标识不应包含明文凭证，实际=%q", got)
	}
	if !strings.HasPrefix(got, "auth:") {
		t.Fatalf("期望以 auth: 开头，实际=%q", got)
	}
}

// TestConsumer_凭证稳定 验证同一凭证每次得到相同消费方标识。
//
// 若不稳定，限流分桶会失效（每次都变成新桶，等于不限流）。
func TestConsumer_凭证稳定(t *testing.T) {
	r1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r1.Header.Set("Authorization", "Bearer stable-key")
	r2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r2.Header.Set("Authorization", "Bearer stable-key")

	if resolveConsumer(r1) != resolveConsumer(r2) {
		t.Fatal("同一凭证应得到相同消费方标识")
	}
}

// TestConsumer_回落客户端IP 验证无凭证时回落到客户端 IP。
func TestConsumer_回落客户端IP(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.RemoteAddr = "192.168.1.100:54321"

	got := resolveConsumer(r)
	if !strings.HasPrefix(got, "ip:192.168.1.100") {
		t.Fatalf("期望回落到客户端 IP，实际=%q", got)
	}
}
