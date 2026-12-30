package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
)

// contextKey 是请求上下文键的类型。
//
// 说明：
//
//	使用自定义类型避免与其他包的 context key 冲突。
type contextKey string

// principalContextKey 是主体在上下文中的键。
const principalContextKey contextKey = "eatc.principal"

// PrincipalFromContext 从请求上下文取出已认证主体。
//
// 参数说明：
//   - ctx: [context.Context] 请求上下文
//
// 返回说明：
//   - [*auth.Principal] 已认证主体
//   - [bool] 是否存在
//
// 使用示例：
//
//	>>> p, ok := api.PrincipalFromContext(r.Context())
//	>>> if ok { fmt.Println(p.Username) }
func PrincipalFromContext(ctx context.Context) (*auth.Principal, bool) {
	p, ok := ctx.Value(principalContextKey).(*auth.Principal)
	return p, ok
}

// withPrincipal 把主体写入上下文。
//
// 参数说明：
//   - ctx: [context.Context] 父上下文
//   - p: [*auth.Principal] 主体
//
// 返回说明：
//   - [context.Context] 带主体的上下文
func withPrincipal(ctx context.Context, p *auth.Principal) context.Context {
	return context.WithValue(ctx, principalContextKey, p)
}

// authenticate 是认证中间件：校验 Bearer 令牌并把主体写入上下文。
//
// 参数说明：
//   - tm: [*auth.TokenManager] 令牌管理器
//   - provider: [auth.StateProvider] 令牌状态提供者，为 nil 时跳过吊销校验
//   - next: [http.Handler] 后续处理器
//
// 返回说明：
//   - [http.Handler] 带认证的处理器
//
// 说明：
//
//	缺少令牌、令牌格式非法、令牌过期、令牌已被吊销、
//	用户已被禁用都返回 401，
//	统一错误文案「未认证或令牌已过期」，不透露具体原因（避免信息泄露）。
//
//	IMPORTANT: 吊销与状态校验是**每次请求都做**的。
//	这意味着每个管理端请求会多一次数据库查询。
//	取舍理由：控制面是管理端 API（人工操作、低 QPS），
//	不是数据面热路径；用一点查询代价换取
//	「禁用/改密/登出即刻生效」的安全语义是值得的。
//	若将来控制面 QPS 涨到需要缓存的程度，
//	可以在 provider 内部加短 TTL 缓存，
//	但**不得**改成放行——吊销失效会让安全机制形同虚设。
func authenticate(
	tm *auth.TokenManager,
	provider auth.StateProvider,
	next http.Handler,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get("X-Request-Id")

		token := extractBearerToken(r)
		if token == "" {
			writeError(w, http.StatusUnauthorized, CodeUnauthorized,
				"未认证或令牌已过期", requestID)
			return
		}

		// Verify 在签名校验之外还会查库判断令牌是否被吊销、
		// 用户是否仍可登录。
		claims, err := tm.Verify(r.Context(), token,
			auth.TokenTypeAccess, provider)
		if err != nil {
			writeError(w, http.StatusUnauthorized, CodeUnauthorized,
				"未认证或令牌已过期", requestID)
			return
		}

		userID, err := parseUserID(claims.Subject)
		if err != nil {
			writeError(w, http.StatusUnauthorized, CodeUnauthorized,
				"未认证或令牌已过期", requestID)
			return
		}

		principal := &auth.Principal{
			UserID:      userID,
			Username:    claims.Username,
			TenantID:    claims.TenantID,
			Permissions: auth.BuildPermissionSet(claims.Permissions),
			TokenType:   claims.TokenType,
		}
		next.ServeHTTP(w, r.WithContext(withPrincipal(r.Context(), principal)))
	})
}

// requirePermission 是权限校验中间件。
//
// 参数说明：
//   - code: [string] 需要的权限码
//   - next: [http.Handler] 后续处理器
//
// 返回说明：
//   - [http.Handler] 带权限校验的处理器
//
// 说明：
//
//	权限不足返回 403，与 401（未认证）严格区分：
//	401 表示「你是谁我不知道」，403 表示「我知道你是谁，但你不能做这件事」。
func requirePermission(code string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get("X-Request-Id")
		p, ok := PrincipalFromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, CodeUnauthorized,
				"未认证或令牌已过期", requestID)
			return
		}
		if !p.HasPermission(code) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				"权限不足，需要: "+code, requestID)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireTenantAccess 是租户边界校验中间件。
//
// 参数说明：
//   - next: [http.Handler] 后续处理器
//
// 返回说明：
//   - [http.Handler] 带租户校验的处理器
//
// 说明：
//
//	从路径参数 tenant_id 取目标租户，校验当前主体是否有权访问。
//	平台管理员（system:admin）可跨租户，普通主体只能访问自己的租户。
//
//	这一步是 PRD 的硬性要求——防止 A 企业的管理员读到 B 企业的数据。
func requireTenantAccess(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get("X-Request-Id")
		p, ok := PrincipalFromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, CodeUnauthorized,
				"未认证或令牌已过期", requestID)
			return
		}

		raw := r.PathValue("tenant_id")
		if raw == "" {
			// 路径没有租户维度（如主体链路查询），交给后续处理。
			next.ServeHTTP(w, r)
			return
		}

		tenantID, err := parseInt64(raw)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
				"路径参数 tenant_id 不是合法整数: "+raw, requestID)
			return
		}

		if !p.CanAccessTenant(tenantID) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				"无权访问该企业数据", requestID)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// extractBearerToken 从请求头提取 Bearer 令牌。
//
// 参数说明：
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - [string] 令牌字符串；没有有效令牌时返回空串
//
// 说明：
//
//	大小写不敏感匹配 "Bearer " 前缀，
//	与 RFC 6750 的要求一致（认证方案名大小写不敏感）。
func extractBearerToken(r *http.Request) string {
	header := r.Header.Get("Authorization")
	if header == "" {
		return ""
	}
	const prefix = "bearer "
	if len(header) <= len(prefix) {
		return ""
	}
	if !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
}
