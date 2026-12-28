package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/store"
	"github.com/magicCzc/EATC/controlplane/migrations"
)

// testSecret 是测试用令牌签名密钥。
const testSecret = "0123456789abcdef0123456789abcdef"

// testDSN 返回集成测试用的数据库连接串。
func testDSN() string {
	return os.Getenv("EATC_TEST_DATABASE_URL")
}

// openTestDB 建立集成测试用的数据库连接并执行迁移。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//
// 返回说明：
//   - [*store.DB] 数据库句柄
func openTestDB(t *testing.T) *store.DB {
	t.Helper()
	dsn := testDSN()
	if dsn == "" {
		t.Skip("未设置 EATC_TEST_DATABASE_URL，跳过集成测试")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := store.Open(ctx, dsn, 5, 1, 10*time.Second)
	if err != nil {
		t.Fatalf("连接数据库失败: %v", err)
	}
	t.Cleanup(db.Close)

	migrator, err := store.NewMigrator(db, migrations.FS)
	if err != nil {
		t.Fatalf("加载迁移脚本失败: %v", err)
	}
	if _, err := migrator.Up(ctx); err != nil {
		t.Fatalf("执行迁移失败: %v", err)
	}
	return db
}

// newTestServer 创建一个带认证的测试服务器。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - db: [*store.DB] 数据库句柄
//
// 返回说明：
//   - [http.Handler] 测试用处理器
func newTestServer(t *testing.T, db *store.DB) http.Handler {
	t.Helper()
	tm, err := auth.NewTokenManager(testSecret, time.Hour, 24*time.Hour, "eatc-test")
	if err != nil {
		t.Fatalf("创建令牌管理器失败: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewServer(db, log, nil, tm).Handler()
}

// apiResponse 是管理端 API 的统一响应结构。
type apiResponse struct {
	// Code 是业务错误码，0 表示成功。
	Code int `json:"code"`
	// Message 是提示信息。
	Message string `json:"message"`
	// Data 是业务数据。
	Data json.RawMessage `json:"data"`
	// RequestID 是请求 ID。
	RequestID string `json:"request_id"`
}

// doRequest 发起一次测试请求。
//
// 参数说明：
//   - h: [http.Handler] 处理器
//   - method: [string] HTTP 方法
//   - path: [string] 请求路径
//   - token: [string] 访问令牌，空表示不带
//   - body: [any] 请求体，nil 表示不带
//
// 返回说明：
//   - [int] HTTP 状态码
//   - [*apiResponse] 解析后的响应
func doRequest(
	t *testing.T,
	h http.Handler,
	method, path, token string,
	body any,
) (int, *apiResponse) {
	t.Helper()

	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求体失败: %v", err)
		}
		reader = bytes.NewReader(raw)
	}

	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	resp := &apiResponse{}
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), resp); err != nil {
			t.Fatalf("解析响应失败: %v, 原始: %s", err, rec.Body.String())
		}
	}
	return rec.Code, resp
}

// createTestUser 创建一个测试用户并返回其 ID。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - db: [*store.DB] 数据库句柄
//   - username: [string] 登录名
//   - password: [string] 明文密码
//
// 返回说明：
//   - [int64] 用户 ID
func createTestUser(
	t *testing.T,
	db *store.DB,
	username, password string,
) int64 {
	t.Helper()
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatalf("计算密码哈希失败: %v", err)
	}
	u, err := db.CreateUser(context.Background(), username, hash, "", "")
	if err != nil {
		t.Fatalf("创建用户失败: %v", err)
	}
	return u.ID
}

// TestAuthFlowAndRBAC 验证登录认证与 RBAC 授权的完整链路。
//
// 覆盖内容：
//   - 未带令牌访问管理接口返回 401
//   - 错误密码登录返回 401
//   - 正确密码登录成功并签发令牌
//   - 令牌可访问 /auth/me
//   - 权限不足返回 403
//   - 跨租户访问返回 403
//   - 刷新令牌可换取新的访问令牌
//   - 访问令牌不能当刷新令牌用
func TestAuthFlowAndRBAC(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	h := newTestServer(t, db)

	// 准备两个企业与两个用户。
	slug := "it-auth-" + time.Now().Format("20060102150405.000000000")
	tenantA, err := db.CreateTenant(ctx, slug+"-a", "企业A", "")
	if err != nil {
		t.Fatalf("创建企业A失败: %v", err)
	}
	tenantB, err := db.CreateTenant(ctx, slug+"-b", "企业B", "")
	if err != nil {
		t.Fatalf("创建企业B失败: %v", err)
	}

	adminRole, err := db.GetRoleBySlug(ctx, "platform_admin")
	if err != nil {
		t.Fatalf("查询 platform_admin 角色失败: %v", err)
	}
	viewerRole, err := db.GetRoleBySlug(ctx, "tenant_viewer")
	if err != nil {
		t.Fatalf("查询 tenant_viewer 角色失败: %v", err)
	}

	// 管理员：平台级身份（tenant_id = NULL），持 platform_admin。
	// 说明：平台管理员必须是平台级成员关系，
	// 否则登录时会被限制在某个租户内，失去跨租户能力。
	adminName := "it-admin-" + time.Now().Format("20060102150405.000000000")
	adminID := createTestUser(t, db, adminName, "Admin-Pass-123")
	if _, err := db.AddMembership(ctx, adminID, 0, adminRole.ID); err != nil {
		t.Fatalf("绑定平台管理员角色失败: %v", err)
	}

	// 只读用户：属于企业B，持有 tenant_viewer。
	viewerName := "it-viewer-" + time.Now().Format("20060102150405.000000000")
	viewerID := createTestUser(t, db, viewerName, "Viewer-Pass-123")
	if _, err := db.AddMembership(ctx, viewerID, tenantB.ID, viewerRole.ID); err != nil {
		t.Fatalf("绑定只读角色失败: %v", err)
	}

	// 1. 未带令牌 → 401。
	code, resp := doRequest(t, h, http.MethodGet,
		"/api/v1/tenants", "", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("未带令牌应返回 401, 实际 %d", code)
	}
	if resp.Code != CodeUnauthorized {
		t.Fatalf("错误码应为 %d, 实际 %d", CodeUnauthorized, resp.Code)
	}

	// 2. 错误密码 → 401。
	code, _ = doRequest(t, h, http.MethodPost, "/api/v1/auth/login", "",
		map[string]string{"username": adminName, "password": "wrong-password"})
	if code != http.StatusUnauthorized {
		t.Fatalf("错误密码应返回 401, 实际 %d", code)
	}

	// 3. 用户不存在 → 同样 401（不泄露用户是否存在）。
	code, _ = doRequest(t, h, http.MethodPost, "/api/v1/auth/login", "",
		map[string]string{"username": "no-such-user-xyz", "password": "whatever"})
	if code != http.StatusUnauthorized {
		t.Fatalf("用户不存在应返回 401, 实际 %d", code)
	}

	// 4. 正确密码登录 → 200，拿到令牌。
	code, resp = doRequest(t, h, http.MethodPost, "/api/v1/auth/login", "",
		map[string]string{"username": adminName, "password": "Admin-Pass-123"})
	if code != http.StatusOK {
		t.Fatalf("正确密码应返回 200, 实际 %d, 内容: %s", code, resp.Message)
	}

	var login loginResponse
	if err := json.Unmarshal(resp.Data, &login); err != nil {
		t.Fatalf("解析登录响应失败: %v", err)
	}
	if login.AccessToken == "" || login.RefreshToken == "" {
		t.Fatal("登录响应应包含访问令牌与刷新令牌")
	}
	if login.TokenType != "Bearer" {
		t.Fatalf("令牌类型应为 Bearer, 实际 %s", login.TokenType)
	}

	// 5. 用令牌访问 /auth/me → 200。
	code, resp = doRequest(t, h, http.MethodGet, "/api/v1/auth/me",
		login.AccessToken, nil)
	if code != http.StatusOK {
		t.Fatalf("带令牌访问应返回 200, 实际 %d", code)
	}

	// 6. 用管理员令牌创建企业 → 200（platform_admin 持 org:tenant:write）。
	code, resp = doRequest(t, h, http.MethodPost, "/api/v1/tenants",
		login.AccessToken, map[string]string{
			"slug": slug + "-created", "name": "管理员创建的企业",
		})
	if code != http.StatusOK {
		t.Fatalf("管理员创建企业应返回 200, 实际 %d, 内容: %s",
			code, resp.Message)
	}

	// 7. 只读用户登录。
	code, resp = doRequest(t, h, http.MethodPost, "/api/v1/auth/login", "",
		map[string]string{"username": viewerName, "password": "Viewer-Pass-123"})
	if code != http.StatusOK {
		t.Fatalf("只读用户登录应返回 200, 实际 %d, 内容: %s",
			code, resp.Message)
	}
	var viewerLogin loginResponse
	if err := json.Unmarshal(resp.Data, &viewerLogin); err != nil {
		t.Fatalf("解析登录响应失败: %v", err)
	}
	if viewerLogin.TenantID != tenantB.ID {
		t.Fatalf("只读用户租户上下文应为企业B(%d), 实际 %d",
			tenantB.ID, viewerLogin.TenantID)
	}

	// 8. 只读用户创建企业 → 403（缺 org:tenant:write 权限）。
	code, resp = doRequest(t, h, http.MethodPost, "/api/v1/tenants",
		viewerLogin.AccessToken, map[string]string{
			"slug": slug + "-denied", "name": "只读用户越权创建",
		})
	if code != http.StatusForbidden {
		t.Fatalf("只读用户创建企业应返回 403, 实际 %d", code)
	}
	if resp.Code != CodeForbidden {
		t.Fatalf("错误码应为 %d, 实际 %d", CodeForbidden, resp.Code)
	}

	// 9. 只读用户读取自己租户的部门列表 → 200（有 org:department:read）。
	code, _ = doRequest(t, h, http.MethodGet,
		"/api/v1/tenants/"+itoa(tenantB.ID)+"/departments",
		viewerLogin.AccessToken, nil)
	if code != http.StatusOK {
		t.Fatalf("只读用户读本租户部门应返回 200, 实际 %d", code)
	}

	// 10. 只读用户读取企业A的数据 → 403（租户边界）。
	code, resp = doRequest(t, h, http.MethodGet,
		"/api/v1/tenants/"+itoa(tenantA.ID)+"/departments",
		viewerLogin.AccessToken, nil)
	if code != http.StatusForbidden {
		t.Fatalf("跨租户访问应返回 403, 实际 %d", code)
	}
	if resp.Code != CodeForbidden {
		t.Fatalf("错误码应为 %d, 实际 %d", CodeForbidden, resp.Code)
	}

	// 11. 平台管理员跨租户访问 → 200。
	code, _ = doRequest(t, h, http.MethodGet,
		"/api/v1/tenants/"+itoa(tenantB.ID)+"/departments",
		login.AccessToken, nil)
	if code != http.StatusOK {
		t.Fatalf("平台管理员跨租户访问应返回 200, 实际 %d", code)
	}

	// 12. 刷新令牌换新令牌 → 200。
	code, resp = doRequest(t, h, http.MethodPost, "/api/v1/auth/refresh", "",
		map[string]string{"refresh_token": login.RefreshToken})
	if code != http.StatusOK {
		t.Fatalf("刷新令牌应返回 200, 实际 %d, 内容: %s", code, resp.Message)
	}
	var refreshed loginResponse
	if err := json.Unmarshal(resp.Data, &refreshed); err != nil {
		t.Fatalf("解析刷新响应失败: %v", err)
	}
	if refreshed.AccessToken == "" {
		t.Fatal("刷新响应应包含新的访问令牌")
	}

	// 13. 访问令牌不能当刷新令牌用（令牌类型混淆防护）。
	code, _ = doRequest(t, h, http.MethodPost, "/api/v1/auth/refresh", "",
		map[string]string{"refresh_token": login.AccessToken})
	if code != http.StatusUnauthorized {
		t.Fatalf("访问令牌当刷新令牌用应返回 401, 实际 %d", code)
	}

	// 14. 伪造签名 → 401。
	code, _ = doRequest(t, h, http.MethodGet, "/api/v1/auth/me",
		login.AccessToken+"XXXX", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("被篡改的令牌应返回 401, 实际 %d", code)
	}
}

// TestAuthRequiredForOrgEndpoints 验证组织接口全部需要认证。
func TestAuthRequiredForOrgEndpoints(t *testing.T) {
	db := openTestDB(t)
	h := newTestServer(t, db)

	paths := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/tenants"},
		{http.MethodGet, "/api/v1/tenants"},
		{http.MethodGet, "/api/v1/tenants/1/departments"},
		{http.MethodGet, "/api/v1/tenants/1/projects"},
		{http.MethodGet, "/api/v1/tenants/1/applications"},
		{http.MethodGet, "/api/v1/subjects/application/1/chain"},
		{http.MethodGet, "/api/v1/auth/me"},
		{http.MethodGet, "/api/v1/roles"},
	}
	for _, p := range paths {
		code, _ := doRequest(t, h, p.method, p.path, "", nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("%s %s 未带令牌应返回 401, 实际 %d",
				p.method, p.path, code)
		}
	}
}

// TestHealthEndpointsRemainOpen 验证健康检查接口不要求认证。
//
// 说明：
//
//	探针不能带令牌——Kubernetes/Windows 服务管理器都没有地方放凭据。
func TestHealthEndpointsRemainOpen(t *testing.T) {
	db := openTestDB(t)
	h := newTestServer(t, db)

	for _, path := range []string{"/healthz", "/readyz"} {
		code, _ := doRequest(t, h, http.MethodGet, path, "", nil)
		if code != http.StatusOK {
			t.Fatalf("%s 应返回 200, 实际 %d", path, code)
		}
	}

	// /metrics 返回 Prometheus 文本格式，不是 JSON，单独校验。
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics 应返回 200, 实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "eatc_controlplane_request_total") {
		t.Fatalf("/metrics 未包含预期指标, 内容: %s", rec.Body.String())
	}
}

// itoa 把整数转成字符串。
//
// 参数说明：
//   - v: [int64] 数值
//
// 返回说明：
//   - [string] 十进制字符串
func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
