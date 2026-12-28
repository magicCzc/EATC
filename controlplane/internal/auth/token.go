package auth

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// 令牌类型标识。
const (
	// TokenTypeAccess 是访问令牌，用于调用管理端 API。
	TokenTypeAccess = "access"
	// TokenTypeRefresh 是刷新令牌，用于换取新的访问令牌。
	//
	// 说明：
	//
	//	两类令牌用同一个密钥签名，但用 type 声明区分，
	//	防止拿刷新令牌直接调 API（权限过大且难以单独吊销）。
	TokenTypeRefresh = "refresh"
)

// 令牌声明中的自定义字段名。
const (
	// ClaimTokenType 区分令牌类型。
	ClaimTokenType = "typ"
	// ClaimTenantID 是用户当前操作的租户上下文。
	ClaimTenantID = "tid"
	// ClaimPermissions 是签发时刻快照的权限码集合。
	ClaimPermissions = "perms"
)

// ErrInvalidToken 表示令牌无效（签名错误、格式错误或已过期）。
var ErrInvalidToken = errors.New("令牌无效")

// Claims 是控制面令牌的自定义载荷。
//
// 说明：
//
//	内嵌 jwt.RegisteredClaims 以复用 iss/exp/iat/sub/jti 等标准声明。
type Claims struct {
	// TenantID 是当前租户上下文，0 表示平台级身份（无租户限制）。
	TenantID int64 `json:"tid,omitempty"`
	// Permissions 是权限码快照。
	//
	// 说明：
	//
	//	权限在签发时快照进令牌，避免每次请求都查库；
	//	角色调整后需要重新登录（或等令牌过期）才生效，
	//	这是有意的取舍——令牌短 TTL（默认 2 小时）天然限制了生效延迟。
	Permissions []string `json:"perms,omitempty"`
	// TokenType 是令牌类型。
	TokenType string `json:"typ"`
	// Username 是用户名，便于日志排查。
	Username string `json:"username,omitempty"`

	// jwt.RegisteredClaims 提供标准声明。
	jwt.RegisteredClaims
}

// TokenManager 负责令牌签发与校验。
type TokenManager struct {
	// secret 是 HMAC 签名密钥。
	secret []byte
	// accessTTL 是访问令牌有效期。
	accessTTL time.Duration
	// refreshTTL 是刷新令牌有效期。
	refreshTTL time.Duration
	// issuer 是签发者标识。
	issuer string
}

// NewTokenManager 创建令牌管理器。
//
// 参数说明：
//   - secret: [string] 签名密钥，长度需足够（建议 32 字节以上）
//   - accessTTL: [time.Duration] 访问令牌有效期
//   - refreshTTL: [time.Duration] 刷新令牌有效期
//   - issuer: [string] 签发者标识
//
// 返回说明：
//   - [*TokenManager] 令牌管理器
//   - [error] 参数非法时的错误
//
// 异常情况：
//   - 密钥为空或短于 16 字节：返回错误。短密钥会让 HMAC 可被暴力猜解。
func NewTokenManager(
	secret string,
	accessTTL, refreshTTL time.Duration,
	issuer string,
) (*TokenManager, error) {
	if len(secret) < 16 {
		return nil, fmt.Errorf("令牌签名密钥长度不足，至少需要 16 字节")
	}
	if accessTTL <= 0 || refreshTTL <= 0 {
		return nil, fmt.Errorf("令牌有效期必须大于 0")
	}
	if issuer == "" {
		issuer = "eatc-controlplane"
	}
	return &TokenManager{
		secret:     []byte(secret),
		accessTTL:  accessTTL,
		refreshTTL: refreshTTL,
		issuer:     issuer,
	}, nil
}

// Issue 签发令牌。
//
// 参数说明：
//   - userID: [int64] 用户 ID
//   - username: [string] 用户名
//   - tenantID: [int64] 租户上下文，0 表示平台级身份
//   - permissions: []string 权限码集合
//   - tokenType: [string] 令牌类型（access/refresh）
//   - ttl: [time.Duration] 有效期，为 0 时用类型对应的默认值
//
// 返回说明：
//   - [string] 签名后的 JWT 字符串
//   - [error] 签发失败时的错误
//
// 使用示例：
//
//	>>> tm, _ := auth.NewTokenManager("0123456789abcdef0123", time.Hour, 24*time.Hour, "eatc")
//	>>> tok, err := tm.Issue(1, "admin", 0, []string{"org:tenant:read"}, auth.TokenTypeAccess, 0)
func (m *TokenManager) Issue(
	userID int64,
	username string,
	tenantID int64,
	permissions []string,
	tokenType string,
	ttl time.Duration,
) (string, error) {
	if ttl == 0 {
		switch tokenType {
		case TokenTypeAccess:
			ttl = m.accessTTL
		case TokenTypeRefresh:
			ttl = m.refreshTTL
		default:
			return "", fmt.Errorf("未知令牌类型: %s", tokenType)
		}
	}

	now := time.Now()
	claims := &Claims{
		TenantID:    tenantID,
		Permissions: permissions,
		TokenType:   tokenType,
		Username:    username,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   fmt.Sprintf("%d", userID),
			Issuer:    m.issuer,
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString(m.secret)
	if err != nil {
		return "", fmt.Errorf("令牌签名失败: %w", err)
	}
	return signed, nil
}

// Parse 解析并校验令牌。
//
// 参数说明：
//   - tokenString: [string] JWT 字符串
//   - expectType: [string] 期望的令牌类型，空表示不校验类型
//
// 返回说明：
//   - [*Claims] 令牌载荷
//   - [error] 校验失败时的错误（统一返回 ErrInvalidToken）
//
// 异常情况：
//   - 签名不匹配、格式非法、已过期：返回 ErrInvalidToken。
//   - 令牌类型与期望不符：返回 ErrInvalidToken。
//
// 说明：
//
//	校验算法必须显式限定为 HMAC，防止「alg=none」或
//	把 RS256 的公钥当 HMAC 密钥的降级攻击。
func (m *TokenManager) Parse(
	tokenString, expectType string,
) (*Claims, error) {
	claims := &Claims{}
	token, err := jwt.ParseWithClaims(tokenString, claims,
		func(t *jwt.Token) (any, error) {
			if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("非预期的签名算法: %v", t.Header["alg"])
			}
			return m.secret, nil
		},
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(m.issuer),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidToken, err.Error())
	}
	if !token.Valid {
		return nil, ErrInvalidToken
	}
	if expectType != "" && claims.TokenType != expectType {
		return nil, fmt.Errorf("%w: 令牌类型不匹配", ErrInvalidToken)
	}
	return claims, nil
}

// AccessTTL 返回访问令牌有效期。
//
// 返回说明：
//   - [time.Duration] 有效期
func (m *TokenManager) AccessTTL() time.Duration {
	return m.accessTTL
}

// RefreshTTL 返回刷新令牌有效期。
//
// 返回说明：
//   - [time.Duration] 有效期
func (m *TokenManager) RefreshTTL() time.Duration {
	return m.refreshTTL
}
