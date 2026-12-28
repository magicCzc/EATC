package api

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// dataplaneHandler 处理「控制面 → 数据面」的规则下发接口。
//
// 说明：
//
//	与 ingest 相同的鉴权模型：网关不是「用户」，走服务令牌而非 JWT。
//	令牌校验用恒定时间比较，防止通过响应时间差逐字节猜测。
type dataplaneHandler struct {
	// db 是数据库句柄。
	db *store.DB
	// log 是结构化日志器。
	log interface {
		Info(msg string, args ...any)
		Error(msg string, args ...any)
		Warn(msg string, args ...any)
	}
	// serviceToken 是服务令牌。
	//
	// IMPORTANT: 与 ingestHandler 相同，必须持指针——
	// 路由注册早于 WithServiceToken 设置，存值会固化空串。
	serviceToken *string
}

// registerDataplaneRoutes 注册数据面规则下发路由。
//
// 参数说明：
//   - mux: [*http.ServeMux] 路由表
//   - h: [*dataplaneHandler] 处理器
func registerDataplaneRoutes(mux *http.ServeMux, h *dataplaneHandler) {
	// 网关拉取额度规则：服务令牌鉴权，不走用户 JWT。
	mux.Handle("GET /api/v1/dataplane/quota-rules", http.HandlerFunc(h.handleQuotaRules))
	// 网关拉取策略规则（TPM/RPM 限流）：同令牌，同 fail-close 语义。
	mux.Handle("GET /api/v1/dataplane/policy-rules", http.HandlerFunc(h.handlePolicyRules))
	// 网关拉取路由规则（多部署 Fallback 与权重）：同令牌，同 fail-close 语义。
	mux.Handle("GET /api/v1/dataplane/route-rules", http.HandlerFunc(h.handleRouteRules))
	// 凭证目录下发：数据面据此判定「这个凭证是不是我们签发过、且现在还有效」。
	//
	// IMPORTANT: 只下发哈希，不下发明文。
	mux.Handle("GET /api/v1/dataplane/credential-catalog",
		http.HandlerFunc(h.handleCredentialCatalog))
	// 禁用智能体名单下发：数据面据此熔断被禁用的智能体调用。
	//
	// IMPORTANT: 只下发「已禁用」的智能体，是例外清单而非许可清单。
	// 数据面默认放行，只有出现在名单里的才拒绝——
	// 这样「控制面没下发」与「控制面说没问题」在数据面看来一致，
	// 名单为空时不会误杀全部流量。
	mux.Handle("GET /api/v1/dataplane/agent-blocklist",
		http.HandlerFunc(h.handleAgentBlocklist))
}

// handleQuotaRules 返回当前生效的额度规则集。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 说明：
//
//	响应是 writeOK 的统一信封 {"code":0,"data":{...}}，
//	网关侧解析 data 字段得到规则集。
//	规则集每次请求实时装配（凭证 + 主体链 + 预算都是小表），
//	不做缓存——预算改完立刻可被网关拉到。
func (h *dataplaneHandler) handleQuotaRules(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")

	if !h.checkServiceToken(r) {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"服务令牌无效", requestID)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	ruleset, err := h.db.BuildQuotaRules(ctx)
	if err != nil {
		h.log.Error("装配额度规则集失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"装配额度规则集失败", requestID)
		return
	}

	h.log.Info("额度规则集已下发",
		"revision", ruleset.Revision, "rules", len(ruleset.Rules))
	writeOK(w, requestID, ruleset)
}

// handlePolicyRules 返回当前生效的策略规则集（TPM/RPM 限流）。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 说明：
//
//	与 handleQuotaRules 同构：服务令牌鉴权 + 实时装配 + 统一信封。
//	规则集每次请求实时装配（published 策略是小表），
//	不做缓存——策略发布后立刻可被网关拉到。
func (h *dataplaneHandler) handlePolicyRules(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")

	if !h.checkServiceToken(r) {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"服务令牌无效", requestID)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	ruleset, err := h.db.BuildPolicyRules(ctx)
	if err != nil {
		h.log.Error("装配策略规则集失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"装配策略规则集失败", requestID)
		return
	}

	h.log.Info("策略规则集已下发",
		"revision", ruleset.Revision, "rules", len(ruleset.Rules))
	writeOK(w, requestID, ruleset)
}

// handleRouteRules 返回当前生效的路由规则集（多部署 Fallback 与权重）。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 说明：
//
//	与 handlePolicyRules 同构：服务令牌鉴权 + 实时装配 + 统一信封。
//	规则集每次请求实时装配（模型与部署都是小表），
//	不做缓存——部署改完立刻可被网关拉到。
func (h *dataplaneHandler) handleRouteRules(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")

	if !h.checkServiceToken(r) {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"服务令牌无效", requestID)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	ruleset, err := h.db.BuildRouteRules(ctx)
	if err != nil {
		h.log.Error("装配路由规则集失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"装配路由规则集失败", requestID)
		return
	}

	h.log.Info("路由规则集已下发",
		"revision", ruleset.Revision, "routes", len(ruleset.Routes))
	writeOK(w, requestID, ruleset)
}

// handleCredentialCatalog 下发生效凭证目录。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - 无（结果写入响应）
//
// 异常情况：
//   - 服务令牌无效：返回 401
//   - 数据库查询失败：返回 500
//
// 说明：
//
//	数据面拿到目录后即可判定调用方凭证是否真实有效，
//	这是「入口强制鉴权」的数据来源。
//
// IMPORTANT: 目录只含哈希，绝不含明文。
// 数据面即使被完全攻破，也无法从目录反推出任何一把可用密钥。
func (h *dataplaneHandler) handleCredentialCatalog(
	w http.ResponseWriter,
	r *http.Request,
) {
	requestID := r.Header.Get("X-Request-Id")

	if !h.checkServiceToken(r) {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"服务令牌无效", requestID)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	catalog, err := h.db.BuildCredentialCatalog(ctx)
	if err != nil {
		h.log.Error("装配凭证目录失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"装配凭证目录失败", requestID)
		return
	}

	h.log.Info("凭证目录已下发",
		"revision", catalog.Revision, "entries", len(catalog.Entries))
	writeOK(w, requestID, catalog)
}

// handleAgentBlocklist 下发已禁用智能体名单。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - 无（结果写入响应）
//
// 异常情况：
//   - 服务令牌无效：返回 401
//   - 数据库查询失败：返回 500
//
// 说明：
//
//	这是「熔断干预」的数据来源：控制台把智能体禁用后，
//	数据面在下一个轮询周期内开始拒绝该智能体的调用。
//
//	熔断生效时延 = 一个轮询周期，与凭证吊销的时延同源。
//	需要秒级熔断的场景应调小轮询周期，而不是引入推送通道。
func (h *dataplaneHandler) handleAgentBlocklist(
	w http.ResponseWriter,
	r *http.Request,
) {
	requestID := r.Header.Get("X-Request-Id")

	if !h.checkServiceToken(r) {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"服务令牌无效", requestID)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	blocklist, err := h.db.BuildAgentBlocklist(ctx)
	if err != nil {
		h.log.Error("装配禁用智能体名单失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"装配禁用智能体名单失败", requestID)
		return
	}

	h.log.Info("禁用智能体名单已下发",
		"revision", blocklist.Revision, "entries", len(blocklist.Entries))
	writeOK(w, requestID, blocklist)
}

// checkServiceToken 校验服务令牌。
//
// 参数说明：
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - [bool] 令牌是否有效
//
// 异常情况：
//   - 未配置服务令牌：拒绝所有请求（fail-close，与 ingest 一致）
func (h *dataplaneHandler) checkServiceToken(r *http.Request) bool {
	token := ""
	if h.serviceToken != nil {
		token = *h.serviceToken
	}
	if token == "" {
		// 未配置服务令牌时禁用下发入口，而不是放行所有请求。
		return false
	}
	provided := strings.TrimSpace(r.Header.Get("X-Eatc-Service-Token"))
	if provided == "" {
		return false
	}
	return subtle.ConstantTimeCompare(
		[]byte(provided), []byte(token),
	) == 1
}
