package api

// 本文件测试凭证目录下发端点与凭证轮换端点。
//
// 覆盖内容：
//   - 凭证目录端点校验服务令牌，无令牌或错令牌返回 401；
//   - 目录内容只含生效凭证，且 consumer 键与额度规则同源；
//   - 轮换端点需要认证与权限；
//   - 轮换后旧凭证失效、新凭证生效，且新明文只在响应里出现一次；
//   - 跨租户轮换被拒绝。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// credentialServiceToken 是测试用的服务令牌。
const credentialServiceToken = "test-service-token"

// credentialTestFixture 是凭证端点测试所需的整套夹具。
type credentialTestFixture struct {
	// server 是测试用处理器。
	server http.Handler
	// tenantID 是测试企业 ID。
	tenantID int64
	// appID 是测试应用 ID。
	appID int64
	// token 是具备凭证管理权限的访问令牌。
	token string
}

// newCredentialFixture 搭建凭证端点测试夹具。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - db: [*store.DB] 数据库句柄
//
// 返回说明：
//   - [*credentialTestFixture] 测试夹具
func newCredentialFixture(
	t *testing.T,
	db *store.DB,
) *credentialTestFixture {
	t.Helper()
	ctx := context.Background()

	slug := "it-credapi-" + time.Now().Format("20060102150405.000000000")
	tenant, err := db.CreateTenant(ctx, slug, "凭证端点测试企业", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool().Exec(context.Background(),
			"DELETE FROM tenants WHERE id = $1", tenant.ID)
	})

	dep, err := db.CreateDepartment(ctx, tenant.ID, 0, slug+"-root", "根部门")
	if err != nil {
		t.Fatalf("创建部门失败: %v", err)
	}
	project, err := db.CreateProject(ctx, tenant.ID, dep.ID,
		slug+"-proj", "测试项目", "")
	if err != nil {
		t.Fatalf("创建项目失败: %v", err)
	}
	app, err := db.CreateApplication(ctx, tenant.ID, project.ID,
		slug+"-app", "测试应用", "")
	if err != nil {
		t.Fatalf("创建应用失败: %v", err)
	}

	// 具备凭证管理权限的用户。
	//
	// NOTE: 用 tenant_admin 角色，迁移里已绑定 credential:write 权限。
	adminRole, err := db.GetRoleBySlug(ctx, "tenant_admin")
	if err != nil {
		t.Fatalf("查询 tenant_admin 角色失败: %v", err)
	}
	userName := "it-creduser-" + time.Now().Format("20060102150405.000000000")
	userID := createTestUser(t, db, userName, "Cred-Pass-123")
	if _, err := db.AddMembership(ctx, userID, tenant.ID, adminRole.ID); err != nil {
		t.Fatalf("绑定角色失败: %v", err)
	}

	// 登录取令牌。
	h := newTestServerWithToken(t, db, credentialServiceToken)
	code, resp := doRequest(t, h, http.MethodPost, "/api/v1/auth/login", "",
		map[string]string{"username": userName, "password": "Cred-Pass-123"})
	if code != http.StatusOK {
		t.Fatalf("登录应返回 200, 实际 %d, 内容: %s", code, resp.Message)
	}
	var login loginResponse
	if err := json.Unmarshal(resp.Data, &login); err != nil {
		t.Fatalf("解析登录响应失败: %v", err)
	}

	return &credentialTestFixture{
		server:   h,
		tenantID: tenant.ID,
		appID:    app.ID,
		token:    login.AccessToken,
	}
}

// newTestServerWithToken 创建一个带服务令牌的测试服务器。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - db: [*store.DB] 数据库句柄
//   - serviceToken: [string] 服务令牌
//
// 返回说明：
//   - [http.Handler] 测试用处理器
func newTestServerWithToken(
	t *testing.T,
	db *store.DB,
	serviceToken string,
) http.Handler {
	t.Helper()
	tm, err := auth.NewTokenManager(testSecret, time.Hour, 24*time.Hour, "eatc-test")
	if err != nil {
		t.Fatalf("创建令牌管理器失败: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewServer(db, log, nil, tm).
		WithServiceToken(serviceToken).
		Handler()
}

// doServiceRequest 发起一次带服务令牌的请求。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//   - h: [http.Handler] 处理器
//   - path: [string] 请求路径
//   - token: [string] 服务令牌
//
// 返回说明：
//   - [int] HTTP 状态码
//   - [*apiResponse] 解析后的响应
func doServiceRequest(
	t *testing.T,
	h http.Handler,
	path string,
	token string,
) (int, *apiResponse) {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, path, bytes.NewReader(nil))
	if token != "" {
		req.Header.Set("X-Eatc-Service-Token", token)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	resp := &apiResponse{}
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), resp); err != nil {
			t.Fatalf("解析响应失败: %v", err)
		}
	}
	return rec.Code, resp
}

// TestCredentialCatalogEndpoint 验证凭证目录端点的鉴权与内容。
func TestCredentialCatalogEndpoint(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	fx := newCredentialFixture(t, db)

	// 1. 无服务令牌 → 401。
	code, resp := doServiceRequest(t, fx.server,
		"/api/v1/dataplane/credential-catalog", "")
	if code != http.StatusUnauthorized {
		t.Fatalf("无服务令牌应返回 401, 实际 %d", code)
	}
	if resp.Code != CodeUnauthorized {
		t.Fatalf("错误码应为 %d, 实际 %d", CodeUnauthorized, resp.Code)
	}

	// 2. 错误服务令牌 → 401。
	code, _ = doServiceRequest(t, fx.server,
		"/api/v1/dataplane/credential-catalog", "wrong-token")
	if code != http.StatusUnauthorized {
		t.Fatalf("错误服务令牌应返回 401, 实际 %d", code)
	}

	// 3. 签发一个凭证，应出现在目录中。
	cred, plaintext, err := db.IssueCredential(
		ctx, fx.tenantID, fx.appID, "目录测试凭证", nil)
	if err != nil {
		t.Fatalf("签发凭证失败: %v", err)
	}

	// 4. 带正确服务令牌 → 200 且目录含该凭证。
	code, resp = doServiceRequest(t, fx.server,
		"/api/v1/dataplane/credential-catalog", credentialServiceToken)
	if code != http.StatusOK {
		t.Fatalf("带服务令牌应返回 200, 实际 %d", code)
	}
	if resp.Code != 0 {
		t.Fatalf("业务码应为 0, 实际 %d", resp.Code)
	}

	var catalog store.CredentialCatalog
	if err := json.Unmarshal(resp.Data, &catalog); err != nil {
		t.Fatalf("解析目录数据失败: %v", err)
	}

	found := false
	for _, e := range catalog.Entries {
		if e.CredentialID == cred.ID {
			found = true
			// IMPORTANT: consumer 键必须与网关侧算法同源，
			// 否则数据面算出的标识与目录对不上，鉴权会静默全失败。
			want := "auth:" + store.ConsumerHashForTest("Bearer "+plaintext)
			if e.Consumer != want {
				t.Errorf("consumer 键不同源：期望 %s，实际 %s", want, e.Consumer)
			}
			if e.TenantID != fx.tenantID || e.ApplicationID != fx.appID {
				t.Errorf("凭证归属不对：%+v", e)
			}
		}
	}
	if !found {
		t.Error("新签发的凭证未出现在目录中")
	}

	// 5. 吊销后应从目录中消失。
	if err := db.RevokeCredential(ctx, fx.tenantID, cred.ID); err != nil {
		t.Fatalf("吊销凭证失败: %v", err)
	}

	code, resp = doServiceRequest(t, fx.server,
		"/api/v1/dataplane/credential-catalog", credentialServiceToken)
	if code != http.StatusOK {
		t.Fatalf("带服务令牌应返回 200, 实际 %d", code)
	}
	catalog = store.CredentialCatalog{}
	if err := json.Unmarshal(resp.Data, &catalog); err != nil {
		t.Fatalf("解析目录数据失败: %v", err)
	}
	for _, e := range catalog.Entries {
		if e.CredentialID == cred.ID {
			t.Error("已吊销凭证仍在目录中")
		}
	}
}

// TestRotateCredentialEndpoint 验证凭证轮换端点。
func TestRotateCredentialEndpoint(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	fx := newCredentialFixture(t, db)

	cred, oldPlain, err := db.IssueCredential(
		ctx, fx.tenantID, fx.appID, "轮换前凭证", nil)
	if err != nil {
		t.Fatalf("签发凭证失败: %v", err)
	}
	path := "/api/v1/credentials/" + strconv.FormatInt(cred.ID, 10) + "/rotate"

	// 1. 未认证 → 401。
	code, _ := doRequest(t, fx.server, http.MethodPost, path, "",
		map[string]string{"name": "x"})
	if code != http.StatusUnauthorized {
		t.Fatalf("未认证应返回 401, 实际 %d", code)
	}

	// 2. 认证后轮换 → 200，返回新明文。
	code, resp := doRequest(t, fx.server, http.MethodPost, path,
		fx.token, map[string]string{"name": "轮换后凭证"})
	if code != http.StatusOK {
		t.Fatalf("轮换应返回 200, 实际 %d, 内容: %s", code, resp.Message)
	}

	var payload struct {
		Credential store.Credential `json:"credential"`
		Plaintext  string            `json:"plaintext"`
	}
	if err := json.Unmarshal(resp.Data, &payload); err != nil {
		t.Fatalf("解析轮换响应失败: %v", err)
	}
	if payload.Plaintext == "" {
		t.Fatal("轮换响应应包含新凭证明文")
	}
	if payload.Plaintext == oldPlain {
		t.Error("新明文不应与旧明文相同")
	}
	if payload.Credential.Name != "轮换后凭证" {
		t.Errorf("新凭证名不对：期望 轮换后凭证，实际 %s", payload.Credential.Name)
	}
	if payload.Credential.TenantID != fx.tenantID {
		t.Errorf("新凭证归属不对：%+v", payload.Credential)
	}

	// 3. 旧凭证应失效。
	if _, _, err := db.ResolveConsumerByHash(
		ctx, store.ConsumerHashForTest("Bearer "+oldPlain)); err == nil {
		t.Error("轮换后旧凭证仍可被解析")
	}
	// 4. 新凭证应生效。
	if _, _, err := db.ResolveConsumerByHash(
		ctx, store.ConsumerHashForTest("Bearer "+payload.Plaintext)); err != nil {
		t.Errorf("轮换后新凭证无法被解析: %v", err)
	}
}

// TestRotateCredentialCrossTenant 验证跨租户轮换被拒绝。
func TestRotateCredentialCrossTenant(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	fx := newCredentialFixture(t, db)

	// 另一个企业的凭证。
	otherSlug := "it-credother-" + time.Now().Format("20060102150405.000000000")
	other, err := db.CreateTenant(ctx, otherSlug, "他人企业", "")
	if err != nil {
		t.Fatalf("创建企业失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool().Exec(context.Background(),
			"DELETE FROM tenants WHERE id = $1", other.ID)
	})

	// NOTE: 凭证表对 application_id 有外键约束，
	// 因此必须为该企业建一个应用，不能直接用 application_id = 0。
	otherDep, err := db.CreateDepartment(ctx, other.ID, 0, otherSlug+"-root", "根部门")
	if err != nil {
		t.Fatalf("创建他人企业部门失败: %v", err)
	}
	otherProject, err := db.CreateProject(ctx, other.ID, otherDep.ID,
		otherSlug+"-proj", "他人项目", "")
	if err != nil {
		t.Fatalf("创建他人项目失败: %v", err)
	}
	otherApp, err := db.CreateApplication(ctx, other.ID, otherProject.ID,
		otherSlug+"-app", "他人应用", "")
	if err != nil {
		t.Fatalf("创建他人应用失败: %v", err)
	}

	otherCred, _, err := db.IssueCredential(ctx, other.ID, otherApp.ID, "他人凭证", nil)
	if err != nil {
		t.Fatalf("签发凭证失败: %v", err)
	}

	// 用 A 企业的令牌轮换 B 企业的凭证 → 应被拒绝。
	//
	// NOTE: 期望 404 而不是 403——
	// 返回 403 会让调用方反推出「这个 ID 存在但属于别人」，
	// 泄露其他租户的资源存在性。404 对「不存在」与「不属于我」表现一致。
	code, _ := doRequest(t, fx.server, http.MethodPost,
		"/api/v1/credentials/"+strconv.FormatInt(otherCred.ID, 10)+"/rotate",
		fx.token, map[string]string{"name": "越权轮换"})
	if code != http.StatusNotFound {
		t.Fatalf("跨租户轮换应返回 404, 实际 %d", code)
	}
}
