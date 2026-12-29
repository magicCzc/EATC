package store

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"
)

// TestCatalogCRUD 验证模型目录三层的增改删与 Fallback 参数落库。
func TestCatalogCRUD(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	// 建供应商。
	provider, err := db.CreateProvider(ctx,
		"test-prov-"+suffix, "测试供应商", "openai", "http://127.0.0.1:4000", "")
	if err != nil {
		t.Fatalf("创建供应商失败: %v", err)
	}
	if provider.ID <= 0 || provider.Status != "active" {
		t.Fatalf("供应商创建结果异常: %+v", provider)
	}

	// 建模型。
	model, err := db.CreateModel(ctx, "test-model-"+suffix, "测试模型", "chat", "", nil)
	if err != nil {
		t.Fatalf("创建模型失败: %v", err)
	}
	if model.ID <= 0 {
		t.Fatalf("模型 ID 异常: %+v", model)
	}

	// 建部署实例，priority 与 weight 必须原样落库——
	// 这两个字段是网关做 Fallback 排序与分流的唯一依据。
	deployment, err := db.CreateModelDeployment(ctx, model.ID, provider.ID,
		"test-dep-"+suffix, "gpt-4o-2024-08-06", 7, 2, 0)
	if err != nil {
		t.Fatalf("创建模型部署失败: %v", err)
	}
	if deployment.Priority != 7 || deployment.Weight != 2 {
		t.Fatalf("部署参数落库错误: priority=%d weight=%d",
			deployment.Priority, deployment.Weight)
	}

	// 改 priority / weight。
	updated, err := db.UpdateModelDeployment(ctx, deployment.ID,
		deployment.DeploymentName, deployment.UpstreamModel, 3, 5, "disabled", 0)
	if err != nil {
		t.Fatalf("更新模型部署失败: %v", err)
	}
	if updated.Priority != 3 || updated.Weight != 5 || updated.Status != "disabled" {
		t.Fatalf("部署更新结果异常: %+v", updated)
	}

	// 停用的模型不应出现在 active 列表之外的问题先不管，
	// 这里只验证删部署后可以删供应商。
	if err := db.DeleteModelDeployment(ctx, deployment.ID); err != nil {
		t.Fatalf("删除模型部署失败: %v", err)
	}
	if err := db.DeleteModel(ctx, model.ID); err != nil {
		t.Fatalf("删除模型失败: %v", err)
	}
	if err := db.DeleteProvider(ctx, provider.ID); err != nil {
		t.Fatalf("删除供应商失败: %v", err)
	}
}

// TestDeleteCatalogRowNotFound 验证重复删除返回 ErrNotFound。
//
// 说明：
//
//	删除不存在的行影响行数为 0，
//	如果直接返回 nil，调用方会误以为删除成功了。
func TestDeleteCatalogRowNotFound(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	err := db.DeleteModel(ctx, 999999999)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除不存在的模型应返回 ErrNotFound，实际: %v", err)
	}
}

// TestDeleteProviderWithDependency 验证有部署时删供应商返回 ErrHasReference。
//
// 说明：
//
//	model_deployments.provider_id 是 ON DELETE RESTRICT，
//	数据库会拒绝删除。这个错误属于业务约束，
//	必须能被上层映射成 409 而不是 500「服务内部错误」。
func TestDeleteProviderWithDependency(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)

	provider, err := db.CreateProvider(ctx,
		"dep-prov-"+suffix, "被依赖供应商", "openai", "", "")
	if err != nil {
		t.Fatalf("创建供应商失败: %v", err)
	}
	model, err := db.CreateModel(ctx, "dep-model-"+suffix, "被依赖模型", "chat", "", nil)
	if err != nil {
		t.Fatalf("创建模型失败: %v", err)
	}
	deployment, err := db.CreateModelDeployment(ctx, model.ID, provider.ID,
		"dep-"+suffix, "", 100, 1, 0)
	if err != nil {
		t.Fatalf("创建模型部署失败: %v", err)
	}

	// 供应商还有部署实例，删除必须失败且可识别。
	err = db.DeleteProvider(ctx, provider.ID)
	if !errors.Is(err, ErrHasReference) {
		t.Fatalf("删除有依赖的供应商应返回 ErrHasReference，实际: %v", err)
	}

	// 清理。
	if err := db.DeleteModelDeployment(ctx, deployment.ID); err != nil {
		t.Fatalf("清理模型部署失败: %v", err)
	}
	if err := db.DeleteModel(ctx, model.ID); err != nil {
		t.Fatalf("清理模型失败: %v", err)
	}
	if err := db.DeleteProvider(ctx, provider.ID); err != nil {
		t.Fatalf("清理供应商失败: %v", err)
	}
}
