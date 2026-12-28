package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestUserAndMembershipLifecycle 验证用户、角色、成员关系与权限查询闭环。
//
// 覆盖内容：
//   - 创建用户与查询
//   - 用户名唯一约束冲突返回 ErrConflict
//   - 绑定成员关系
//   - 重复绑定返回 ErrConflict
//   - 按租户查询权限码（多角色取并集）
//   - 移除成员关系
func TestUserAndMembershipLifecycle(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	slug := "it-user-" + time.Now().Format("20060102150405.000000000")
	tenant, err := db.CreateTenant(ctx, slug, "用户集成测试企业", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}

	// 1. 内置角色必须由 0006 迁移种入。
	adminRole, err := db.GetRoleBySlug(ctx, "platform_admin")
	if err != nil {
		t.Fatalf("查询 platform_admin 角色失败: %v", err)
	}
	if !adminRole.IsBuiltin {
		t.Fatal("platform_admin 应标记为内置角色")
	}

	viewerRole, err := db.GetRoleBySlug(ctx, "tenant_viewer")
	if err != nil {
		t.Fatalf("查询 tenant_viewer 角色失败: %v", err)
	}

	// 2. 创建用户。
	username := "it-user-" + time.Now().Format("20060102150405.000000000")
	user, err := db.CreateUser(ctx, username, "$argon2id$fake$hash", "", "集成测试用户")
	if err != nil {
		t.Fatalf("创建用户失败: %v", err)
	}
	if user.Status != "active" {
		t.Fatalf("新用户状态应为 active, 实际 %s", user.Status)
	}

	// 3. 用户名重复应返回 ErrConflict。
	if _, err := db.CreateUser(ctx, username, "$argon2id$fake$hash", "", "重复用户"); !errors.Is(err, ErrConflict) {
		t.Fatalf("重复用户名应返回 ErrConflict, 实际 %v", err)
	}

	// 4. 按用户名查回，密码哈希必须一致。
	fetched, hash, err := db.GetUserByUsername(ctx, username)
	if err != nil {
		t.Fatalf("按用户名查询失败: %v", err)
	}
	if hash != "$argon2id$fake$hash" {
		t.Fatalf("密码哈希不匹配: %s", hash)
	}
	if fetched.ID != user.ID {
		t.Fatalf("用户 ID 不匹配: 期望 %d, 实际 %d", user.ID, fetched.ID)
	}

	// 5. 绑定成员关系：平台管理员 + 只读观察者。
	if _, err := db.AddMembership(ctx, user.ID, tenant.ID, adminRole.ID); err != nil {
		t.Fatalf("绑定平台管理员角色失败: %v", err)
	}
	if _, err := db.AddMembership(ctx, user.ID, tenant.ID, viewerRole.ID); err != nil {
		t.Fatalf("绑定只读角色失败: %v", err)
	}

	// 6. 重复绑定同一角色应返回 ErrConflict。
	if _, err := db.AddMembership(ctx, user.ID, tenant.ID, viewerRole.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("重复绑定应返回 ErrConflict, 实际 %v", err)
	}

	// 6.1 平台级成员关系（tenant_id = NULL）：重复绑定也必须被拒绝。
	// 说明：PostgreSQL 的 UNIQUE 约束对 NULL 不生效，
	// 平台级关系必须由存储层显式查重，否则会插入多条。
	if _, err := db.AddMembership(ctx, user.ID, 0, adminRole.ID); err != nil {
		t.Fatalf("绑定平台级成员关系失败: %v", err)
	}
	if _, err := db.AddMembership(ctx, user.ID, 0, adminRole.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("重复绑定平台级关系应返回 ErrConflict, 实际 %v", err)
	}

	// 7. 查询权限：应包含两个角色的权限并集，且去重。
	perms, err := db.ListUserPermissions(ctx, user.ID, tenant.ID)
	if err != nil {
		t.Fatalf("查询用户权限失败: %v", err)
	}
	permSet := make(map[string]bool, len(perms))
	for _, p := range perms {
		permSet[p] = true
	}
	for _, want := range []string{
		"org:tenant:read", "org:department:write", "audit:read", "system:admin",
	} {
		if !permSet[want] {
			t.Fatalf("权限集合缺少 %s, 实际: %v", want, perms)
		}
	}

	// 7.1 平台级权限查询：只返回平台级角色绑定的权限。
	// 说明：tenant_id=0 时语义是「只查平台级」，不是「查全部」。
	platformPerms, err := db.ListUserPermissions(ctx, user.ID, 0)
	if err != nil {
		t.Fatalf("查询平台级权限失败: %v", err)
	}
	platformSet := make(map[string]bool, len(platformPerms))
	for _, p := range platformPerms {
		platformSet[p] = true
	}
	if !platformSet["system:admin"] {
		t.Fatalf("平台级权限应包含 system:admin, 实际: %v", platformPerms)
	}
	// tenant_viewer 的独有权限只有只读那批，
	// 而 platform_admin 含全部权限，两者有重叠——
	// 所以改用「租户级才有」的判据：把用户只在企业A下绑的
	// 一个自定义角色排除，只验证 platform_admin 的权限不含租户独有项。
	// 这里用一个明确的租户级独有角色来验证。
	tenantOnlyRole, err := db.GetRoleBySlug(ctx, "tenant_admin")
	if err != nil {
		t.Fatalf("查询 tenant_admin 角色失败: %v", err)
	}
	if _, err := db.AddMembership(ctx, user.ID, tenant.ID, tenantOnlyRole.ID); err != nil {
		t.Fatalf("绑定租户管理员角色失败: %v", err)
	}
	// tenant_admin 独有 org:member:write（platform_admin 也有），
	// 用权限码集合差集来判定：租户级角色不额外增加权限即说明隔离生效。
	beforeCount := len(platformPerms)
	afterPerms, err := db.ListUserPermissions(ctx, user.ID, 0)
	if err != nil {
		t.Fatalf("再次查询平台级权限失败: %v", err)
	}
	if len(afterPerms) != beforeCount {
		t.Fatalf("租户级角色不应影响平台级权限集合, 前=%d 后=%d",
			beforeCount, len(afterPerms))
	}

	// 8. 跨租户查询权限应为空（租户边界）。
	// 说明：用「纯租户级用户」验证才有区分度——
	// 平台管理员持全部权限，跨租户也能看到，是设计预期。
	otherTenant, err := db.CreateTenant(ctx, slug+"-other", "另一个企业", "")
	if err != nil {
		t.Fatalf("创建另一个企业失败: %v", err)
	}
	pureTenantUser, err := db.CreateUser(ctx, username+"-pure",
		"$argon2id$fake$hash", "", "纯租户级用户")
	if err != nil {
		t.Fatalf("创建纯租户级用户失败: %v", err)
	}
	if _, err := db.AddMembership(ctx, pureTenantUser.ID,
		tenant.ID, viewerRole.ID); err != nil {
		t.Fatalf("绑定只读角色失败: %v", err)
	}
	otherPerms, err := db.ListUserPermissions(ctx, pureTenantUser.ID, otherTenant.ID)
	if err != nil {
		t.Fatalf("查询跨租户权限失败: %v", err)
	}
	if len(otherPerms) != 0 {
		t.Fatalf("纯租户级用户跨租户权限应为空, 实际: %v", otherPerms)
	}

	// 9. 成员关系列表。
	// 说明：membership 是「用户-租户-角色」三元组，
	// 同一用户绑了 3 个角色就有 3 条记录，
	// 加上纯租户级用户（1 个角色）共 4 条。
	members, err := db.ListTenantMembers(ctx, tenant.ID)
	if err != nil {
		t.Fatalf("查询租户成员失败: %v", err)
	}
	if len(members) != 4 {
		t.Fatalf("租户成员关系数应为 4, 实际 %d", len(members))
	}
	found := false
	for _, m := range members {
		if m.Username == username {
			found = true
		}
	}
	if !found {
		t.Fatalf("成员列表中未找到用户 %s", username)
	}

	// 同一用户的多个角色应按角色标识去重可见。
	roleSlugs := make(map[string]bool, len(members))
	for _, m := range members {
		roleSlugs[m.RoleSlug] = true
	}
	if !roleSlugs["platform_admin"] || !roleSlugs["tenant_viewer"] {
		t.Fatalf("成员角色不完整: %v", roleSlugs)
	}

	// 10. 移除成员关系。
	if err := db.RemoveMembership(ctx, user.ID, tenant.ID, viewerRole.ID); err != nil {
		t.Fatalf("移除成员关系失败: %v", err)
	}
	// 重复移除应返回 ErrNotFound。
	if err := db.RemoveMembership(ctx, user.ID, tenant.ID, viewerRole.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复移除应返回 ErrNotFound, 实际 %v", err)
	}

	// 10.1 平台级成员关系也能移除。
	if err := db.RemoveMembership(ctx, user.ID, 0, adminRole.ID); err != nil {
		t.Fatalf("移除平台级成员关系失败: %v", err)
	}

	// 11. 角色与权限点列表。
	roles, err := db.ListRoles(ctx)
	if err != nil {
		t.Fatalf("查询角色列表失败: %v", err)
	}
	if len(roles) < 3 {
		t.Fatalf("内置角色至少 3 个, 实际 %d", len(roles))
	}
	permsAll, err := db.ListPermissions(ctx)
	if err != nil {
		t.Fatalf("查询权限点失败: %v", err)
	}
	if len(permsAll) < 20 {
		t.Fatalf("权限点至少 20 个, 实际 %d", len(permsAll))
	}
}

// TestUpdateLastLoginAt 验证最后登录时间更新。
func TestUpdateLastLoginAt(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	username := "it-login-" + time.Now().Format("20060102150405.000000000")
	user, err := db.CreateUser(ctx, username, "$argon2id$fake$hash", "", "")
	if err != nil {
		t.Fatalf("创建用户失败: %v", err)
	}

	if err := db.TouchUserLogin(ctx, user.ID); err != nil {
		t.Fatalf("更新登录时间失败: %v", err)
	}

	fetched, err := db.GetUserByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("查询用户失败: %v", err)
	}
	if fetched.LastLoginAt == nil {
		t.Fatal("最后登录时间应已被更新")
	}
}

// TestGetTenantBySlug 验证按短名查企业。
func TestGetTenantBySlug(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	slug := "it-slug-" + time.Now().Format("20060102150405.000000000")
	created, err := db.CreateTenant(ctx, slug, "短名查询测试", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}

	fetched, err := db.GetTenantBySlug(ctx, slug)
	if err != nil {
		t.Fatalf("按短名查询企业失败: %v", err)
	}
	if fetched.ID != created.ID {
		t.Fatalf("企业 ID 不匹配: 期望 %d, 实际 %d", created.ID, fetched.ID)
	}

	// 不存在的短名应返回 ErrNotFound。
	if _, err := db.GetTenantBySlug(ctx, slug+"-missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的短名应返回 ErrNotFound, 实际 %v", err)
	}
}
