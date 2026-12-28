package agentguard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestBlocklistApplyAndLookup 验证名单应用后能按 (租户, slug) 命中。
//
// 使用示例：
//   表 := NewTable()
//   表.Apply(&Blocklist{Entries: []Entry{{TenantID: 1, Slug: "planner"}}})
//   _, ok := 表.Lookup(1, "planner") // ok 为 true
func TestBlocklistApplyAndLookup(t *testing.T) {
	table := NewTable()
	table.Apply(&Blocklist{
		Revision: "rev-1",
		Entries: []Entry{
			{TenantID: 1, Slug: "planner", AgentID: 10, Name: "规划助手"},
		},
	})

	entry, ok := table.Lookup(1, "planner")
	if !ok {
		t.Fatalf("期望命中禁用条目，实际未命中")
	}
	if entry.AgentID != 10 {
		t.Errorf("期望 agent_id=10，实际=%d", entry.AgentID)
	}
	if table.Size() != 1 {
		t.Errorf("期望熔断条目数=1，实际=%d", table.Size())
	}
}

// TestBlocklistCrossTenantIsolation 验证跨租户同名智能体不被误杀。
//
// 这是熔断匹配键设计的核心断言：
// A 企业禁用 slug='planner'，B 企业同名智能体必须仍然放行。
//
// 使用示例：
//   表.Apply(&Blocklist{Entries: []Entry{{TenantID: 1, Slug: "planner"}}})
//   _, ok := 表.Lookup(2, "planner") // ok 必须为 false
func TestBlocklistCrossTenantIsolation(t *testing.T) {
	table := NewTable()
	table.Apply(&Blocklist{
		Entries: []Entry{{TenantID: 1, Slug: "planner"}},
	})

	if _, ok := table.Lookup(2, "planner"); ok {
		t.Fatalf("跨租户同名智能体被误杀：租户 2 的 planner 不应命中租户 1 的禁用记录")
	}
	if _, ok := table.Lookup(1, "planner"); !ok {
		t.Fatalf("本租户智能体应命中禁用记录")
	}
}

// TestBlocklistReplaceRemovesRevoked 验证重新启用后条目从名单消失。
//
// 说明：名单是整体替换而非增量合并，
// 智能体被重新启用后必须立刻从名单里消失。
func TestBlocklistReplaceRemovesRevoked(t *testing.T) {
	table := NewTable()
	table.Apply(&Blocklist{
		Entries: []Entry{{TenantID: 1, Slug: "planner"}},
	})
	// 重新启用 → 名单变空
	table.Apply(&Blocklist{Entries: []Entry{}})

	if _, ok := table.Lookup(1, "planner"); ok {
		t.Fatalf("期望重新启用后不再命中，实际仍命中")
	}
	if table.Size() != 0 {
		t.Errorf("期望熔断条目数=0，实际=%d", table.Size())
	}
}

// TestVerifierAllowWhenNoAgentDeclared 验证未声明智能体身份时放行。
//
// 说明：不是所有调用都来自智能体，普通 SDK 调用不带这个头，
// 不该被智能体治理规则误伤。
func TestVerifierAllowWhenNoAgentDeclared(t *testing.T) {
	table := NewTable()
	table.Apply(&Blocklist{Entries: []Entry{{TenantID: 1, Slug: "planner"}}})
	verifier := NewVerifier(table, false)

	result := verifier.Verify(1, "   ")
	if !result.Allowed {
		t.Fatalf("未声明智能体身份时应当放行，实际拒绝（reason=%s）", result.Reason)
	}
}

// TestVerifierBlockDisabled 验证命中禁用名单时拒绝。
func TestVerifierBlockDisabled(t *testing.T) {
	table := NewTable()
	table.Apply(&Blocklist{
		Entries: []Entry{{TenantID: 1, Slug: "planner", AgentID: 7}},
	})
	verifier := NewVerifier(table, false)

	result := verifier.Verify(1, "planner")
	if result.Allowed {
		t.Fatalf("命中禁用名单时应当拒绝，实际放行")
	}
	if result.Reason != "agent_disabled" {
		t.Errorf("期望 reason=agent_disabled，实际=%s", result.Reason)
	}
	if result.Entry.AgentID != 7 {
		t.Errorf("期望回带 agent_id=7，实际=%d", result.Entry.AgentID)
	}
}

// TestVerifierFailCloseWhenNeverLoaded 验证名单从未加载过时按 fail-close 拒绝。
//
// 说明：名单不可用时放行等于把熔断能力洞开，
// 被禁用的智能体会在控制面故障期间畅通无阻。
func TestVerifierFailCloseWhenNeverLoaded(t *testing.T) {
	verifier := NewVerifier(NewTable(), false)

	result := verifier.Verify(1, "planner")
	if result.Allowed {
		t.Fatalf("名单不可用且 fail_open=false 时应当拒绝，实际放行")
	}
	if result.Reason != "blocklist_unavailable" {
		t.Errorf("期望 reason=blocklist_unavailable，实际=%s", result.Reason)
	}
}

// TestVerifierFailOpenWhenNeverLoaded 验证 fail_open=true 时名单不可用放行。
func TestVerifierFailOpenWhenNeverLoaded(t *testing.T) {
	verifier := NewVerifier(NewTable(), true)

	result := verifier.Verify(1, "planner")
	if !result.Allowed {
		t.Fatalf("fail_open=true 时名单不可用应当放行，实际拒绝（reason=%s）", result.Reason)
	}
}

// TestVerifierAllowWhenTenantUnknown 验证租户未解析时放行。
//
// 说明：宁可漏熔断一次，也不能因为拿不到租户就把全部智能体流量打死。
func TestVerifierAllowWhenTenantUnknown(t *testing.T) {
	table := NewTable()
	table.Apply(&Blocklist{Entries: []Entry{{TenantID: 1, Slug: "planner"}}})
	verifier := NewVerifier(table, false)

	result := verifier.Verify(0, "planner")
	if !result.Allowed {
		t.Fatalf("租户未解析时应当放行，实际拒绝（reason=%s）", result.Reason)
	}
}

// TestSanitizeSlug 验证标识清洗：截断超长、剔除控制字符、保留正常字符。
func TestSanitizeSlug(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		expected string
	}{
		{"常规标识", "planner", "planner"},
		{"首尾空白", "  planner  ", "planner"},
		{"空串", "   ", ""},
		{
			"超长截断",
			strings.Repeat("a", 200),
			strings.Repeat("a", maxAgentSlugLength),
		},
		{
			// 控制字符被替换成下划线，避免污染日志与指标标签。
			"控制字符替换",
			"planner\n\x00",
			"planner__",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := SanitizeSlug(c.input); got != c.expected {
				t.Errorf("期望 %q，实际 %q", c.expected, got)
			}
		})
	}
}

// TestSourceFetch 验证能从控制面拉取并应用名单。
func TestSourceFetch(t *testing.T) {
	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Eatc-Service-Token") != "test-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"generated_at": time.Now().Format(time.RFC3339),
					"revision":     "rev-9",
					"entries": []map[string]any{
						{"tenant_id": 3, "slug": "writer", "agent_id": 42, "name": "写作助手"},
					},
				},
			})
		}),
	)
	defer server.Close()

	table := NewTable()
	source := NewSource(server.URL, "test-token", table, nil)

	if err := source.Fetch(context.Background()); err != nil {
		t.Fatalf("拉取禁用名单失败: %v", err)
	}
	entry, ok := table.Lookup(3, "writer")
	if !ok {
		t.Fatalf("期望命中 writer，实际未命中")
	}
	if entry.AgentID != 42 {
		t.Errorf("期望 agent_id=42，实际=%d", entry.AgentID)
	}
	if table.Revision() != "rev-9" {
		t.Errorf("期望 revision=rev-9，实际=%s", table.Revision())
	}
}

// TestSourceFetchFailure 验证拉取失败时保留旧快照。
//
// 说明：这是 fail-safe 语义——控制面短暂不可用不应导致已生效的熔断失效。
func TestSourceFetchFailure(t *testing.T) {
	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}),
	)
	defer server.Close()

	table := NewTable()
	table.Apply(&Blocklist{
		Revision: "rev-old",
		Entries:  []Entry{{TenantID: 1, Slug: "planner"}},
	})
	source := NewSource(server.URL, "test-token", table, nil)

	if err := source.Fetch(context.Background()); err == nil {
		t.Fatalf("期望拉取失败返回错误，实际无错误")
	}
	// 旧快照必须还在
	if _, ok := table.Lookup(1, "planner"); !ok {
		t.Fatalf("拉取失败后旧快照丢失，熔断被意外解除")
	}
	if table.Revision() != "rev-old" {
		t.Errorf("期望 revision 保持 rev-old，实际=%s", table.Revision())
	}
}
