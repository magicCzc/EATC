package store

// 本文件验证路由规则下发的两项新能力：
//   - 模型能力参数（models.capabilities）随规则下发；
//   - 部署实例的租户归属（model_deployments.tenant_id）随规则下发。
//
// 说明：
//
//	这两项都是「控制面配了、数据面拿不到」的老毛病延伸：
//	  - 没有能力参数，网关不知道该用 max_tokens 还是 max_completion_tokens，
//	    只能盲注或干脆不注入——输出上限形同虚设；
//	  - 没有租户维度，网关对所有租户返回同一份候选链，
//	    租户隔离在路由层根本不存在。

import (
	"context"
	"strconv"
	"testing"
	"time"
)

// TestModelCapabilitiesRoundTrip 验证能力参数的写入与读取。
//
// 覆盖内容：
//   - 创建模型时能力参数原样落库；
//   - ListModels 能读出能力参数；
//   - 更新模型时能力参数被覆盖；
//   - 未声明能力时归一化为空 map（不返回 nil）。
func TestModelCapabilitiesRoundTrip(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	model, err := db.CreateModel(ctx, "caps-model-"+suffix, "带能力参数的模型",
		"chat", "", map[string]any{
			"max_input_tokens":   128000,
			"max_output_tokens":  16384,
			"output_token_param": "max_completion_tokens",
			"supports_tools":     true,
		})
	if err != nil {
		t.Fatalf("创建模型失败: %v", err)
	}
	t.Cleanup(func() { _ = db.DeleteModel(ctx, model.ID) })

	if model.Capabilities["output_token_param"] != "max_completion_tokens" {
		t.Fatalf("创建后能力参数不对: %+v", model.Capabilities)
	}

	// ListModels 必须能读出能力参数。
	models, err := db.ListModels(ctx)
	if err != nil {
		t.Fatalf("查询模型列表失败: %v", err)
	}
	var found *Model
	for i := range models {
		if models[i].ID == model.ID {
			found = &models[i]
			break
		}
	}
	if found == nil {
		t.Fatal("模型列表中找不到刚创建的模型")
	}
	if found.Capabilities["max_output_tokens"] != float64(16384) {
		t.Fatalf("列表读取的能力参数不对: %+v", found.Capabilities)
	}

	// 更新能力参数。
	updated, err := db.UpdateModel(ctx, model.ID, "带能力参数的模型",
		"chat", "active", "", map[string]any{
			"output_token_param": "max_tokens",
		})
	if err != nil {
		t.Fatalf("更新模型失败: %v", err)
	}
	if updated.Capabilities["output_token_param"] != "max_tokens" {
		t.Fatalf("更新后能力参数不对: %+v", updated.Capabilities)
	}

	// 未声明能力时归一化为空 map。
	plain, err := db.CreateModel(ctx, "caps-plain-"+suffix, "无能力参数模型",
		"chat", "", nil)
	if err != nil {
		t.Fatalf("创建模型失败: %v", err)
	}
	t.Cleanup(func() { _ = db.DeleteModel(ctx, plain.ID) })
	if plain.Capabilities == nil {
		t.Error("未声明能力时应返回空 map 而非 nil")
	}
	if len(plain.Capabilities) != 0 {
		t.Errorf("未声明能力时应为空 map，实际: %+v", plain.Capabilities)
	}
}

// TestModelDeploymentTenantOwnership 验证部署实例的租户归属落库。
//
// 覆盖内容：
//   - 创建带租户归属的部署，tenant_id 原样落库；
//   - 更新时可改归属；
//   - 租户不存在时外键约束拒绝写入。
func TestModelDeploymentTenantOwnership(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	tenant, err := db.CreateTenant(ctx, "caps-tenant-"+suffix, "租户甲", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	provider, err := db.CreateProvider(ctx,
		"caps-prov-"+suffix, "能力测试供应商", "openai", "", "")
	if err != nil {
		t.Fatalf("创建供应商失败: %v", err)
	}
	model, err := db.CreateModel(ctx, "caps-dep-model-"+suffix, "部署测试模型",
		"chat", "", nil)
	if err != nil {
		t.Fatalf("创建模型失败: %v", err)
	}
	t.Cleanup(func() {
		_ = db.DeleteModel(ctx, model.ID)
		_ = db.DeleteProvider(ctx, provider.ID)
	})

	// 带租户归属创建部署。
	deployment, err := db.CreateModelDeployment(ctx, model.ID, provider.ID,
		"caps-dep-"+suffix, "gpt-4o", 10, 1, tenant.ID)
	if err != nil {
		t.Fatalf("创建模型部署失败: %v", err)
	}
	t.Cleanup(func() { _ = db.DeleteModelDeployment(ctx, deployment.ID) })
	if deployment.TenantID != tenant.ID {
		t.Fatalf("租户归属落库错误: 期望 %d，实际 %d", tenant.ID, deployment.TenantID)
	}

	// 更新时改归属为全局共享（0）。
	updated, err := db.UpdateModelDeployment(ctx, deployment.ID,
		deployment.DeploymentName, deployment.UpstreamModel, 10, 1, "active", 0)
	if err != nil {
		t.Fatalf("更新模型部署失败: %v", err)
	}
	if updated.TenantID != 0 {
		t.Fatalf("改为全局共享后 tenant_id 应为 0，实际 %d", updated.TenantID)
	}

	// 不存在的租户必须被外键约束拒绝——
	// 否则会挂出一个指向虚空的租户归属，路由时静默失效。
	if _, err := db.CreateModelDeployment(ctx, model.ID, provider.ID,
		"caps-bad-"+suffix, "gpt-4o", 10, 1, 999999999); err == nil {
		t.Error("挂到不存在的租户应被外键约束拒绝")
	}
}

// TestBuildRouteRulesCarriesCapabilitiesAndTenant 验证路由规则下发这两项数据。
func TestBuildRouteRulesCarriesCapabilitiesAndTenant(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	tenant, err := db.CreateTenant(ctx, "rules-tenant-"+suffix, "租户乙", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	provider, err := db.CreateProvider(ctx,
		"rules-prov-"+suffix, "规则测试供应商", "openai", "", "")
	if err != nil {
		t.Fatalf("创建供应商失败: %v", err)
	}
	model, err := db.CreateModel(ctx, "rules-model-"+suffix, "规则测试模型",
		"chat", "", map[string]any{
			"output_token_param": "max_completion_tokens",
			"max_output_tokens":  32768,
		})
	if err != nil {
		t.Fatalf("创建模型失败: %v", err)
	}
	t.Cleanup(func() {
		_ = db.DeleteModel(ctx, model.ID)
		_ = db.DeleteProvider(ctx, provider.ID)
	})

	global, err := db.CreateModelDeployment(ctx, model.ID, provider.ID,
		"rules-global-"+suffix, "gpt-4o", 10, 1, 0)
	if err != nil {
		t.Fatalf("创建全局部署失败: %v", err)
	}
	t.Cleanup(func() { _ = db.DeleteModelDeployment(ctx, global.ID) })

	scoped, err := db.CreateModelDeployment(ctx, model.ID, provider.ID,
		"rules-scoped-"+suffix, "gpt-4o", 20, 1, tenant.ID)
	if err != nil {
		t.Fatalf("创建租户专属部署失败: %v", err)
	}
	t.Cleanup(func() { _ = db.DeleteModelDeployment(ctx, scoped.ID) })

	ruleset, err := db.BuildRouteRules(ctx)
	if err != nil {
		t.Fatalf("装配路由规则失败: %v", err)
	}

	var rule *RouteRule
	for i := range ruleset.Routes {
		if ruleset.Routes[i].ModelSlug == model.Slug {
			rule = &ruleset.Routes[i]
			break
		}
	}
	if rule == nil {
		t.Fatalf("规则集中找不到模型 %s", model.Slug)
	}

	// 能力参数必须随规则下发。
	if rule.Capabilities["output_token_param"] != "max_completion_tokens" {
		t.Errorf("规则中能力参数不对: %+v", rule.Capabilities)
	}
	if rule.Capabilities["max_output_tokens"] != float64(32768) {
		t.Errorf("规则中能力参数数值不对: %+v", rule.Capabilities)
	}

	// 部署的租户归属必须随规则下发。
	var sawGlobal, sawScoped bool
	for _, d := range rule.Deployments {
		switch d.TenantID {
		case 0:
			sawGlobal = true
		case tenant.ID:
			sawScoped = true
		default:
			t.Errorf("规则中出现意外的租户归属: %d", d.TenantID)
		}
	}
	if !sawGlobal {
		t.Error("规则中缺少全局共享部署")
	}
	if !sawScoped {
		t.Error("规则中缺少租户专属部署")
	}
}
