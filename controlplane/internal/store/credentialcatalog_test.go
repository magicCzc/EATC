package store

// 本文件测试凭证目录装配与凭证轮换。
//
// 覆盖的不变量：
//   - 目录只含 active 且未过期的凭证；
//   - 目录中的 consumer 键与额度规则同源（"auth:" + key_hash）；
//   - 吊销后凭证从目录中消失；
//   - 轮换后旧凭证失效、新凭证生效，且事务保证不会留下中间态。

import (
	"context"
	"testing"
	"time"
)

// newCatalogTestTenant 创建一个用于凭证目录测试的企业与应用。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - db: [*DB] 数据库句柄
//   - tag: [string] 标识串，用于区分同一次运行里的不同企业
//
// 返回说明：
//   - [int64] 企业 ID
//   - [int64] 应用 ID
//
// 说明：
//
//	测试结束删除企业，凭证随外键级联一起清理。
func newCatalogTestTenant(
	t *testing.T,
	db *DB,
	tag string,
) (int64, int64) {
	t.Helper()
	ctx := context.Background()

	slug := "it-cred-" + tag + "-" + time.Now().Format("20060102150405.000000000")
	tenant, err := db.CreateTenant(ctx, slug, "凭证目录测试企业", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.pool.Exec(ctx, "DELETE FROM tenants WHERE id = $1", tenant.ID)
	})

	rootDep, err := db.CreateDepartment(ctx, tenant.ID, 0, slug+"-root", "根部门")
	if err != nil {
		t.Fatalf("创建根部门失败: %v", err)
	}
	project, err := db.CreateProject(ctx, tenant.ID, rootDep.ID,
		slug+"-proj", "凭证目录测试项目", "")
	if err != nil {
		t.Fatalf("创建项目失败: %v", err)
	}
	app, err := db.CreateApplication(ctx, tenant.ID, project.ID,
		slug+"-app", "凭证目录测试应用", "")
	if err != nil {
		t.Fatalf("创建应用失败: %v", err)
	}
	return tenant.ID, app.ID
}

// TestCredentialCatalogOnlyActive 验证目录只含生效凭证。
//
// 说明：
//
//	已吊销与已过期的凭证都不应出现在目录里——
//	数据面据此判定「这个凭证现在还有效」。
func TestCredentialCatalogOnlyActive(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	tenantID, appID := newCatalogTestTenant(t, db, "active")

	// 生效凭证。
	activeCred, activePlain, err := db.IssueCredential(
		ctx, tenantID, appID, "生效凭证", nil)
	if err != nil {
		t.Fatalf("签发生效凭证失败: %v", err)
	}

	// 已过期凭证。
	past := time.Now().Add(-time.Hour)
	expiredCred, _, err := db.IssueCredential(
		ctx, tenantID, appID, "过期凭证", &past)
	if err != nil {
		t.Fatalf("签发过期凭证失败: %v", err)
	}

	// 已吊销凭证。
	revokedCred, revokedPlain, err := db.IssueCredential(
		ctx, tenantID, appID, "吊销凭证", nil)
	if err != nil {
		t.Fatalf("签发待吊销凭证失败: %v", err)
	}
	if err := db.RevokeCredential(ctx, tenantID, revokedCred.ID); err != nil {
		t.Fatalf("吊销凭证失败: %v", err)
	}

	catalog, err := db.BuildCredentialCatalog(ctx)
	if err != nil {
		t.Fatalf("装配凭证目录失败: %v", err)
	}

	// 目录里应能查到生效凭证。
	found := false
	for _, e := range catalog.Entries {
		if e.CredentialID == activeCred.ID {
			found = true
			// IMPORTANT: consumer 键必须与额度规则同源，
			// 否则网关算出的标识与目录对不上，鉴权会静默全失败。
			want := "auth:" + consumerHash("Bearer "+activePlain)
			if e.Consumer != want {
				t.Errorf("consumer 键与额度规则不同源：期望 %s，实际 %s", want, e.Consumer)
			}
			if e.TenantID != tenantID || e.ApplicationID != appID {
				t.Errorf("凭证归属不对：%+v", e)
			}
		}
		// 已过期与已吊销的凭证都不该出现。
		if e.CredentialID == expiredCred.ID {
			t.Error("过期凭证不应出现在目录中")
		}
		if e.CredentialID == revokedCred.ID {
			t.Error("已吊销凭证不应出现在目录中")
		}
		// 吊销凭证的哈希不得残留在目录中。
		if e.Consumer == "auth:"+consumerHash("Bearer "+revokedPlain) {
			t.Error("已吊销凭证的哈希仍出现在目录中")
		}
	}
	if !found {
		t.Error("生效凭证未出现在目录中")
	}
}

// TestRotateCredential 验证轮换后旧凭证失效、新凭证生效。
func TestRotateCredential(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	tenantID, appID := newCatalogTestTenant(t, db, "rotate")

	oldCred, oldPlain, err := db.IssueCredential(
		ctx, tenantID, appID, "轮换前凭证", nil)
	if err != nil {
		t.Fatalf("签发凭证失败: %v", err)
	}

	newCred, newPlain, err := db.RotateCredential(
		ctx, tenantID, oldCred.ID, "轮换后凭证", nil)
	if err != nil {
		t.Fatalf("轮换凭证失败: %v", err)
	}

	if newCred.ID == oldCred.ID {
		t.Error("轮换后应生成新的凭证记录")
	}
	if newPlain == oldPlain {
		t.Error("轮换后明文应与旧明文不同")
	}
	if newCred.TenantID != tenantID || newCred.ApplicationID != appID {
		t.Errorf("轮换后凭证归属漂移：%+v", newCred)
	}
	if newCred.Name != "轮换后凭证" {
		t.Errorf("轮换后凭证名不对：期望 轮换后凭证，实际 %s", newCred.Name)
	}

	// 目录里应只剩新凭证。
	catalog, err := db.BuildCredentialCatalog(ctx)
	if err != nil {
		t.Fatalf("装配凭证目录失败: %v", err)
	}
	hasNew := false
	for _, e := range catalog.Entries {
		if e.CredentialID == oldCred.ID {
			t.Error("旧凭证不应出现在轮换后的目录中")
		}
		if e.CredentialID == newCred.ID {
			hasNew = true
		}
	}
	if !hasNew {
		t.Error("新凭证未出现在目录中")
	}

	// 旧明文不再能解析出凭证。
	if _, _, err := db.ResolveConsumerByHash(
		ctx, consumerHash("Bearer "+oldPlain)); err == nil {
		t.Error("轮换后旧凭证仍可被解析")
	}
	// 新明文可以。
	if _, _, err := db.ResolveConsumerByHash(
		ctx, consumerHash("Bearer "+newPlain)); err != nil {
		t.Errorf("轮换后新凭证无法被解析: %v", err)
	}
}

// TestRotateCredentialNotFound 验证轮换不存在的凭证返回明确错误。
func TestRotateCredentialNotFound(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	_, _, err := db.RotateCredential(ctx, 0, 999999999, "不存在", nil)
	if err == nil {
		t.Fatal("轮换不存在的凭证应返回错误")
	}
}
