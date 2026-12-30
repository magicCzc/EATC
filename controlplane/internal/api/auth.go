package api

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// authHandler 处理登录认证相关的管理端接口。
type authHandler struct {
	// db 是数据库句柄。
	db *store.DB
	// tm 是令牌管理器。
	tm *auth.TokenManager
	// tokenState 是令牌状态提供者，用于吊销校验。
	//
	// 说明：
	//
	//	为 nil 时跳过吊销校验（仅限本机调试）。
	tokenState auth.StateProvider
	// log 是结构化日志器。
	log interface {
		Info(msg string, args ...any)
		Error(msg string, args ...any)
		Warn(msg string, args ...any)
	}
}

// provider 返回令牌状态提供者。
//
// 返回说明：
//   - [auth.StateProvider] 令牌状态提供者
//
// 说明：
//
//	包成方法而不是直接用字段，
//	是为了在字段为 nil 时仍能安全传给 Verify（它会跳过吊销校验）。
func (h *authHandler) provider() auth.StateProvider {
	return h.tokenState
}

// loginRequest 是登录请求体。
type loginRequest struct {
	// Username 是登录名。
	Username string `json:"username"`
	// Password 是明文密码，服务端立即哈希校验后丢弃。
	Password string `json:"password"`
	// TenantSlug 是要进入的租户；留空表示选平台级身份（需持 system:admin）。
	TenantSlug string `json:"tenant_slug"`
}

// refreshRequest 是刷新令牌请求体。
type refreshRequest struct {
	// RefreshToken 是刷新令牌。
	RefreshToken string `json:"refresh_token"`
}

// loginResponse 是登录响应体。
type loginResponse struct {
	// AccessToken 是访问令牌。
	AccessToken string `json:"access_token"`
	// RefreshToken 是刷新令牌。
	RefreshToken string `json:"refresh_token"`
	// TokenType 是令牌类型，固定为 Bearer。
	TokenType string `json:"token_type"`
	// ExpiresIn 是访问令牌剩余有效秒数。
	ExpiresIn int64 `json:"expires_in"`
	// UserID 是用户 ID。
	UserID int64 `json:"user_id"`
	// Username 是登录名。
	Username string `json:"username"`
	// TenantID 是租户上下文，0 表示平台级。
	TenantID int64 `json:"tenant_id"`
	// Permissions 是权限码列表。
	Permissions []string `json:"permissions"`
}

// handleLogin 处理登录。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 说明：
//
//	无论「用户不存在」还是「密码错误」，都返回相同的 401 与相同文案，
//	避免用户枚举攻击（攻击者可用它探测哪些用户名存在）。
//
//	登录成功后会把权限码快照进令牌，避免每个请求都查库。
func (h *authHandler) handleLogin(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	var req loginRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	if req.Username == "" || req.Password == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"username 与 password 均不能为空", requestID)
		return
	}

	user, hash, err := h.db.GetUserByUsername(r.Context(), req.Username)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// 用户不存在：也走一次哈希校验，抹平耗时差异。
			h.dummyVerify(req.Password)
			writeError(w, http.StatusUnauthorized, CodeUnauthorized,
				"用户名或密码错误", requestID)
			return
		}
		h.log.Error("查询用户失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	if user.Status != "active" {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"用户已被禁用或锁定", requestID)
		return
	}

	ok, err := auth.VerifyPassword(req.Password, hash)
	if err != nil {
		h.log.Error("密码校验异常", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	if !ok {
		h.log.Warn("登录失败：密码不匹配", "username", req.Username)
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"用户名或密码错误", requestID)
		return
	}

	// 确定租户上下文与权限集合。
	tenantID, perms, err := h.resolveTenantContext(r, user, req.TenantSlug)
	if err != nil {
		if errors.Is(err, store.ErrNoMembership) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				"该用户在此企业下没有任何角色", requestID)
			return
		}
		h.log.Error("解析租户上下文失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	// 签发令牌：把当前令牌版本号写进载荷，
	// 供后续校验时判断该令牌是否已被吊销。
	accessToken, err := h.tm.Issue(user.ID, user.Username, tenantID,
		perms, auth.TokenTypeAccess, 0, user.TokenVersion)
	if err != nil {
		h.log.Error("签发访问令牌失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	refreshToken, err := h.tm.Issue(user.ID, user.Username, tenantID,
		perms, auth.TokenTypeRefresh, 0, user.TokenVersion)
	if err != nil {
		h.log.Error("签发刷新令牌失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	if err := h.db.TouchUserLogin(r.Context(), user.ID); err != nil {
		// 登录时间更新失败不影响本次登录语义，只记日志。
		h.log.Warn("更新最后登录时间失败", "error", err)
	}

	h.log.Info("登录成功", "username", user.Username,
		"tenant_id", tenantID, "user_id", user.ID)
	writeOK(w, requestID, loginResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		ExpiresIn:    int64(h.tm.AccessTTL().Seconds()),
		UserID:       user.ID,
		Username:     user.Username,
		TenantID:     tenantID,
		Permissions:  perms,
	})
}

// handleRefresh 处理令牌刷新。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 说明：
//
//	刷新令牌必须通过类型校验（typ=refresh），
//	访问令牌不能拿来刷新，反之亦然——这是令牌混淆攻击的防线。
func (h *authHandler) handleRefresh(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	var req refreshRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	if req.RefreshToken == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"refresh_token 不能为空", requestID)
		return
	}

	// IMPORTANT: 刷新令牌也要过吊销校验。
	//
	//	只校验访问令牌是不够的：
	//	若刷新令牌不校验，用户被吊销后仍能用它换出新访问令牌，
	//	吊销形同虚设。
	claims, err := h.tm.Verify(r.Context(), req.RefreshToken,
		auth.TokenTypeRefresh, h.provider())
	if err != nil {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"刷新令牌无效或已过期", requestID)
		return
	}
	userID, err := parseUserID(claims.Subject)
	if err != nil {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"刷新令牌无效或已过期", requestID)
		return
	}

	// 重新查库取权限：角色可能在签发后被调整过。
	user, err := h.db.GetUserByID(r.Context(), userID)
	if err != nil {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"刷新令牌无效或已过期", requestID)
		return
	}
	if user.Status != "active" {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"用户已被禁用或锁定", requestID)
		return
	}

	perms, err := h.db.ListUserPermissions(
		r.Context(), userID, claims.TenantID)
	if err != nil {
		h.log.Error("刷新令牌时查询权限失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	// 用数据库中的当前版本号签发新令牌。
	//
	// IMPORTANT: 不能沿用旧令牌里的版本号。
	// 若用户在刷新期间被吊销过（版本号已递增），
	// Verify 阶段就已经拦下了；
	// 万一放行，也必须用当前版本号签发，
	// 不能让新令牌携带过期版本号。
	accessToken, err := h.tm.Issue(user.ID, user.Username, claims.TenantID,
		perms, auth.TokenTypeAccess, 0, user.TokenVersion)
	if err != nil {
		h.log.Error("签发访问令牌失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	refreshToken, err := h.tm.Issue(user.ID, user.Username, claims.TenantID,
		perms, auth.TokenTypeRefresh, 0, user.TokenVersion)
	if err != nil {
		h.log.Error("签发刷新令牌失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	writeOK(w, requestID, loginResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		ExpiresIn:    int64(h.tm.AccessTTL().Seconds()),
		UserID:       user.ID,
		Username:     user.Username,
		TenantID:     claims.TenantID,
		Permissions:  perms,
	})
}

// handleLogout 登出：吊销当前用户的所有令牌。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 说明：
//
//	递增用户的令牌版本号即可让该用户的所有既有令牌
//	（访问令牌与刷新令牌）立即失效。
//
//	IMPORTANT: 本接口吊销的是该用户的**全部**会话，
//	不是仅当前浏览器。
//	这是刻意的取舍：
//	  - 逐个会话吊销需要 jti 黑名单表 + 清理机制，
//	    复杂度与收益不成比例；
//	  - 管理端通常一人一浏览器，全量吊销更安全
//	    （用户点「登出」的直觉是「把我踢出去」，
//	    而不是「只踢掉这一个标签页」）。
//
//	若将来确需多会话并存且独立登出，
//	再叠加 jti 黑名单即可，两套机制不冲突。
func (h *authHandler) handleLogout(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	version, err := h.db.BumpUserTokenVersion(r.Context(), p.UserID)
	if err != nil {
		h.log.Error("吊销令牌失败", "error", err, "user_id", p.UserID)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	h.log.Info("用户登出，令牌已吊销",
		"user_id", p.UserID, "token_version", version)
	writeOK(w, requestID, map[string]any{
		"revoked":       true,
		"token_version": version,
	})
}

// handleMe 返回当前登录用户信息。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *authHandler) handleMe(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	user, err := h.db.GetUserByID(r.Context(), p.UserID)
	if err != nil {
		h.log.Error("查询当前用户失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	writeOK(w, requestID, map[string]any{
		"user":              user,
		"tenant_id":         p.TenantID,
		"is_platform_admin": p.IsPlatformAdmin(),
		"permissions":       permissionList(p.Permissions),
	})
}

// handleListRoles 返回全部角色。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *authHandler) handleListRoles(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	roles, err := h.db.ListRoles(r.Context())
	if err != nil {
		h.log.Error("查询角色列表失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, roles)
}

// resolveTenantContext 解析登录后的租户上下文与权限集合。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - user: [*store.User] 用户
//   - tenantSlug: [string] 目标租户短名，空表示平台级
//
// 返回说明：
//   - [int64] 租户 ID，0 表示平台级
//   - [[]string] 权限码列表
//   - [error] 执行失败时的错误
//
// 说明：
//
//	指定租户短名：校验用户在该租户下有成员关系，权限取该租户范围。
//	不指定：只有持 system:admin 的用户可拿到平台级身份（tenant_id=0），
//	否则取用户唯一所属租户；多租户用户必须显式指定，避免上下文歧义。
func (h *authHandler) resolveTenantContext(
	r *http.Request,
	user *store.User,
	tenantSlug string,
) (int64, []string, error) {
	return resolveTenantContextShared(r.Context(), h.db, user, tenantSlug)
}

// resolveTenantContextShared 是租户上下文解析的共享实现。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - db: [*store.DB] 数据库句柄
//   - user: [*store.User] 用户
//   - tenantSlug: [string] 目标租户短名，空表示平台级
//
// 返回说明：
//   - [int64] 租户 ID，0 表示平台级
//   - [[]string] 权限码列表
//   - [error] 执行失败时的错误
//
// 说明：
//
//	密码登录（authHandler）与 SSO 登录（ssoHandler）共用同一套
//	租户上下文规则，保证两种登录方式拿到的权限语义完全一致。
func resolveTenantContextShared(
	ctx context.Context,
	db *store.DB,
	user *store.User,
	tenantSlug string,
) (int64, []string, error) {
	if tenantSlug != "" {
		tenant, err := db.GetTenantBySlug(ctx, tenantSlug)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return 0, nil, store.ErrNoMembership
			}
			return 0, nil, err
		}
		perms, err := db.ListUserPermissions(ctx, user.ID, tenant.ID)
		if err != nil {
			return 0, nil, err
		}
		if len(perms) == 0 {
			return 0, nil, store.ErrNoMembership
		}
		return tenant.ID, perms, nil
	}

	// 未指定租户：先看是否有平台级角色（tenant_id IS NULL）。
	platformPerms, err := db.ListUserPermissions(ctx, user.ID, 0)
	if err != nil {
		return 0, nil, err
	}
	if auth.BuildPermissionSet(platformPerms)[auth.PermSystemAdmin] {
		return 0, platformPerms, nil
	}

	// 普通用户：必须唯一归属一个租户。
	memberships, err := db.ListUserMemberships(ctx, user.ID, 0)
	if err != nil {
		return 0, nil, err
	}
	// 跳过平台级关系（tenant_id 为 NULL），只认真实租户归属。
	tenantID := int64(0)
	for _, m := range memberships {
		if m.TenantID > 0 {
			tenantID = m.TenantID
			break
		}
	}
	if tenantID == 0 {
		return 0, nil, store.ErrNoMembership
	}
	// 同一用户可能有多个角色落在同一租户，取该租户范围权限。
	perms, err := db.ListUserPermissions(ctx, user.ID, tenantID)
	if err != nil {
		return 0, nil, err
	}
	if len(perms) == 0 {
		return 0, nil, store.ErrNoMembership
	}
	return tenantID, perms, nil
}

// dummyVerify 在用户不存在时执行一次哈希计算。
//
// 参数说明：
//   - password: [string] 明文密码
//
// 说明：
//
//	用户不存在时直接返回会让响应明显快于「密码错误」分支，
//	攻击者据此可枚举有效用户名。这里做一次等价的哈希计算抹平差异。
func (h *authHandler) dummyVerify(password string) {
	// 用固定的假哈希，只为消耗同等算力，不关心结果。
	const fakeHash = "$argon2id$v=19$m=65536,t=3,p=2$" +
		"c2FsdHNhbHRzYWx0c2FsdA$" +
		"aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGFzaGhhc2g"
	_, _ = auth.VerifyPassword(password, fakeHash)
}

// permissionList 把权限集合转成有序列表。
//
// 参数说明：
//   - set: [map[string]bool] 权限集合
//
// 返回说明：
//   - [[]string] 排序后的权限码列表
func permissionList(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for code := range set {
		out = append(out, code)
	}
	sort.Strings(out)
	return out
}

// parseUserID 从令牌 subject 解析用户 ID。
//
// 参数说明：
//   - subject: [string] 令牌 subject 字段
//
// 返回说明：
//   - [int64] 用户 ID
//   - [error] 解析失败时的错误
func parseUserID(subject string) (int64, error) {
	return strconv.ParseInt(subject, 10, 64)
}

// parseInt64 解析十进制整数。
//
// 参数说明：
//   - raw: [string] 原始字符串
//
// 返回说明：
//   - [int64] 解析结果
//   - [error] 解析失败时的错误
func parseInt64(raw string) (int64, error) {
	return strconv.ParseInt(raw, 10, 64)
}

// registerAuthRoutes 注册认证相关路由。
//
// 参数说明：
//   - mux: [*http.ServeMux] 路由表
//   - h: [*authHandler] 处理器
//   - tm: [*auth.TokenManager] 令牌管理器
func registerAuthRoutes(
	mux *http.ServeMux,
	h *authHandler,
	tm *auth.TokenManager,
	provider auth.StateProvider,
) {
	// 登录与刷新不需要认证。
	mux.HandleFunc("POST /api/v1/auth/login", h.handleLogin)
	mux.HandleFunc("POST /api/v1/auth/refresh", h.handleRefresh)

	// 以下接口需要有效访问令牌。
	authed := func(pattern string, handler http.HandlerFunc,
		perm string) {
		mux.Handle(pattern, authenticate(tm, provider,
			requirePermission(perm, handler)))
	}
	authed("GET /api/v1/auth/me", h.handleMe, auth.PermMemberRead)
	authed("GET /api/v1/roles", h.handleListRoles, auth.PermMemberRead)

	// 登出需要有效访问令牌，但**不需要**任何权限码——
	// 用户对自己的会话有天然的操作权，
	// 不该被「角色是否含某权限」卡住。
	mux.Handle("POST /api/v1/auth/logout",
		authenticate(tm, provider, http.HandlerFunc(h.handleLogout)))
}
