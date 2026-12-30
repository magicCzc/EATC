package auth

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// testSecret 是测试用签名密钥，长度满足最短要求。
const testSecret = "0123456789abcdef0123456789abcdef"

// TestHashPasswordRoundTrip 验证密码哈希与校验闭环。
//
// 测试验证示例：
//
//	hash, err := auth.HashPassword("correct-horse")
//	ok, err := auth.VerifyPassword("correct-horse", hash)
//	assert ok == true
func TestHashPasswordRoundTrip(t *testing.T) {
	const password = "correct-horse-battery-staple"

	hash, err := HashPassword(password)
	if err != nil {
		t.Fatalf("计算哈希失败: %v", err)
	}

	// 哈希必须是 PHC 标准格式。
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Fatalf("哈希格式不符合预期: %s", hash)
	}

	ok, err := VerifyPassword(password, hash)
	if err != nil {
		t.Fatalf("校验失败: %v", err)
	}
	if !ok {
		t.Fatal("正确密码校验结果应为 true")
	}
}

// TestVerifyPasswordWrongPassword 验证错误密码被拒绝。
func TestVerifyPasswordWrongPassword(t *testing.T) {
	hash, err := HashPassword("right-password")
	if err != nil {
		t.Fatalf("计算哈希失败: %v", err)
	}

	ok, err := VerifyPassword("wrong-password", hash)
	if err != nil {
		t.Fatalf("校验过程不应返回错误: %v", err)
	}
	if ok {
		t.Fatal("错误密码校验结果应为 false")
	}
}

// TestHashPasswordUniqueSalt 验证相同密码产生不同哈希。
//
// 说明：
//
//	若两次哈希结果相同，说明盐值没有随机化，
//	彩虹表可以直接反查明文密码。
func TestHashPasswordUniqueSalt(t *testing.T) {
	h1, err := HashPassword("same-password")
	if err != nil {
		t.Fatalf("第一次计算哈希失败: %v", err)
	}
	h2, err := HashPassword("same-password")
	if err != nil {
		t.Fatalf("第二次计算哈希失败: %v", err)
	}
	if h1 == h2 {
		t.Fatal("相同密码的两次哈希结果不应相同（盐值未随机化）")
	}
}

// TestVerifyPasswordInvalidFormat 验证非法哈希格式被拒绝。
func TestVerifyPasswordInvalidFormat(t *testing.T) {
	cases := []struct {
		name string
		hash string
	}{
		{"空字符串", ""},
		{"非 argon2id", "$bcrypt$v=19$m=65536,t=3,p=2$c2FsdA$aGFzaA"},
		{"段数不足", "$argon2id$v=19$m=65536,t=3,p=2$c2FsdA"},
		{"参数非法", "$argon2id$v=19$m=abc$c2FsdA$aGFzaA"},
		{"版本不支持", "$argon2id$v=16$m=65536,t=3,p=2$c2FsdA$aGFzaA"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ok, err := VerifyPassword("any", c.hash)
			if err == nil {
				t.Fatal("非法哈希格式应返回错误")
			}
			if ok {
				t.Fatal("非法哈希格式不应校验通过")
			}
		})
	}
}

// TestTokenIssueAndParse 验证令牌签发与解析闭环。
func TestTokenIssueAndParse(t *testing.T) {
	tm, err := NewTokenManager(testSecret, time.Hour, 24*time.Hour, "eatc-test")
	if err != nil {
		t.Fatalf("创建令牌管理器失败: %v", err)
	}

	perms := []string{"org:tenant:read", "org:department:write"}
	token, err := tm.Issue(42, "alice", 7, perms, TokenTypeAccess, 0, 0)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}

	claims, err := tm.Parse(token, TokenTypeAccess)
	if err != nil {
		t.Fatalf("解析令牌失败: %v", err)
	}
	if claims.Username != "alice" {
		t.Fatalf("用户名不匹配: 期望 alice, 实际 %s", claims.Username)
	}
	if claims.TenantID != 7 {
		t.Fatalf("租户 ID 不匹配: 期望 7, 实际 %d", claims.TenantID)
	}
	if claims.Subject != "42" {
		t.Fatalf("subject 不匹配: 期望 42, 实际 %s", claims.Subject)
	}
	if len(claims.Permissions) != 2 {
		t.Fatalf("权限数量不匹配: 期望 2, 实际 %d", len(claims.Permissions))
	}
}

// TestTokenTypeMismatch 验证令牌类型混淆被拒绝。
//
// 说明：
//
//	刷新令牌不能当访问令牌用，访问令牌也不能拿来刷新。
func TestTokenTypeMismatch(t *testing.T) {
	tm, err := NewTokenManager(testSecret, time.Hour, 24*time.Hour, "eatc-test")
	if err != nil {
		t.Fatalf("创建令牌管理器失败: %v", err)
	}

	refresh, err := tm.Issue(1, "alice", 0, nil, TokenTypeRefresh, 0, 0)
	if err != nil {
		t.Fatalf("签发刷新令牌失败: %v", err)
	}
	if _, err := tm.Parse(refresh, TokenTypeAccess); err == nil {
		t.Fatal("刷新令牌不应能按访问令牌解析")
	}

	access, err := tm.Issue(1, "alice", 0, nil, TokenTypeAccess, 0, 0)
	if err != nil {
		t.Fatalf("签发访问令牌失败: %v", err)
	}
	if _, err := tm.Parse(access, TokenTypeRefresh); err == nil {
		t.Fatal("访问令牌不应能按刷新令牌解析")
	}
}

// TestTokenTamperedSignature 验证被篡改的令牌被拒绝。
func TestTokenTamperedSignature(t *testing.T) {
	tm, err := NewTokenManager(testSecret, time.Hour, 24*time.Hour, "eatc-test")
	if err != nil {
		t.Fatalf("创建令牌管理器失败: %v", err)
	}

	token, err := tm.Issue(1, "alice", 0, []string{"org:tenant:read"},
		TokenTypeAccess, 0, 0)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}

	// 改动签名段（最后一段）模拟篡改。
	parts := strings.Split(token, ".")
	tampered := parts[0] + "." + parts[1] + "." + parts[2] + "XXXX"
	if _, err := tm.Parse(tampered, TokenTypeAccess); err == nil {
		t.Fatal("被篡改的令牌不应解析成功")
	} else if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("应返回 ErrInvalidToken, 实际 %v", err)
	}
}

// TestTokenWrongSecret 验证用别的密钥签发的令牌被拒绝。
func TestTokenWrongSecret(t *testing.T) {
	tmA, err := NewTokenManager(testSecret, time.Hour, time.Hour, "eatc-test")
	if err != nil {
		t.Fatalf("创建令牌管理器失败: %v", err)
	}
	tmB, err := NewTokenManager(
		"fedcba9876543210fedcba9876543210", time.Hour, time.Hour, "eatc-test")
	if err != nil {
		t.Fatalf("创建令牌管理器失败: %v", err)
	}

	token, err := tmA.Issue(1, "alice", 0, nil, TokenTypeAccess, 0, 0)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}
	if _, err := tmB.Parse(token, TokenTypeAccess); err == nil {
		t.Fatal("不同密钥签发的令牌不应解析成功")
	}
}

// TestTokenExpired 验证过期令牌被拒绝。
func TestTokenExpired(t *testing.T) {
	tm, err := NewTokenManager(testSecret, time.Hour, time.Hour, "eatc-test")
	if err != nil {
		t.Fatalf("创建令牌管理器失败: %v", err)
	}

	// 签发一个已经过期的令牌（TTL 为负）。
	token, err := tm.Issue(1, "alice", 0, nil, TokenTypeAccess, -time.Minute, 0)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}
	if _, err := tm.Parse(token, TokenTypeAccess); err == nil {
		t.Fatal("过期令牌不应解析成功")
	}
}

// TestNewTokenManagerValidation 验证令牌管理器参数校验。
func TestNewTokenManagerValidation(t *testing.T) {
	cases := []struct {
		name    string
		secret  string
		access  time.Duration
		refresh time.Duration
	}{
		{"密钥为空", "", time.Hour, time.Hour},
		{"密钥过短", "short", time.Hour, time.Hour},
		{"访问令牌 TTL 为零", testSecret, 0, time.Hour},
		{"刷新令牌 TTL 为负", testSecret, time.Hour, -time.Hour},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := NewTokenManager(c.secret, c.access, c.refresh, "t"); err == nil {
				t.Fatal("非法参数应返回错误")
			}
		})
	}
}

// TestPrincipalPermissions 验证主体权限判定。
func TestPrincipalPermissions(t *testing.T) {
	p := &Principal{
		UserID:      1,
		TenantID:    10,
		Permissions: BuildPermissionSet([]string{PermTenantRead, PermDepartmentRead}),
	}

	if !p.HasPermission(PermTenantRead) {
		t.Fatal("应拥有 org:tenant:read 权限")
	}
	if p.HasPermission(PermTenantWrite) {
		t.Fatal("不应拥有 org:tenant:write 权限")
	}
	if p.IsPlatformAdmin() {
		t.Fatal("不应被判定为平台管理员")
	}
}

// TestPrincipalTenantBoundary 验证租户边界判定。
func TestPrincipalTenantBoundary(t *testing.T) {
	// 普通主体只能访问自己的租户。
	normal := &Principal{TenantID: 10,
		Permissions: BuildPermissionSet([]string{PermTenantRead})}
	if !normal.CanAccessTenant(10) {
		t.Fatal("应能访问本租户")
	}
	if normal.CanAccessTenant(20) {
		t.Fatal("不应能访问其他租户")
	}
	if normal.CanAccessTenant(0) {
		t.Fatal("普通主体不应能访问平台级上下文")
	}

	// 平台管理员可跨租户。
	admin := &Principal{TenantID: 0,
		Permissions: BuildPermissionSet([]string{PermSystemAdmin})}
	if !admin.CanAccessTenant(20) {
		t.Fatal("平台管理员应能跨租户访问")
	}
	if !admin.IsPlatformAdmin() {
		t.Fatal("应被判定为平台管理员")
	}
}

// TestPrincipalNil 验证空主体安全地返回无权限。
func TestPrincipalNil(t *testing.T) {
	var p *Principal
	if p.HasPermission(PermTenantRead) {
		t.Fatal("空主体不应拥有任何权限")
	}
	if p.IsPlatformAdmin() {
		t.Fatal("空主体不应是平台管理员")
	}
	if p.CanAccessTenant(1) {
		t.Fatal("空主体不应能访问任何租户")
	}
}
