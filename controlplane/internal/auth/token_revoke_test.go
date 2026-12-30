package auth

// 本文件验证令牌吊销机制。
//
// 覆盖三组语义：
//  1. 版本号比对：版本不一致即判定为已吊销；
//  2. 用户状态：用户被禁用/锁定后令牌立即失效；
//  3. fail-closed：查不到状态时拒绝放行。
//
// 说明：
//
//	本文件的测试全部是纯单测，
//	用假的状态提供者即可覆盖，无需数据库。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// fakeStateProvider 是假的令牌状态提供者。
//
// 说明：
//
//	记录调用次数，用于验证「每次校验都查一次状态」；
//	状态与错误可自由配置，覆盖各种分支。
type fakeStateProvider struct {
	// state 是返回的令牌状态。
	state TokenState
	// err 是返回的错误，非 nil 时状态被忽略。
	err error
	// calls 记录被调用的次数。
	calls int
}

// TokenStateOf 返回预设状态或错误。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - userID: [int64] 用户 ID
//
// 返回说明：
//   - [TokenState] 令牌状态
//   - [error] 预设错误
func (f *fakeStateProvider) TokenStateOf(
	ctx context.Context,
	userID int64,
) (TokenState, error) {
	f.calls++
	if f.err != nil {
		return TokenState{}, f.err
	}
	return f.state, nil
}

// newTestTokenManager 创建一个测试用令牌管理器。
//
// 参数说明：
//   - t: [*testing.T] 测试上下文
//
// 返回说明：
//   - [*TokenManager] 令牌管理器
func newTestTokenManager(t *testing.T) *TokenManager {
	t.Helper()
	tm, err := NewTokenManager(testSecret, time.Hour, 24*time.Hour, "eatc-test")
	if err != nil {
		t.Fatalf("创建令牌管理器失败: %v", err)
	}
	return tm
}

// TestVerify_版本号一致时放行 验证正常令牌不受影响。
//
// 说明：
//
//	这是最基本的一条：吊销机制不能误伤正常用户。
func TestVerify_版本号一致时放行(t *testing.T) {
	tm := newTestTokenManager(t)
	token, err := tm.Issue(1, "alice", 0, nil, TokenTypeAccess, 0, 5)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}

	provider := &fakeStateProvider{
		state: TokenState{Active: true, TokenVersion: 5},
	}
	claims, err := tm.Verify(context.Background(), token,
		TokenTypeAccess, provider)
	if err != nil {
		t.Fatalf("版本号一致时应放行: %v", err)
	}
	if claims.Subject != "1" {
		t.Fatalf("载荷主体 = %q，期望 %q", claims.Subject, "1")
	}
	if claims.TokenVersion != 5 {
		t.Fatalf("载荷版本号 = %d，期望 5", claims.TokenVersion)
	}
}

// TestVerify_版本号不一致时拒绝 验证吊销生效。
//
// 说明：
//
//	递增数据库中的版本号后，
//	此前签发的令牌必须立即失效——
//	这是吊销机制的核心语义。
func TestVerify_版本号不一致时拒绝(t *testing.T) {
	tm := newTestTokenManager(t)
	token, err := tm.Issue(1, "alice", 0, nil, TokenTypeAccess, 0, 5)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}

	// 数据库版本号已递增到 6（模拟登出或改密）。
	provider := &fakeStateProvider{
		state: TokenState{Active: true, TokenVersion: 6},
	}
	_, err = tm.Verify(context.Background(), token,
		TokenTypeAccess, provider)
	if err == nil {
		t.Fatal("版本号不一致时不应放行")
	}
	if !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("应返回 ErrTokenRevoked，实际 %v", err)
	}
}

// TestVerify_用户被禁用时拒绝 验证禁用用户立即失效。
//
// 说明：
//
//	这是修复的现存漏洞：
//	此前登录接口检查了用户状态，
//	但认证中间件不查库，
//	导致「禁用」这个动作拦不住已经在用的人。
func TestVerify_用户被禁用时拒绝(t *testing.T) {
	tm := newTestTokenManager(t)
	token, err := tm.Issue(1, "alice", 0, nil, TokenTypeAccess, 0, 0)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}

	provider := &fakeStateProvider{
		state: TokenState{Active: false, TokenVersion: 0},
	}
	_, err = tm.Verify(context.Background(), token,
		TokenTypeAccess, provider)
	if err == nil {
		t.Fatal("用户被禁用时不应放行")
	}
	if !errors.Is(err, ErrUserInactive) {
		t.Fatalf("应返回 ErrUserInactive，实际 %v", err)
	}
}

// TestVerify_查询状态失败时不放行 验证 fail-closed 语义。
//
// 说明：
//
//	查不到状态就无法判断令牌是否被吊销，
//	此时放行等于把「数据库抖动」变成「安全后门」——
//	攻击者只要让查询失败就能绕过吊销。
func TestVerify_查询状态失败时不放行(t *testing.T) {
	tm := newTestTokenManager(t)
	token, err := tm.Issue(1, "alice", 0, nil, TokenTypeAccess, 0, 0)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}

	provider := &fakeStateProvider{err: errors.New("数据库连接中断")}
	_, err = tm.Verify(context.Background(), token,
		TokenTypeAccess, provider)
	if err == nil {
		t.Fatal("查询状态失败时不应放行")
	}
	// 注意：这里**不能**返回 ErrTokenRevoked 或 ErrUserInactive，
	// 因为那会把基础设施故障误报成安全事件，污染告警。
	if errors.Is(err, ErrTokenRevoked) || errors.Is(err, ErrUserInactive) {
		t.Fatalf("基础设施故障不应伪装成吊销事件: %v", err)
	}
}

// TestVerify_每次校验都查询状态 验证状态变更即时生效。
//
// 说明：
//
//	若状态只在登录时查一次，
//	禁用用户后他的令牌仍能访问——
//	这正是本次要修的漏洞。
//	断言调用次数为 1，确保每次请求都走查库。
func TestVerify_每次校验都查询状态(t *testing.T) {
	tm := newTestTokenManager(t)
	token, err := tm.Issue(1, "alice", 0, nil, TokenTypeAccess, 0, 0)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}

	provider := &fakeStateProvider{
		state: TokenState{Active: true, TokenVersion: 0},
	}
	for i := 1; i <= 3; i++ {
		if _, err := tm.Verify(context.Background(), token,
			TokenTypeAccess, provider); err != nil {
			t.Fatalf("第 %d 次校验应放行: %v", i, err)
		}
	}
	if provider.calls != 3 {
		t.Fatalf("状态查询次数 = %d，期望 3（每次校验都要查）", provider.calls)
	}
}

// TestVerify_无状态提供者时跳过吊销校验 验证降级路径。
//
// 说明：
//
//	provider 为 nil 时只做签名与类型校验。
//	这用于「没有数据库」的调试场景。
func TestVerify_无状态提供者时跳过吊销校验(t *testing.T) {
	tm := newTestTokenManager(t)
	token, err := tm.Issue(1, "alice", 0, nil, TokenTypeAccess, 0, 0)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}

	claims, err := tm.Verify(context.Background(), token,
		TokenTypeAccess, nil)
	if err != nil {
		t.Fatalf("无状态提供者时应放行: %v", err)
	}
	if claims.Subject != "1" {
		t.Fatalf("载荷主体 = %q，期望 %q", claims.Subject, "1")
	}
}

// TestVerify_刷新令牌同样受吊销控制 验证刷新路径不被绕过。
//
// 说明：
//
//	只校验访问令牌是不够的：
//	若刷新令牌不校验，用户被吊销后仍能用它换出新访问令牌，
//	吊销形同虚设。
func TestVerify_刷新令牌同样受吊销控制(t *testing.T) {
	tm := newTestTokenManager(t)
	token, err := tm.Issue(1, "alice", 0, nil, TokenTypeRefresh, 0, 3)
	if err != nil {
		t.Fatalf("签发刷新令牌失败: %v", err)
	}

	provider := &fakeStateProvider{
		state: TokenState{Active: true, TokenVersion: 4},
	}
	_, err = tm.Verify(context.Background(), token,
		TokenTypeRefresh, provider)
	if !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("刷新令牌应同样被吊销: %v", err)
	}
}

// TestVerify_存量令牌升级后继续有效 验证向后兼容。
//
// 说明：
//
//	这是升级安全性的关键断言：
//	迁移给 users.token_version 加了默认值 0，
//	而存量令牌载荷里没有 ver 声明，解析后同样是 0。
//	二者相等 → 存量令牌在升级后继续有效。
//
//	WHY 这很重要：
//	若存量令牌被判定为失效，
//	升级的瞬间所有在线用户会同时被踢下线——
//	对一个管理后台来说这是灾难性事故。
func TestVerify_存量令牌升级后继续有效(t *testing.T) {
	tm := newTestTokenManager(t)

	// 用不带 ver 声明的载荷直接签发，模拟真正的存量令牌。
	legacy := jwt.NewWithClaims(jwt.SigningMethodHS256, &Claims{
		TenantID:  0,
		TokenType: TokenTypeAccess,
		Username:  "alice",
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   "1",
			Issuer:    "eatc-test",
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			NotBefore: jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	token, err := legacy.SignedString([]byte(testSecret))
	if err != nil {
		t.Fatalf("签发存量令牌失败: %v", err)
	}

	// 解析后版本号为 0。
	claims, err := tm.Parse(token, TokenTypeAccess)
	if err != nil {
		t.Fatalf("解析存量令牌失败: %v", err)
	}
	if claims.TokenVersion != 0 {
		t.Fatalf("存量令牌版本号 = %d，期望 0", claims.TokenVersion)
	}

	// 数据库版本号为默认值 0 → 存量令牌继续有效。
	provider := &fakeStateProvider{
		state: TokenState{Active: true, TokenVersion: 0},
	}
	if _, err := tm.Verify(context.Background(), token,
		TokenTypeAccess, provider); err != nil {
		t.Fatalf("存量令牌升级后应继续有效: %v", err)
	}

	// 但一旦版本号递增（登出/改密/禁用），存量令牌立刻失效。
	provider.state.TokenVersion = 1
	if _, err := tm.Verify(context.Background(), token,
		TokenTypeAccess, provider); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("版本号递增后存量令牌应失效: %v", err)
	}
}

// TestIssue_版本号写入载荷 验证签发时版本号被正确记录。
//
// 说明：
//
//	版本号必须落在载荷里，
//	否则校验时无从比对。
func TestIssue_版本号写入载荷(t *testing.T) {
	tm := newTestTokenManager(t)
	token, err := tm.Issue(7, "bob", 3, nil, TokenTypeAccess, 0, 9)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}

	claims, err := tm.Parse(token, TokenTypeAccess)
	if err != nil {
		t.Fatalf("解析令牌失败: %v", err)
	}
	if claims.TokenVersion != 9 {
		t.Fatalf("载荷版本号 = %d，期望 9", claims.TokenVersion)
	}
}

// TestParse_存量令牌版本号为 0 验证向后兼容。
//
// 说明：
//
//	存量令牌没有 ver 声明，解析后为 0；
//	迁移后数据库里的默认版本号也是 0。
//	二者相等 → 存量令牌在升级后继续有效，
//	不会出现「升级瞬间所有人掉线」。
func TestParse_存量令牌版本号为零(t *testing.T) {
	tm := newTestTokenManager(t)

	// 模拟存量令牌：手工构造一个不带 ver 声明的载荷并签名。
	// 用 Issue 签发版本号 0 的令牌等价于该场景。
	token, err := tm.Issue(1, "alice", 0, nil, TokenTypeAccess, 0, 0)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}
	claims, err := tm.Parse(token, TokenTypeAccess)
	if err != nil {
		t.Fatalf("解析令牌失败: %v", err)
	}
	if claims.TokenVersion != 0 {
		t.Fatalf("存量令牌版本号 = %d，期望 0", claims.TokenVersion)
	}

	// 与迁移后的数据库默认值（0）比对应放行。
	provider := &fakeStateProvider{
		state: TokenState{Active: true, TokenVersion: 0},
	}
	if _, err := tm.Verify(context.Background(), token,
		TokenTypeAccess, provider); err != nil {
		t.Fatalf("存量令牌应继续有效: %v", err)
	}
}
