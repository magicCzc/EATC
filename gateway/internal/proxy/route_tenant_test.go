package proxy

// 本文件验证路由决策的租户维度隔离。
//
// 覆盖的核心不变量：
//   - 候选链按调用方租户过滤，别的租户的专属部署不可见；
//   - 「模型对本报租户不可见」与「模型压根没规则」能被区分开
//     （前者必须拒绝，后者才允许回退静态路由）；
//   - 能力参数随路由规则下发，取用路径可用。

import (
	"io"
	"log/slog"
	"testing"

	"github.com/magicCzc/EATC/gateway/internal/config"
	"github.com/magicCzc/EATC/gateway/internal/routing"
)

// newTenantRouteHandler 构造一个带路由表与两个上游的处理器。
//
// 参数说明：
//   - rules: [routing.Ruleset] 路由规则集
//
// 返回说明：
//   - [*Handler] 处理器实例
func newTenantRouteHandler(rules routing.Ruleset) *Handler {
	h := &Handler{
		cfg: &config.Config{
			Upstreams: []config.UpstreamConfig{
				{Name: "up-a", Target: "http://127.0.0.1:1", ProviderSlug: "p1"},
				{Name: "up-b", Target: "http://127.0.0.1:2", ProviderSlug: "p2"},
			},
		},
		// 丢弃日志输出：候选跳过会打 Warn 日志，测试里不需要。
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	table := routing.NewTable()
	table.Apply(&rules)
	h.routes = table
	return h
}

// TestResolveCandidatesFiltersByTenant 验证候选链按租户过滤。
func TestResolveCandidatesFiltersByTenant(t *testing.T) {
	h := newTenantRouteHandler(routing.Ruleset{
		Revision: "v1",
		Routes: []routing.Rule{
			{
				ModelSlug: "tenant-model",
				Deployments: []routing.Deployment{
					{ProviderSlug: "p1", DeploymentName: "global",
						Priority: 10, Weight: 1},
					{ProviderSlug: "p2", DeploymentName: "for-tenant-1",
						Priority: 20, Weight: 1, TenantID: 1},
				},
			},
		},
	})

	// 租户 1：可见全局部署 + 自己的专属部署。
	cands, blocked := h.resolveCandidates("tenant-model", 1)
	if blocked {
		t.Errorf("租户 1 对该模型有可见部署，不应被判定为越权")
	}
	if len(cands) != 2 {
		t.Fatalf("租户 1 应看到 2 个候选上游，实际 %d", len(cands))
	}

	// 租户 2：只可见全局部署，租户 1 的专属部署不可见。
	cands, blocked = h.resolveCandidates("tenant-model", 2)
	if blocked {
		t.Errorf("租户 2 仍有全局部署可见，不应被判定为越权")
	}
	if len(cands) != 1 {
		t.Fatalf("租户 2 应只看到 1 个全局候选上游，实际 %d", len(cands))
	}
	if cands[0].Name != "up-a" {
		t.Errorf("租户 2 可见的应是全局部署 up-a，实际 %s", cands[0].Name)
	}
}

// TestResolveCandidatesDetectsTenantBlocked 验证「模型存在但对本租户不可见」
// 能与「模型不存在」区分开。
//
// 说明：
//
//	这个区分很关键：
//	  - 模型不存在 → 可以回退静态路由（部署还没配好）；
//	  - 模型对本报租户不可见 → 必须拒绝，
//	    静默回退等于把越权藏起来。
func TestResolveCandidatesDetectsTenantBlocked(t *testing.T) {
	h := newTenantRouteHandler(routing.Ruleset{
		Revision: "v1",
		Routes: []routing.Rule{
			{
				ModelSlug: "tenant-1-only",
				Deployments: []routing.Deployment{
					{ProviderSlug: "p2", DeploymentName: "for-tenant-1",
						Priority: 10, Weight: 1, TenantID: 1},
				},
			},
		},
	})

	// 租户 2 访问租户 1 的专属模型 → 判定为越权。
	cands, blocked := h.resolveCandidates("tenant-1-only", 2)
	if !blocked {
		t.Errorf("租户 2 访问租户 1 专属模型应判定为越权")
	}
	if len(cands) != 0 {
		t.Errorf("越权时不应返回任何候选，实际 %d", len(cands))
	}

	// 模型压根没有规则 → 不是越权（允许回退静态路由）。
	cands, blocked = h.resolveCandidates("no-such-model", 2)
	if blocked {
		t.Errorf("模型不存在不应判定为越权")
	}
	if len(cands) != 0 {
		t.Errorf("模型不存在时不应返回候选，实际 %d", len(cands))
	}
}

// TestResolveCandidatesSkipsUnknownProvider 验证网关未配置的上游被跳过。
func TestResolveCandidatesSkipsUnknownProvider(t *testing.T) {
	h := newTenantRouteHandler(routing.Ruleset{
		Revision: "v1",
		Routes: []routing.Rule{
			{
				ModelSlug: "m",
				Deployments: []routing.Deployment{
					{ProviderSlug: "p-unknown", DeploymentName: "d",
						Priority: 10, Weight: 1},
					{ProviderSlug: "p1", DeploymentName: "d2",
						Priority: 20, Weight: 1},
				},
			},
		},
	})

	cands, blocked := h.resolveCandidates("m", 0)
	if blocked {
		t.Errorf("有可见部署时不应判定为越权")
	}
	if len(cands) != 1 {
		t.Fatalf("应只保留网关配置了的上游，实际 %d", len(cands))
	}
	if cands[0].Name != "up-a" {
		t.Errorf("候选上游不对，实际 %s", cands[0].Name)
	}
}

// TestModelCapabilitiesFromRouteTable 验证能力参数随路由规则取用。
func TestModelCapabilitiesFromRouteTable(t *testing.T) {
	h := newTenantRouteHandler(routing.Ruleset{
		Revision: "v1",
		Routes: []routing.Rule{
			{
				ModelSlug: "o3",
				Deployments: []routing.Deployment{
					{ProviderSlug: "p1", DeploymentName: "d1",
						Priority: 10, Weight: 1},
				},
				Capabilities: map[string]any{
					"output_token_param": "max_completion_tokens",
				},
			},
		},
	})

	caps := h.modelCapabilities("o3")
	if caps["output_token_param"] != "max_completion_tokens" {
		t.Errorf("能力参数取用不对：%+v", caps)
	}

	// 未注册模型返回空 map。
	if len(h.modelCapabilities("nonexistent")) != 0 {
		t.Error("未注册模型应返回空能力参数")
	}
}
