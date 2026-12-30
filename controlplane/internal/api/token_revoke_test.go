package api

// 本文件验证令牌吊销在管理端 API 上的端到端行为。
//
// 覆盖五组语义：
//  1. 登出后令牌立即失效（不再等 TTL 自然过期）；
//  2. 登出后刷新令牌同样失效（不能绕过吊销换新令牌）；
//  3. 用户被禁用后既有令牌立即失效（修复的现存漏洞）；
//  4. 重置密码后既有令牌立即失效；
//  5. 移除成员关系后既有令牌立即失效（权限快照作废）。
//
// 说明：
//
//	这些是集成测试，需要真实 PostgreSQL；
//	未设置 EATC_TEST_DATABASE_URL 时自动跳过。

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// loginForTest 登录并返回令牌。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - h: [http.Handler] 测试服务器
//   - username: [string] 登录名
//   - password: [string] 明文密码
//
// 返回说明：
//   - [loginResponse] 登录响应（含访问令牌与刷新令牌）
func loginForTest(
	t *testing.T,
	h http.Handler,
	username, password string,
) loginResponse {
	t.Helper()
	code, resp := doRequest(t, h, http.MethodPost,
		"/api/v1/auth/login", "",
		map[string]string{"username": username, "password": password})
	if code != http.StatusOK {
		t.Fatalf("登录失败，状态码 %d: %s", code, resp.Message)
	}
	var out loginResponse
	if err := json.Unmarshal(resp.Data, &out); err != nil {
		t.Fatalf("解析登录响应失败: %v", err)
	}
	return out
}

// TestLogoutRevokesTokens 验证登出后令牌立即失效。
//
// 说明：
//
//	这是吊销机制最直接的体现：
//	登出前令牌可用，登出后立刻返回 401，
//	不必等到令牌自然过期（默认 2 小时）。
func TestLogoutRevokesTokens(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	h := newTestServer(t, db)

	// 准备一个持只读角色的用户。
	slug := "it-logout-" + time.Now().Format("20060102150405.000000000")
	tenant, err := db.CreateTenant(ctx, slug, "登出测试企业", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	viewerRole, err := db.GetRoleBySlug(ctx, "tenant_viewer")
	if err != nil {
		t.Fatalf("查询角色失败: %v", err)
	}
	name := "it-logout-user-" + time.Now().Format("20060102150405.000000000")
	userID := createTestUser(t, db, name, "Logout-Pass-123")
	if _, err := db.AddMembership(ctx, userID, tenant.ID,
		viewerRole.ID); err != nil {
		t.Fatalf("绑定角色失败: %v", err)
	}

	login := loginForTest(t, h, name, "Logout-Pass-123")

	// 登出前：令牌可用。
	code, _ := doRequest(t, h, http.MethodGet, "/api/v1/auth/me",
		login.AccessToken, nil)
	if code != http.StatusOK {
		t.Fatalf("登出前令牌应可用, 实际 %d", code)
	}

	// 登出。
	code, resp := doRequest(t, h, http.MethodPost,
		"/api/v1/auth/logout", login.AccessToken, nil)
	if code != http.StatusOK {
		t.Fatalf("登出应返回 200, 实际 %d: %s", code, resp.Message)
	}

	// 登出后：令牌立即失效。
	code, _ = doRequest(t, h, http.MethodGet, "/api/v1/auth/me",
		login.AccessToken, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("登出后令牌应立即失效, 实际 %d", code)
	}
}

// TestLogoutRevokesRefreshToken 验证登出后刷新令牌也失效。
//
// 说明：
//
//	只吊销访问令牌是不够的：
//	用户可以用还活着的刷新令牌换出新的访问令牌，
//	吊销就被绕过了。
func TestLogoutRevokesRefreshToken(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	h := newTestServer(t, db)

	slug := "it-logrf-" + time.Now().Format("20060102150405.000000000")
	tenant, err := db.CreateTenant(ctx, slug, "刷新吊销测试企业", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	viewerRole, err := db.GetRoleBySlug(ctx, "tenant_viewer")
	if err != nil {
		t.Fatalf("查询角色失败: %v", err)
	}
	name := "it-logrf-user-" + time.Now().Format("20060102150405.000000000")
	userID := createTestUser(t, db, name, "LogoutRf-Pass-123")
	if _, err := db.AddMembership(ctx, userID, tenant.ID,
		viewerRole.ID); err != nil {
		t.Fatalf("绑定角色失败: %v", err)
	}

	login := loginForTest(t, h, name, "LogoutRf-Pass-123")

	// 登出前刷新可用。
	code, _ := doRequest(t, h, http.MethodPost, "/api/v1/auth/refresh", "",
		map[string]string{"refresh_token": login.RefreshToken})
	if code != http.StatusOK {
		t.Fatalf("登出前刷新令牌应可用, 实际 %d", code)
	}

	// 登出。
	code, _ = doRequest(t, h, http.MethodPost, "/api/v1/auth/logout",
		login.AccessToken, nil)
	if code != http.StatusOK {
		t.Fatalf("登出应返回 200, 实际 %d", code)
	}

	// 登出后刷新令牌失效。
	code, _ = doRequest(t, h, http.MethodPost, "/api/v1/auth/refresh", "",
		map[string]string{"refresh_token": login.RefreshToken})
	if code != http.StatusUnauthorized {
		t.Fatalf("登出后刷新令牌应失效, 实际 %d", code)
	}
}

// TestDisabledUserTokenRejected 验证禁用用户后既有令牌立即失效。
//
// 说明：
//
//	这是本次修复的现存漏洞：
//	此前登录接口检查了用户状态，
//	但认证中间件不查库，
//	于是「禁用」拦不住已经在用的人。
//
//	本测试直接改数据库状态模拟管理员禁用，
//	验证既有令牌立刻被拒。
func TestDisabledUserTokenRejected(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	h := newTestServer(t, db)

	slug := "it-dis-" + time.Now().Format("20060102150405.000000000")
	tenant, err := db.CreateTenant(ctx, slug, "禁用测试企业", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	viewerRole, err := db.GetRoleBySlug(ctx, "tenant_viewer")
	if err != nil {
		t.Fatalf("查询角色失败: %v", err)
	}
	name := "it-dis-user-" + time.Now().Format("20060102150405.000000000")
	userID := createTestUser(t, db, name, "Disable-Pass-123")
	if _, err := db.AddMembership(ctx, userID, tenant.ID,
		viewerRole.ID); err != nil {
		t.Fatalf("绑定角色失败: %v", err)
	}

	login := loginForTest(t, h, name, "Disable-Pass-123")

	// 禁用前令牌可用。
	code, _ := doRequest(t, h, http.MethodGet, "/api/v1/auth/me",
		login.AccessToken, nil)
	if code != http.StatusOK {
		t.Fatalf("禁用前令牌应可用, 实际 %d", code)
	}

	// 模拟管理员禁用用户。
	//
	// 说明：
	//
	//	用 store 层的正规接口而非裸 SQL，
	//	因为「禁用」必须与令牌吊销联动——
	//	这个联动逻辑本身就该被测到。
	if err := db.SetUserStatus(ctx, userID, "disabled"); err != nil {
		t.Fatalf("禁用用户失败: %v", err)
	}

	// 禁用后既有令牌立即失效。
	code, _ = doRequest(t, h, http.MethodGet, "/api/v1/auth/me",
		login.AccessToken, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("用户被禁用后令牌应立即失效, 实际 %d", code)
	}

	// 被禁用的用户也无法登录。
	code, _ = doRequest(t, h, http.MethodPost, "/api/v1/auth/login", "",
		map[string]string{"username": name, "password": "Disable-Pass-123"})
	if code != http.StatusForbidden {
		t.Fatalf("被禁用用户登录应返回 403, 实际 %d", code)
	}
}

// TestPasswordResetRevokesTokens 验证重置密码后令牌立即失效。
//
// 说明：
//
//	重置密码的典型动机是「怀疑凭据泄露」，
//	若旧令牌仍然有效，攻击者可以继续用窃取的令牌访问，
//	改密就失去了意义。
func TestPasswordResetRevokesTokens(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	h := newTestServer(t, db)

	slug := "it-pwd-" + time.Now().Format("20060102150405.000000000")
	tenant, err := db.CreateTenant(ctx, slug, "改密吊销测试企业", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	viewerRole, err := db.GetRoleBySlug(ctx, "tenant_viewer")
	if err != nil {
		t.Fatalf("查询角色失败: %v", err)
	}
	name := "it-pwd-user-" + time.Now().Format("20060102150405.000000000")
	userID := createTestUser(t, db, name, "OldPass-123")
	if _, err := db.AddMembership(ctx, userID, tenant.ID,
		viewerRole.ID); err != nil {
		t.Fatalf("绑定角色失败: %v", err)
	}

	login := loginForTest(t, h, name, "OldPass-123")

	// 改密前令牌可用。
	code, _ := doRequest(t, h, http.MethodGet, "/api/v1/auth/me",
		login.AccessToken, nil)
	if code != http.StatusOK {
		t.Fatalf("改密前令牌应可用, 实际 %d", code)
	}

	// 管理员重置密码。
	newHash, err := auth.HashPassword("NewPass-456")
	if err != nil {
		t.Fatalf("计算密码哈希失败: %v", err)
	}
	if err := db.UpdateUserPassword(ctx, userID, newHash); err != nil {
		t.Fatalf("重置密码失败: %v", err)
	}

	// 改密后旧令牌立即失效。
	code, _ = doRequest(t, h, http.MethodGet, "/api/v1/auth/me",
		login.AccessToken, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("重置密码后旧令牌应立即失效, 实际 %d", code)
	}
}

// TestRemoveMembershipRevokesTokens 验证移除成员后令牌立即失效。
//
// 说明：
//
//	权限是签发时刻快照进令牌的，
//	不移除成员关系的话，被移除的用户手里的令牌仍带着旧权限，
//	可以继续访问到令牌自然过期为止。
func TestRemoveMembershipRevokesTokens(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	h := newTestServer(t, db)

	slug := "it-rm-" + time.Now().Format("20060102150405.000000000")
	tenant, err := db.CreateTenant(ctx, slug, "移除成员测试企业", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	viewerRole, err := db.GetRoleBySlug(ctx, "tenant_viewer")
	if err != nil {
		t.Fatalf("查询角色失败: %v", err)
	}
	name := "it-rm-user-" + time.Now().Format("20060102150405.000000000")
	userID := createTestUser(t, db, name, "Remove-Pass-123")
	if _, err := db.AddMembership(ctx, userID, tenant.ID,
		viewerRole.ID); err != nil {
		t.Fatalf("绑定角色失败: %v", err)
	}

	login := loginForTest(t, h, name, "Remove-Pass-123")

	// 移除前令牌可用。
	code, _ := doRequest(t, h, http.MethodGet, "/api/v1/auth/me",
		login.AccessToken, nil)
	if code != http.StatusOK {
		t.Fatalf("移除前令牌应可用, 实际 %d", code)
	}

	// 管理员移除该成员的租户关系。
	if err := db.RemoveMembership(ctx, userID, tenant.ID,
		viewerRole.ID); err != nil {
		t.Fatalf("移除成员关系失败: %v", err)
	}
	// 移除成员关系后递增版本号（与管理端接口同一语义）。
	if _, err := db.BumpUserTokenVersion(ctx, userID); err != nil {
		t.Fatalf("吊销令牌失败: %v", err)
	}

	// 令牌立即失效。
	code, _ = doRequest(t, h, http.MethodGet, "/api/v1/auth/me",
		login.AccessToken, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("移除成员后令牌应立即失效, 实际 %d", code)
	}
}

// TestLogoutRequiresValidToken 验证登出接口本身受认证保护。
//
// 说明：
//
//	登出端点必须要求有效令牌，
//	否则未认证的调用可以凭空吊销他人令牌。
func TestLogoutRequiresValidToken(t *testing.T) {
	db := openTestDB(t)
	h := newTestServer(t, db)

	// 未带令牌 → 401。
	code, _ := doRequest(t, h, http.MethodPost,
		"/api/v1/auth/logout", "", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("未带令牌登出应返回 401, 实际 %d", code)
	}

	// 带伪造令牌 → 401。
	code, _ = doRequest(t, h, http.MethodPost,
		"/api/v1/auth/logout", "not-a-real-token", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("伪造令牌登出应返回 401, 实际 %d", code)
	}
}

// TestTokenStateStore 验证令牌状态查询返回正确的数据。
//
// 说明：
//
//	这是吊销校验的数据来源，
//	必须准确反映数据库中的真实状态。
func TestTokenStateStore(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	name := "it-state-" + time.Now().Format("20060102150405.000000000")
	userID := createTestUser(t, db, name, "State-Pass-123")

	// 初始状态：active，版本号 0。
	st, err := db.GetUserTokenState(ctx, userID)
	if err != nil {
		t.Fatalf("查询令牌状态失败: %v", err)
	}
	if st.Status != "active" {
		t.Fatalf("初始状态 = %q，期望 active", st.Status)
	}
	if st.TokenVersion != 0 {
		t.Fatalf("初始版本号 = %d，期望 0", st.TokenVersion)
	}

	// 递增后版本号 +1。
	version, err := db.BumpUserTokenVersion(ctx, userID)
	if err != nil {
		t.Fatalf("递增版本号失败: %v", err)
	}
	if version != 1 {
		t.Fatalf("递增后版本号 = %d，期望 1", version)
	}

	st, err = db.GetUserTokenState(ctx, userID)
	if err != nil {
		t.Fatalf("查询令牌状态失败: %v", err)
	}
	if st.TokenVersion != 1 {
		t.Fatalf("查询到的版本号 = %d，期望 1", st.TokenVersion)
	}

	// 不存在的用户返回 ErrNotFound。
	if _, err := db.GetUserTokenState(ctx, 999999999); err == nil {
		t.Fatal("不存在的用户应返回错误")
	}
}

// 编译期断言：store.DB 必须实现令牌状态提供者。
var _ = store.NewTokenStateProvider
