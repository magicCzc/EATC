package api

// SSO OIDC 登录处理器（P2-4）。
//
// 三个端点（均不需要 JWT——它们本身就是登录入口）：
//
//	GET /api/v1/auth/sso/status    前端探测 SSO 是否启用（决定是否显示按钮）
//	GET /api/v1/auth/sso/login     生成 state 写 cookie，302 跳转 IdP
//	GET /api/v1/auth/sso/callback  IdP 回跳：验 state → 换 token → 验签 →
//	                               JIT 建号 → 签发自有 JWT → 302 回前端
//
// 会话融合（与用户确认的方案）：SSO 只回答「你是谁」，
// 验证通过后签发控制面自有 JWT，与密码登录完全同构——
// 前端 /login 接收 token 的逻辑零改动。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/sso"
	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// stateCookieName 是防 CSRF state 的 cookie 名。
const stateCookieName = "eatc_sso_state"

// stateCookieTTL 是 state cookie 的有效期。
//
// 说明：
//
//	用户在 IdP 登录页停留超过这个时间，回调会因 state 过期被拒，
//	重新点一次登录即可。10 分钟是常见 IdP 登录时长的合理上限。
const stateCookieTTL = 10 * time.Minute

// ssoHandler 承载 SSO 登录流程的处理器。
type ssoHandler struct {
	// db 是数据库句柄。
	db *store.DB
	// tm 是令牌管理器（签发自有 JWT）。
	tm *auth.TokenManager
	// server 是 Server 的引用——client 字段由 WithSSOClient 延迟赋值，
	// handler 每次请求时读取 ssoClient() 确保拿到最新值。
	server *Server
	// log 是结构化日志器。
	log *slog.Logger
}

// client 返回当前生效的 OIDC 客户端（可能为 nil）。
func (h *ssoHandler) client() *sso.Client {
	if h.server == nil {
		return nil
	}
	return h.server.ssoClient
}

// registerSSORoutes 注册 SSO 路由。
func registerSSORoutes(
	mux *http.ServeMux,
	h *ssoHandler,
) {
	mux.HandleFunc("GET /api/v1/auth/sso/status", h.handleStatus)
	mux.HandleFunc("GET /api/v1/auth/sso/login", h.handleLoginStart)
	mux.HandleFunc("GET /api/v1/auth/sso/callback", h.handleCallback)
}

// handleStatus 返回 SSO 启用状态（前端据此显示/隐藏按钮）。
func (h *ssoHandler) handleStatus(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	writeOK(w, requestID, map[string]any{
		"enabled": h.client().Enabled(),
	})
}

// handleLoginStart 发起 SSO 登录：生成 state → 写 cookie → 302 跳 IdP。
func (h *ssoHandler) handleLoginStart(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	if !h.client().Enabled() {
		writeError(w, http.StatusNotFound, CodeNotFound,
			"SSO 未启用", requestID)
		return
	}

	// 生成随机 state：防 CSRF 的核心防线。
	state, err := sso.NewState()
	if err != nil {
		h.log.Error("生成 state 失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	authURL, err := h.client().BuildAuthURL(state)
	if err != nil {
		h.log.Error("构建授权 URL 失败", "error", err)
		writeError(w, http.StatusBadGateway, CodeInternal,
			"身份源不可达", requestID)
		return
	}

	// state 写 HttpOnly cookie：回调时比对，浏览器 JS 无法读取伪造。
	http.SetCookie(w, &http.Cookie{
		Name:     stateCookieName,
		Value:    state,
		Path:     "/api/v1/auth/sso/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(stateCookieTTL.Seconds()),
	})

	// 记录登录发起（审计线索）。
	h.log.Info("SSO 登录发起", "request_id", requestID)
	http.Redirect(w, r, authURL, http.StatusFound)
}

// handleCallback 处理 IdP 回跳，完成登录闭环。
//
// 流程：校验 state → 授权码换 id_token → JWKS 验签 →
// JIT 建号/找用户 → 签发自有 JWT → 302 回前端并把 token 放在
// URL fragment（#token=...，fragment 不会进服务器日志与 Referer）。
func (h *ssoHandler) handleCallback(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")

	// 第零步：前置校验（IdP 可能回传 error）。
	if errParam := r.URL.Query().Get("error"); errParam != "" {
		h.log.Warn("SSO 登录被 IdP 拒绝", "error", errParam,
			"detail", r.URL.Query().Get("error_description"))
		redirectSSOFailure(w, r, "IdP 拒绝登录: "+errParam)
		return
	}
	code := r.URL.Query().Get("code")
	returnedState := r.URL.Query().Get("state")
	if code == "" || returnedState == "" {
		redirectSSOFailure(w, r, "回调缺少 code 或 state")
		return
	}

	// 第一步：校验 state（防 CSRF）。
	cookie, err := r.Cookie(stateCookieName)
	if err != nil || cookie.Value == "" || cookie.Value != returnedState {
		h.log.Warn("SSO state 校验失败", "request_id", requestID)
		redirectSSOFailure(w, r, "登录会话校验失败，请重试")
		return
	}
	// 一次性使用：立刻清掉 cookie，防止重放。
	http.SetCookie(w, &http.Cookie{
		Name:     stateCookieName,
		Value:    "",
		Path:     "/api/v1/auth/sso/",
		HttpOnly: true,
		MaxAge:   -1,
	})

	// 第二步：授权码换取 + id_token 验签。
	claims, err := h.client().Exchange(r.Context(), code)
	if err != nil {
		// 授权码只能用一次：IdP 报错时提示用户重新登录。
		h.log.Warn("SSO 授权码交换失败", "error", err, "request_id", requestID)
		redirectSSOFailure(w, r, "身份验证失败，请重新登录")
		return
	}

	// 第三步：找用户或 JIT 建号。
	user, err := h.resolveSSOUser(r.Context(), claims)
	if err != nil {
		h.log.Error("解析 SSO 用户失败", "error", err, "request_id", requestID)
		redirectSSOFailure(w, r, "账号开通失败，请联系管理员")
		return
	}
	if user.Status != "active" {
		redirectSSOFailure(w, r, "账号已被禁用")
		return
	}

	// 第四步：确定租户上下文并签发自有 JWT（与密码登录同构）。
	tenantID, perms, err := resolveTenantContextShared(r.Context(), h.db, user, "")
	if err != nil {
		if errors.Is(err, store.ErrNoMembership) {
			redirectSSOFailure(w, r, "该账号未配置任何访问权限")
			return
		}
		h.log.Error("解析租户上下文失败", "error", err, "request_id", requestID)
		redirectSSOFailure(w, r, "服务内部错误")
		return
	}

	accessToken, err := h.tm.Issue(user.ID, user.Username, tenantID,
		perms, auth.TokenTypeAccess, 0, user.TokenVersion)
	if err != nil {
		h.log.Error("签发访问令牌失败", "error", err)
		redirectSSOFailure(w, r, "服务内部错误")
		return
	}
	refreshToken, err := h.tm.Issue(user.ID, user.Username, tenantID,
		perms, auth.TokenTypeRefresh, 0, user.TokenVersion)
	if err != nil {
		h.log.Error("签发刷新令牌失败", "error", err)
		redirectSSOFailure(w, r, "服务内部错误")
		return
	}

	_ = h.db.TouchUserLogin(r.Context(), user.ID)
	h.log.Info("SSO 登录成功", "username", user.Username,
		"user_id", user.ID, "tenant_id", tenantID, "request_id", requestID)

	// 回前端：token 放 URL fragment（#token=...&refresh=...）。
	// IMPORTANT: fragment 不会发到服务器（不出现在访问日志/Referer），
	// 前端登录页读取 location.hash 后立即清掉。
	frontRedirect(w, r, accessToken, refreshToken)
}

// resolveSSOUser 按 (issuer, subject) 找绑定用户；没有则 JIT 建号。
func (h *ssoHandler) resolveSSOUser(
	ctx context.Context,
	claims *sso.IDTokenClaims,
) (*store.User, error) {
	cfg := h.client().Config()
	issuer := cfg.Issuer

	// 先查已有绑定。
	existing, err := h.db.GetSSOIdentity(ctx, issuer, claims.Subject)
	if err == nil {
		return h.db.GetUserByID(ctx, existing.UserID)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}

	// 首次登录：JIT 建号。
	// 用户名加前缀，避免与本地账号（可能同名）冲突。
	username := fmt.Sprintf("sso_%s", claims.Subject)
	if len(username) > 60 {
		username = username[:60]
	}
	roleSlug := cfg.DefaultRoleSlug
	if roleSlug == "" {
		roleSlug = "tenant_viewer"
	}
	var tenantID int64
	if cfg.DefaultTenantSlug != "" {
		tenant, err := h.db.GetTenantBySlug(ctx, cfg.DefaultTenantSlug)
		if err != nil {
			return nil, fmt.Errorf("查询默认租户 %s 失败: %w", cfg.DefaultTenantSlug, err)
		}
		tenantID = tenant.ID
	}

	user, err := h.db.CreateSSOUser(ctx, username, claims.Email,
		claims.Name, roleSlug, tenantID)
	if err != nil {
		// 并发首登可能撞唯一约束：查一次绑定再试。
		existing2, err2 := h.db.GetSSOIdentity(ctx, issuer, claims.Subject)
		if err2 == nil {
			return h.db.GetUserByID(ctx, existing2.UserID)
		}
		return nil, err
	}

	// 建身份绑定。
	if err := h.db.CreateSSOIdentity(ctx, &store.SSOIdentity{
		Issuer:      issuer,
		Subject:     claims.Subject,
		UserID:      user.ID,
		Email:       claims.Email,
		DisplayName: claims.Name,
	}); err != nil && !errors.Is(err, store.ErrConflict) {
		return nil, err
	}
	return user, nil
}

// redirectSSOFailure 把失败信息带回前端登录页（前端展示错误）。
func redirectSSOFailure(w http.ResponseWriter, r *http.Request, msg string) {
	target := "/login?sso_error=" + urlQueryEscape(msg)
	http.Redirect(w, r, target, http.StatusFound)
}

// frontRedirect 把签发的 token 通过 fragment 交给前端。
func frontRedirect(
	w http.ResponseWriter,
	r *http.Request,
	accessToken, refreshToken string,
) {
	target := "/login#token=" + urlQueryEscape(accessToken) +
		"&refresh=" + urlQueryEscape(refreshToken)
	http.Redirect(w, r, target, http.StatusFound)
}

// urlQueryEscape 安全编码 URL 片段值。
func urlQueryEscape(s string) string {
	// QueryEscape 会对空格产生 + 号，fragment 场景用 PathEscape 更稳
	//（不会编码 / 但会编码空格与特殊字符）。token 是 base64URL 安全字符，
	// 两者结果一致；错误消息可能含中文与空格，必须编码。
	return url.PathEscape(s)
}
