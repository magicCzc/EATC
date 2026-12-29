package api

// 本文件测试模型目录接口的新字段：
//   - capabilities（模型能力参数）能通过接口写入并读回；
//   - tenant_id（部署的租户归属）能通过接口写入并读回。
//
// 说明：
//
//	这两项此前连接口都没有——
//	控制面只能改「名字、类型、优先级、权重」这类展示性元数据，
//	改完对数据面毫无影响。

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// catalogTestFixture 是模型目录接口测试所需的整套夹具。
type catalogTestFixture struct {
	// server 是测试用处理器。
	server http.Handler
	// tenantID 是测试企业 ID。
	tenantID int64
	// token 是具备模型写权限的访问令牌。
	token string
}

// newCatalogFixture 搭建模型目录接口测试夹具。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - db: [*store.DB] 数据库句柄
//
// 返回说明：
//   - [*catalogTestFixture] 测试夹具
func newCatalogFixture(
	t *testing.T,
	db *store.DB,
) *catalogTestFixture {
	t.Helper()
	ctx := context.Background()

	slug := "it-catapi-" + time.Now().Format("20060102150405.000000000")
	tenant, err := db.CreateTenant(ctx, slug, "模型目录测试企业", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool().Exec(context.Background(),
			"DELETE FROM tenants WHERE id = $1", tenant.ID)
	})

	// NOTE: 用 tenant_admin 角色，迁移里已绑定 model:write 权限。
	adminRole, err := db.GetRoleBySlug(ctx, "tenant_admin")
	if err != nil {
		t.Fatalf("查询 tenant_admin 角色失败: %v", err)
	}
	userName := "it-catuser-" + time.Now().Format("20060102150405.000000000")
	userID := createTestUser(t, db, userName, "Cat-Pass-123")
	if _, err := db.AddMembership(ctx, userID, tenant.ID, adminRole.ID); err != nil {
		t.Fatalf("绑定角色失败: %v", err)
	}

	h := newTestServer(t, db)
	code, resp := doRequest(t, h, http.MethodPost, "/api/v1/auth/login", "",
		map[string]string{"username": userName, "password": "Cat-Pass-123"})
	if code != http.StatusOK {
		t.Fatalf("登录应返回 200, 实际 %d, 内容: %s", code, resp.Message)
	}
	var login loginResponse
	if err := json.Unmarshal(resp.Data, &login); err != nil {
		t.Fatalf("解析登录响应失败: %v", err)
	}

	return &catalogTestFixture{
		server:   h,
		tenantID: tenant.ID,
		token:    login.AccessToken,
	}
}

// TestModelCapabilitiesThroughAPI 验证能力参数经接口写入并读回。
func TestModelCapabilitiesThroughAPI(t *testing.T) {
	db := openTestDB(t)
	fx := newCatalogFixture(t, db)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	// 创建带能力参数的模型。
	code, resp := doRequest(t, fx.server, http.MethodPost, "/api/v1/models",
		fx.token, map[string]any{
			"slug":       "api-caps-" + suffix,
			"name":       "带能力参数的模型",
			"model_type": "chat",
			"capabilities": map[string]any{
				"max_output_tokens":  16384,
				"output_token_param": "max_completion_tokens",
				"supports_tools":     true,
			},
		})
	if code != http.StatusOK {
		t.Fatalf("创建模型应返回 200, 实际 %d, 内容: %s", code, resp.Message)
	}

	var created struct {
		ID           int64          `json:"id"`
		Capabilities map[string]any `json:"capabilities"`
	}
	if err := json.Unmarshal(resp.Data, &created); err != nil {
		t.Fatalf("解析创建响应失败: %v", err)
	}
	if created.Capabilities["output_token_param"] != "max_completion_tokens" {
		t.Fatalf("创建响应中的能力参数不对: %+v", created.Capabilities)
	}

	// 列表接口必须能读出能力参数。
	code, resp = doRequest(t, fx.server, http.MethodGet, "/api/v1/models",
		fx.token, nil)
	if code != http.StatusOK {
		t.Fatalf("查询模型列表应返回 200, 实际 %d", code)
	}
	var listed []struct {
		ID           int64          `json:"id"`
		Capabilities map[string]any `json:"capabilities"`
	}
	if err := json.Unmarshal(resp.Data, &listed); err != nil {
		t.Fatalf("解析列表响应失败: %v", err)
	}
	var found bool
	for _, m := range listed {
		if m.ID != created.ID {
			continue
		}
		found = true
		if m.Capabilities["max_output_tokens"] != float64(16384) {
			t.Errorf("列表中的能力参数不对: %+v", m.Capabilities)
		}
	}
	if !found {
		t.Fatal("模型列表中找不到刚创建的模型")
	}
}

// TestDeploymentTenantThroughAPI 验证部署的租户归属经接口写入并读回。
func TestDeploymentTenantThroughAPI(t *testing.T) {
	db := openTestDB(t)
	fx := newCatalogFixture(t, db)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	// 准备供应商与模型。
	code, resp := doRequest(t, fx.server, http.MethodPost, "/api/v1/providers",
		fx.token, map[string]any{
			"slug":          "api-prov-" + suffix,
			"name":          "模型目录测试供应商",
			"provider_type": "openai",
			"base_url":      "http://127.0.0.1:4000",
		})
	if code != http.StatusOK {
		t.Fatalf("创建供应商应返回 200, 实际 %d, 内容: %s", code, resp.Message)
	}
	var provider struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(resp.Data, &provider); err != nil {
		t.Fatalf("解析供应商响应失败: %v", err)
	}

	code, resp = doRequest(t, fx.server, http.MethodPost, "/api/v1/models",
		fx.token, map[string]any{
			"slug":       "api-model-" + suffix,
			"name":       "模型目录测试模型",
			"model_type": "chat",
		})
	if code != http.StatusOK {
		t.Fatalf("创建模型应返回 200, 实际 %d, 内容: %s", code, resp.Message)
	}
	var model struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(resp.Data, &model); err != nil {
		t.Fatalf("解析模型响应失败: %v", err)
	}

	// 创建归属该租户的部署。
	code, resp = doRequest(t, fx.server, http.MethodPost,
		"/api/v1/models/"+strconv.FormatInt(model.ID, 10)+"/deployments",
		fx.token, map[string]any{
			"deployment_name": "api-dep-" + suffix,
			"provider_id":     provider.ID,
			"upstream_model":  "gpt-4o",
			"priority":        10,
			"weight":          1,
			"tenant_id":       fx.tenantID,
		})
	if code != http.StatusOK {
		t.Fatalf("创建部署应返回 200, 实际 %d, 内容: %s", code, resp.Message)
	}
	var deployment struct {
		ID       int64 `json:"id"`
		TenantID int64 `json:"tenant_id"`
	}
	if err := json.Unmarshal(resp.Data, &deployment); err != nil {
		t.Fatalf("解析部署响应失败: %v", err)
	}
	if deployment.TenantID != fx.tenantID {
		t.Fatalf("部署租户归属不对: 期望 %d，实际 %d",
			fx.tenantID, deployment.TenantID)
	}

	// 查询部署列表必须带出租户归属。
	code, resp = doRequest(t, fx.server, http.MethodGet,
		"/api/v1/models/"+strconv.FormatInt(model.ID, 10)+"/deployments",
		fx.token, nil)
	if code != http.StatusOK {
		t.Fatalf("查询部署列表应返回 200, 实际 %d", code)
	}
	var listedDeps []struct {
		ID       int64 `json:"id"`
		TenantID int64 `json:"tenant_id"`
	}
	if err := json.Unmarshal(resp.Data, &listedDeps); err != nil {
		t.Fatalf("解析部署列表失败: %v", err)
	}
	var found bool
	for _, d := range listedDeps {
		if d.ID != deployment.ID {
			continue
		}
		found = true
		if d.TenantID != fx.tenantID {
			t.Errorf("部署列表中的租户归属不对: 期望 %d，实际 %d",
				fx.tenantID, d.TenantID)
		}
	}
	if !found {
		t.Fatal("部署列表中找不到刚创建的部署")
	}

	// 引用不存在的租户必须被拒绝（外键约束）。
	code, _ = doRequest(t, fx.server, http.MethodPost,
		"/api/v1/models/"+strconv.FormatInt(model.ID, 10)+"/deployments",
		fx.token, map[string]any{
			"deployment_name": "api-dep-bad-" + suffix,
			"provider_id":     provider.ID,
			"upstream_model":  "gpt-4o",
			"priority":        20,
			"weight":          1,
			"tenant_id":       999999999,
		})
	if code == http.StatusOK {
		t.Error("挂到不存在的租户应返回错误")
	}
}

// TestCatalogWriteRequiresAuth 验证模型写接口的认证闸门。
//
// 说明：
//
//	能力参数与租户归属是路由隔离的关键输入，
//	写接口不能对未认证请求开放。
func TestCatalogWriteRequiresAuth(t *testing.T) {
	db := openTestDB(t)
	fx := newCatalogFixture(t, db)

	code, _ := doRequest(t, fx.server, http.MethodPost, "/api/v1/models", "",
		map[string]any{"slug": "noauth-model", "name": "未认证模型"})
	if code != http.StatusUnauthorized {
		t.Errorf("未认证创建模型应返回 401, 实际 %d", code)
	}
}
