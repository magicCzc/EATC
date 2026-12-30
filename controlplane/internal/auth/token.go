package auth

import (
	"context"
	"errors"
	"fmt"
	"strconv"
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
	// ClaimTokenVersion 是签发时刻的令牌版本号。
	//
	// 说明：
	//
	//	与数据库 users.token_version 对应：
	//	校验时若两者不一致，说明该令牌已被吊销。
	//
	//	存量令牌没有这个声明，解析后为 0，
	//	与迁移后的默认版本号 0 相等，故继续有效——
	//	升级不会让所有人瞬间掉线。
	ClaimTokenVersion = "ver"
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
	// TokenVersion 是签发时刻的令牌版本号。
	//
	// 说明：
	//
	//	用于吊销校验：与数据库中的当前版本号不一致，
	//	说明该令牌已被显式吊销（登出、改密、禁用等）。
	TokenVersion int64 `json:"ver,omitempty"`

	// jwt.RegisteredClaims 提供标准声明。
	jwt.RegisteredClaims
}

// ErrTokenRevoked 表示令牌已被吊销。
//
// 说明：
//
//	与 ErrInvalidToken 分开：
//	调用方据此可以区分「令牌本身有问题（签名错、过期）」
//	与「令牌有效但被主动作废」，
//	前者可能是攻击流量，后者是正常的生命周期管理。
var ErrTokenRevoked = errors.New("令牌已被吊销")

// ErrUserInactive 表示用户已被禁用或锁定。
//
// 说明：
//
//	用户在令牌有效期内被禁用时，其令牌必须立即失效。
//	这是安全刚需：禁用动作若拦不住已在用的人，就形同虚设。
var ErrUserInactive = errors.New("用户已被禁用或锁定")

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
//   - tokenVersion: [int64] 签发时刻的令牌版本号，写入载荷供吊销校验
//
// 返回说明：
//   - [string] 签名后的 JWT 字符串
//   - [error] 签发失败时的错误
//
// 使用示例：
//
//	>>> tm, _ := auth.NewTokenManager("0123456789abcdef0123", time.Hour, 24*time.Hour, "eatc")
//	>>> tok, err := tm.Issue(1, "admin", 0, []string{"org:tenant:read"}, auth.TokenTypeAccess, 0, 0)
//
// 说明：
//
//	tokenVersion 由调用方从数据库读取后传入。
//	放在调用方而非内部查询，是为了让签发路径保持无数据库依赖——
//	auth 包不该知道数据库的存在。
func (m *TokenManager) Issue(
	userID int64,
	username string,
	tenantID int64,
	permissions []string,
	tokenType string,
	ttl time.Duration,
	tokenVersion int64,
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
		// 写入版本号：校验时与数据库当前值比对，不一致即已吊销。
		TokenVersion: tokenVersion,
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

// TokenState 是令牌校验所需的外部状态。
//
// 说明：
//
//	由调用方（通常是存储层）提供，
//	auth 包据此判断令牌是否仍可使用。
type TokenState struct {
	// Active 表示用户是否仍可登录。
	Active bool
	// TokenVersion 是数据库中当前的令牌版本号。
	TokenVersion int64
}

// StateProvider 提供令牌校验所需的外部状态。
//
// 说明：
//
//	抽象成接口而不是直接依赖数据库：
//	auth 包保持无存储依赖，
//	既便于单测（塞个假实现即可），
//	也避免出现「auth → store → auth」的循环依赖。
type StateProvider interface {
	// TokenStateOf 返回指定用户的令牌状态。
	//
	// 参数说明：
	//   - ctx: [context.Context] 上下文
	//   - userID: [int64] 用户 ID
	//
	// 返回说明：
	//   - [TokenState] 令牌状态
	//   - [error] 查询失败时的错误
	TokenStateOf(
		ctx context.Context,
		userID int64,
	) (TokenState, error)
}

// Verify 解析令牌并校验其是否仍可使用。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tokenString: [string] JWT 字符串
//   - expectType: [string] 期望的令牌类型，空表示不校验类型
//   - provider: [StateProvider] 外部状态提供者，为 nil 时跳过吊销校验
//
// 返回说明：
//   - [*Claims] 令牌载荷
//   - [error] 校验失败时的错误
//
// 异常情况：
//   - 签名不匹配、格式非法、已过期：返回 ErrInvalidToken。
//   - 令牌类型与期望不符：返回 ErrInvalidToken。
//   - 用户已被禁用或锁定：返回 ErrUserInactive。
//   - 令牌版本号与数据库不一致（已被吊销）：返回 ErrTokenRevoked。
//   - 查询外部状态失败：返回该错误（不放行）。
//
// 说明：
//
//	这是带吊销校验的完整校验入口，
//	管理端每个受保护请求都应走这里。
//
//	WHY 外部状态失败时不放行（fail-closed）：
//	查不到状态就无法判断令牌是否被吊销，
//	此时放行等于把「数据库抖动」变成「安全后门」——
//	攻击者只要让查询失败就能绕过吊销。
//	宁可拒绝一次合法请求，也不能让吊销机制形同虚设。
func (m *TokenManager) Verify(
	ctx context.Context,
	tokenString, expectType string,
	provider StateProvider,
) (*Claims, error) {
	claims, err := m.Parse(tokenString, expectType)
	if err != nil {
		return nil, err
	}
	if provider == nil {
		// 未配置状态提供者：只做签名与类型校验。
		// 仅供单测与「不需要吊销」的场景使用。
		return claims, nil
	}

	userID, err := strconv.ParseInt(claims.Subject, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: 令牌主体非法", ErrInvalidToken)
	}

	state, err := provider.TokenStateOf(ctx, userID)
	if err != nil {
		// fail-closed：查不到状态就拒绝。
		return nil, fmt.Errorf("查询令牌状态失败: %w", err)
	}
	if !state.Active {
		return nil, ErrUserInactive
	}
	if state.TokenVersion != claims.TokenVersion {
		return nil, ErrTokenRevoked
	}
	return claims, nil
}
