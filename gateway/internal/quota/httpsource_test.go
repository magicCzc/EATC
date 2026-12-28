package quota

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// TestRemoteSourceFetchAndApply 验证规则源拉取并热更新注册表。
func TestRemoteSourceFetchAndApply(t *testing.T) {
	var requests int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requests, 1)
		// 服务令牌校验：令牌不对时拒绝，与控制面行为一致。
		if r.Header.Get("X-Eatc-Service-Token") != "tok-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"code": 0,
			"data": {
				"generated_at": "2026-12-23T00:00:00Z",
				"revision": "2026-12-23T00:00:00+08:00",
				"rules": [
					{
						"consumer": "auth:abc",
						"namespace": "1",
						"chain_limits": {
							"chat": [
								{"subject_id": "tenant:1", "limit": 1000},
								{"subject_id": "application:7", "limit": 500}
							]
						}
					}
				]
			}
		}`))
	}))
	defer srv.Close()

	path := writeRuleFile(t, "")
	reg, err := NewRegistry(path, testFallback(), discardLogger())
	if err != nil {
		t.Fatalf("加载注册表失败: %v", err)
	}
	defer reg.Close()

	src := NewRemoteSource(srv.URL, "tok-1", reg, discardLogger())
	if err := src.Fetch(context.Background()); err != nil {
		t.Fatalf("拉取规则失败: %v", err)
	}

	rule := reg.Resolve("auth:abc")
	if rule.Namespace != "1" {
		t.Fatalf("下发规则应生效, got=%s", rule.Namespace)
	}
	if len(rule.ChainLimits["chat"]) != 2 {
		t.Fatalf("链路桶应为 2 个, got=%d", len(rule.ChainLimits["chat"]))
	}
}

// TestRemoteSourceBadTokenKeepsOldSnapshot 验证拉取失败时旧快照保留。
func TestRemoteSourceBadTokenKeepsOldSnapshot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 服务令牌固定不对 → 401。
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	path := writeRuleFile(t, `
default:
  namespace: fallback-ns
  limit: 10
tenants:
  - consumer: "auth:abc"
    namespace: old-ns
    limit: 100
`)
	reg, err := NewRegistry(path, testFallback(), discardLogger())
	if err != nil {
		t.Fatalf("加载注册表失败: %v", err)
	}
	defer reg.Close()

	src := NewRemoteSource(srv.URL, "wrong-token", reg, discardLogger())
	if err := src.Fetch(context.Background()); err == nil {
		t.Fatalf("401 响应应返回错误")
	}

	// 旧快照必须保留：fail-safe，控制面抖动不能清空线上规则。
	rule := reg.Resolve("auth:abc")
	if rule.Namespace != "old-ns" {
		t.Fatalf("拉取失败后旧规则应保留, got=%s", rule.Namespace)
	}
}
