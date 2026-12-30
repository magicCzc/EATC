package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// manageHandler 处理管理端的查询类接口（用量、成本、策略、预算、模型、审计）。
//
// 说明：
//
//	这些接口是前端控制台的数据来源，
//	全部走认证 + 权限 + 租户边界三层中间件。
type manageHandler struct {
	// db 是数据库句柄。
	db *store.DB
	// log 是结构化日志器。
	log logger
}

// handleOverview 读取控制台概览指标。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleOverview(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权访问该企业数据", requestID)
		return
	}

	overview, err := h.db.GetOverview(r.Context(), tenantID)
	if err != nil {
		h.log.Error("查询概览指标失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, overview)
}

// handleQueryUsage 查询用量统计。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 查询参数：
//   - tenant_id: [int64] 租户 ID，缺省用当前上下文
//   - subject_type / subject_id: [string/int64] 主体维度
//   - model: [string] 模型标识
//   - from / to: [RFC3339] 时间区间
//   - interval: [string] 时间桶粒度 hour/day
func (h *manageHandler) handleQueryUsage(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	filter, err := h.buildUsageFilter(r, p)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"查询参数不合法: "+err.Error(), requestID)
		return
	}

	stats, err := h.db.QueryUsage(r.Context(), filter)
	if err != nil {
		h.log.Error("查询用量统计失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, stats)
}

// handleListRequestEvents 列出调用事件。
func (h *manageHandler) handleListRequestEvents(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		// IMPORTANT: 租户越权（tenantAccessError）必须返回 403；
		// 其余参数解析错误才是 422。不能把越权混入参数错误，
		// 否则租户主体传 tenant_id=0 会被当作合法参数放行。
		var terr *tenantAccessError
		if errors.As(err, &terr) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				err.Error(), requestID)
			return
		}
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"查询参数不合法: "+err.Error(), requestID)
		return
	}

	events, err := h.db.ListRequestEvents(r.Context(), tenantID,
		queryLimit(r), queryOffset(r),
		queryParam(r, "status"), queryParam(r, "model"))
	if err != nil {
		h.log.Error("查询调用事件失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, events)
}

// handleGetRequestAttempts 查询一次请求的 Fallback 降级链明细。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求（路径参数 request_id）
//
// 返回说明：
//   - [void] 200 + AttemptStep 数组
//
// 说明：
//
//	租户主体只能查自己租户的链路（store 层按 tenantID 强制过滤），
//	链路为空返回空数组而不是 404——「无尝试」本身也是合法状态
//	（如请求在网关层被拒绝、从未到达上游）。
func (h *manageHandler) handleGetRequestAttempts(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	reqID := r.PathValue("request_id")
	if reqID == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 request_id 不能为空", requestID)
		return
	}

	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		// IMPORTANT: 越权必须 403（租户主体探查他人链路的防御点）。
		var terr *tenantAccessError
		if errors.As(err, &terr) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				err.Error(), requestID)
			return
		}
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"查询参数不合法: "+err.Error(), requestID)
		return
	}

	steps, err := h.db.GetRequestAttempts(r.Context(), tenantID, reqID)
	if err != nil {
		h.log.Error("查询尝试链失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, steps)
}

// handleListCostRecords 列出成本明细。
func (h *manageHandler) handleListCostRecords(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		// IMPORTANT: 越权（tenantAccessError）返回 403，
		// 其余才是参数错误 422；越权不能伪装成参数问题。
		var terr *tenantAccessError
		if errors.As(err, &terr) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				err.Error(), requestID)
			return
		}
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"查询参数不合法: "+err.Error(), requestID)
		return
	}

	records, err := h.db.ListCostRecords(r.Context(), tenantID,
		queryLimit(r), queryOffset(r))
	if err != nil {
		h.log.Error("查询成本明细失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, records)
}

// handleListPolicies 列出策略。
func (h *manageHandler) handleListPolicies(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		// IMPORTANT: 越权（tenantAccessError）返回 403，
		// 其余才是参数错误 422；越权不能伪装成参数问题。
		var terr *tenantAccessError
		if errors.As(err, &terr) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				err.Error(), requestID)
			return
		}
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"查询参数不合法: "+err.Error(), requestID)
		return
	}

	policies, err := h.db.ListPolicies(r.Context(), tenantID)
	if err != nil {
		h.log.Error("查询策略列表失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, policies)
}

// handleCreatePolicy 创建策略。
func (h *manageHandler) handleCreatePolicy(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	var req struct {
		// Slug 是策略标识，租户内唯一。
		Slug string `json:"slug"`
		// Name 是显示名。
		Name string `json:"name"`
		// Description 是描述。
		Description string `json:"description"`
		// TenantID 是目标租户，缺省用当前上下文。
		TenantID int64 `json:"tenant_id"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	if req.Slug == "" || req.Name == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"slug 与 name 均不能为空", requestID)
		return
	}

	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		// IMPORTANT: 越权（tenantAccessError）返回 403，
		// 其余才是参数错误 422；越权不能伪装成参数问题。
		var terr *tenantAccessError
		if errors.As(err, &terr) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				err.Error(), requestID)
			return
		}
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"查询参数不合法: "+err.Error(), requestID)
		return
	}
	// 显式指定租户时仍要过边界校验。
	if req.TenantID > 0 {
		if !p.CanAccessTenant(req.TenantID) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				"无权在该企业下创建策略", requestID)
			return
		}
		tenantID = req.TenantID
	}
	if tenantID == 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"创建策略必须指定租户", requestID)
		return
	}

	policy, err := h.db.CreatePolicy(r.Context(), tenantID,
		req.Slug, req.Name, req.Description)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "创建策略失败")
		return
	}
	h.audit(r, p, tenantID, "policy.create", "policy",
		strconv.FormatInt(policy.ID, 10), "")
	writeOK(w, requestID, policy)
}

// handlePublishPolicy 发布策略。
func (h *manageHandler) handlePublishPolicy(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	policyID, err := strconv.ParseInt(r.PathValue("policy_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 policy_id 不是合法整数", requestID)
		return
	}

	policy, err := h.db.GetPolicy(r.Context(), policyID)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "发布策略失败")
		return
	}
	if !p.CanAccessTenant(policy.TenantID) {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权发布该企业的策略", requestID)
		return
	}

	published, err := h.db.PublishPolicy(r.Context(), policyID)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "发布策略失败")
		return
	}
	h.audit(r, p, policy.TenantID, "policy.publish", "policy",
		strconv.FormatInt(policyID, 10), "")
	writeOK(w, requestID, published)
}

// handleListPolicyRules 列出策略规则。
func (h *manageHandler) handleListPolicyRules(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	policyID, err := strconv.ParseInt(r.PathValue("policy_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 policy_id 不是合法整数", requestID)
		return
	}

	policy, err := h.db.GetPolicy(r.Context(), policyID)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "查询策略规则失败")
		return
	}
	if !p.CanAccessTenant(policy.TenantID) {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权查看该企业的策略", requestID)
		return
	}

	rules, err := h.db.ListPolicyRules(r.Context(), policyID)
	if err != nil {
		h.log.Error("查询策略规则失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, rules)
}

// handleCreatePolicyRule 创建策略规则。
func (h *manageHandler) handleCreatePolicyRule(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	policyID, err := strconv.ParseInt(r.PathValue("policy_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 policy_id 不是合法整数", requestID)
		return
	}

	var req struct {
		// SubjectType 是主体类型。
		SubjectType string `json:"subject_type"`
		// SubjectID 是主体 ID。
		SubjectID int64 `json:"subject_id"`
		// Effect 是 allow/deny。
		Effect string `json:"effect"`
		// ModelSlug 作用模型，空表示全部。
		ModelSlug string `json:"model_slug"`
		// EndpointClass 作用端点类别，空表示全部类别。
		//
		// 说明：
		//
		//	取值必须是空串或 8 个合法类别之一，
		//	拼错会被这里挡下——
		//	否则限流规则会「配了但没生效」，
		//	而且要等到流量进来才看得出异常。
		EndpointClass string `json:"endpoint_class"`
		// RPMLimit 是 RPM 上限。
		RPMLimit int `json:"rpm_limit"`
		// TPMLimit 是 TPM 上限。
		TPMLimit int `json:"tpm_limit"`
		// MaxTokens 是单请求最大输出 Token。
		MaxTokens int `json:"max_tokens"`
		// Shadow 是影子模式标记（P6-3）：true = 只记录不拦截。
		Shadow bool `json:"shadow"`
		// Description 是描述。
		Description string `json:"description"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	if req.SubjectType == "" || req.SubjectID == 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"subject_type 与 subject_id 均必填", requestID)
		return
	}
	if req.Effect == "" {
		req.Effect = "allow"
	}
	if req.Effect != "allow" && req.Effect != "deny" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"effect 只能是 allow 或 deny", requestID)
		return
	}
	// 归一化并校验端点类别。
	//
	// WHY 必须在这里挡：
	//   类别拼错若放行，限流规则会「配了但没生效」——
	//   规则躺在配置里看起来正常，直到流量进来才暴露，
	//   排查成本极高。
	//   空串合法（通配全部类别），非法值直接 422。
	endpointClass, ok := store.NormalizePolicyEndpointClass(req.EndpointClass)
	if !ok {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"endpoint_class 取值非法：只能为空串或 chat/embedding/rerank/"+
				"batch/image/audio/moderation/other 之一", requestID)
		return
	}

	policy, err := h.db.GetPolicy(r.Context(), policyID)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "创建策略规则失败")
		return
	}
	if !p.CanAccessTenant(policy.TenantID) {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权修改该企业的策略", requestID)
		return
	}

	rule, err := h.db.CreatePolicyRule(r.Context(), policyID,
		req.SubjectType, req.SubjectID, req.Effect, req.ModelSlug,
		endpointClass, req.RPMLimit, req.TPMLimit, req.MaxTokens,
		req.Shadow, req.Description)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "创建策略规则失败")
		return
	}
	h.audit(r, p, policy.TenantID, "policy_rule.create", "policy_rule",
		strconv.FormatInt(rule.ID, 10), "")
	writeOK(w, requestID, rule)
}

// handleListBudgets 列出预算规则。
func (h *manageHandler) handleListBudgets(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		// IMPORTANT: 越权（tenantAccessError）返回 403，
		// 其余才是参数错误 422；越权不能伪装成参数问题。
		var terr *tenantAccessError
		if errors.As(err, &terr) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				err.Error(), requestID)
			return
		}
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"查询参数不合法: "+err.Error(), requestID)
		return
	}

	budgets, err := h.db.ListBudgets(r.Context(), tenantID)
	if err != nil {
		h.log.Error("查询预算列表失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, budgets)
}

// handleUpsertBudget 设置预算规则。
func (h *manageHandler) handleUpsertBudget(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	var req struct {
		// SubjectType 是主体类型。
		SubjectType string `json:"subject_type"`
		// SubjectID 是主体 ID。
		SubjectID int64 `json:"subject_id"`
		// Class 是请求类别。
		Class string `json:"class"`
		// LimitAmount 是加权 Token 上限。
		LimitAmount int64 `json:"limit_amount"`
		// InheritParents 是否参与 min(parent, child) 继承。
		InheritParents bool `json:"inherit_parents"`
		// Description 是描述。
		Description string `json:"description"`
		// TenantID 是目标租户。
		TenantID int64 `json:"tenant_id"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	if req.SubjectType == "" || req.SubjectID == 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"subject_type 与 subject_id 均必填", requestID)
		return
	}
	if req.Class == "" {
		req.Class = "chat"
	}
	if req.LimitAmount < 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"limit_amount 不能为负数", requestID)
		return
	}

	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		// IMPORTANT: 越权（tenantAccessError）返回 403，
		// 其余才是参数错误 422；越权不能伪装成参数问题。
		var terr *tenantAccessError
		if errors.As(err, &terr) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				err.Error(), requestID)
			return
		}
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"查询参数不合法: "+err.Error(), requestID)
		return
	}
	if req.TenantID > 0 {
		if !p.CanAccessTenant(req.TenantID) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				"无权在该企业下设置预算", requestID)
			return
		}
		tenantID = req.TenantID
	}
	if tenantID == 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"设置预算必须指定租户", requestID)
		return
	}

	budget, err := h.db.UpsertBudget(r.Context(), tenantID,
		req.SubjectType, req.SubjectID, req.Class, req.LimitAmount,
		req.InheritParents, req.Description)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "设置预算失败")
		return
	}
	h.audit(r, p, tenantID, "budget.upsert", "budget",
		strconv.FormatInt(budget.ID, 10), "")
	writeOK(w, requestID, budget)
}

// handleListProviders 列出模型供应商。
func (h *manageHandler) handleListProviders(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	providers, err := h.db.ListProviders(r.Context())
	if err != nil {
		h.log.Error("查询供应商列表失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, providers)
}

// handleListModels 列出逻辑模型。
func (h *manageHandler) handleListModels(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	models, err := h.db.ListModels(r.Context())
	if err != nil {
		h.log.Error("查询模型列表失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, models)
}

// handleListModelDeployments 列出模型部署实例。
func (h *manageHandler) handleListModelDeployments(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	modelID, err := strconv.ParseInt(r.PathValue("model_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 model_id 不是合法整数", requestID)
		return
	}
	deployments, err := h.db.ListModelDeployments(r.Context(), modelID)
	if err != nil {
		h.log.Error("查询模型部署失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, deployments)
}

// handleListAuditLogs 列出审计日志。
func (h *manageHandler) handleListAuditLogs(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		// IMPORTANT: 越权（tenantAccessError）返回 403，
		// 其余才是参数错误 422；越权不能伪装成参数问题。
		var terr *tenantAccessError
		if errors.As(err, &terr) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				err.Error(), requestID)
			return
		}
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"查询参数不合法: "+err.Error(), requestID)
		return
	}

	logs, err := h.db.ListAuditLogs(r.Context(), tenantID,
		queryLimit(r), queryOffset(r))
	if err != nil {
		h.log.Error("查询审计日志失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, logs)
}

// handleListTenantMembers 列出租户成员。
func (h *manageHandler) handleListTenantMembers(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := strconv.ParseInt(r.PathValue("tenant_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 tenant_id 不是合法整数", requestID)
		return
	}
	if !p.CanAccessTenant(tenantID) {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权查看该企业的成员", requestID)
		return
	}

	members, err := h.db.ListTenantMembers(r.Context(), tenantID)
	if err != nil {
		h.log.Error("查询租户成员失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, members)
}

// handleAddMember 添加成员（用户 + 角色绑定）。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 请求体：
//   - username: [string] 用户名，不存在则自动创建
//   - password: [string] 初始密码，新建用户时必填
//   - role: [string] 角色短名，如 tenant_admin
func (h *manageHandler) handleAddMember(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := strconv.ParseInt(r.PathValue("tenant_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 tenant_id 不是合法整数", requestID)
		return
	}
	if !p.CanAccessTenant(tenantID) {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权管理该企业的成员", requestID)
		return
	}

	var req struct {
		// Username 是用户名。
		Username string `json:"username"`
		// Password 是初始密码，新建用户时必填。
		Password string `json:"password"`
		// Role 是角色短名。
		Role string `json:"role"`
		// DisplayName 是显示名。
		DisplayName string `json:"display_name"`
		// Email 是邮箱。
		Email string `json:"email"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	if req.Username == "" || req.Role == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"username 与 role 均不能为空", requestID)
		return
	}

	role, err := h.db.GetRoleBySlug(r.Context(), req.Role)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "查询角色失败")
		return
	}

	// 用户不存在则创建；已存在则直接绑定角色。
	user, _, err := h.db.GetUserByUsername(r.Context(), req.Username)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			writeStoreError(w, err, h.log, requestID, "查询用户失败")
			return
		}
		if req.Password == "" {
			writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
				"新建用户必须提供 password", requestID)
			return
		}
		hash, hashErr := auth.HashPassword(req.Password)
		if hashErr != nil {
			writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
				"密码强度不足: "+hashErr.Error(), requestID)
			return
		}
		user, err = h.db.CreateUser(r.Context(), req.Username, hash,
			req.Email, req.DisplayName)
		if err != nil {
			writeStoreError(w, err, h.log, requestID, "创建用户失败")
			return
		}
	}

	membership, err := h.db.AddMembership(r.Context(), user.ID, tenantID, role.ID)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "添加成员失败")
		return
	}
	h.audit(r, p, tenantID, "member.add", "membership",
		strconv.FormatInt(membership.ID, 10), "")
	writeOK(w, requestID, membership)
}

// handleRemoveMember 移除成员。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 查询参数：
//   - user_id: [int64] 用户 ID
//   - role: [string] 角色短名
func (h *manageHandler) handleRemoveMember(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := strconv.ParseInt(r.PathValue("tenant_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 tenant_id 不是合法整数", requestID)
		return
	}
	if !p.CanAccessTenant(tenantID) {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权管理该企业的成员", requestID)
		return
	}

	q := r.URL.Query()
	userID, err := strconv.ParseInt(q.Get("user_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"查询参数 user_id 不是合法整数", requestID)
		return
	}
	role, err := h.db.GetRoleBySlug(r.Context(), q.Get("role"))
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "查询角色失败")
		return
	}

	if err := h.db.RemoveMembership(r.Context(), userID, tenantID, role.ID); err != nil {
		writeStoreError(w, err, h.log, requestID, "移除成员失败")
		return
	}

	// IMPORTANT: 移除成员后必须吊销该用户的令牌。
	//
	//	权限是签发时刻快照进令牌的，
	//	不移除成员关系的话，
	//	被移除的用户手里的令牌仍带着旧权限，
	//	可以继续访问到令牌自然过期为止。
	//	吊销后他必须重新登录，
	//	新令牌才会反映「已无该角色」的事实。
	//
	//	注意吊销失败不阻断操作：
	//	成员关系已在数据库层面移除，
	//	权限检查走的是实时查询（ListUserPermissions），
	//	令牌里的权限快照只是残留。
	//	吊销失败记日志即可，不该让管理员看到操作失败。
	if _, err := h.db.BumpUserTokenVersion(r.Context(), userID); err != nil {
		h.log.Warn("移除成员后吊销令牌失败", "error", err,
			"user_id", userID)
	}

	h.audit(r, p, tenantID, "member.remove", "membership",
		strconv.FormatInt(userID, 10), "")
	writeOK(w, requestID, map[string]any{"removed": true})
}

// buildUsageFilter 构造用量查询过滤条件。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - p: [*auth.Principal] 当前主体
//
// 返回说明：
//   - [*store.UsageFilter] 过滤条件
//   - [error] 参数不合法时的错误
func (h *manageHandler) buildUsageFilter(
	r *http.Request,
	p *auth.Principal,
) (*store.UsageFilter, error) {
	q := r.URL.Query()

	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		return nil, err
	}

	filter := &store.UsageFilter{
		TenantID:    tenantID,
		SubjectType: q.Get("subject_type"),
		ModelSlug:   q.Get("model"),
		Interval:    q.Get("interval"),
	}

	if raw := q.Get("subject_id"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, err
		}
		filter.SubjectID = id
	}

	from, err := parseTimeParam(q.Get("from"))
	if err != nil {
		return nil, err
	}
	filter.From = from

	to, err := parseTimeParam(q.Get("to"))
	if err != nil {
		return nil, err
	}
	filter.To = to

	return filter, nil
}

// resolveQueryTenant 解析查询目标租户。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - p: [*auth.Principal] 当前主体
//
// 返回说明：
//   - [int64] 租户 ID，0 表示不限（平台管理员未指定时）
//   - [error] 参数不合法时的错误
//
// 说明：
//
//	平台管理员不指定租户时返回 0（查全部）；
//	普通主体始终限定在自己的租户内。
//
// 安全边界（P0 越权修复）：
//
//	显式 tenant_id 参数仅平台管理员可用。租户主体传任意值
//	（包括 0=全平台）一律拒绝，防止通过传 0 绕过租户隔离
//	读到全平台流水。不返回 403 详情，避免泄露租户是否存在。
func (h *manageHandler) resolveQueryTenant(
	r *http.Request,
	p *auth.Principal,
) (int64, error) {
	raw := r.URL.Query().Get("tenant_id")
	if raw == "" {
		// 普通主体锁定在自己的租户。
		if !p.IsPlatformAdmin() {
			return p.TenantID, nil
		}
		return 0, nil
	}
	// IMPORTANT: 租户主体不允许显式指定租户——守卫必须放在
	// 参数解析之前。若先解析后校验，raw="0" 合法解析后经
	// id!=0 短路会直接放行，等于把全平台流水拱手交出。
	if !p.IsPlatformAdmin() {
		return 0, errForbiddenTenant
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, err
	}
	if id != 0 && !p.CanAccessTenant(id) {
		// 越权访问不返回错误详情，避免泄露租户是否存在。
		return 0, errForbiddenTenant
	}
	return id, nil
}

// errForbiddenTenant 表示查询目标租户不可访问。
var errForbiddenTenant = &tenantAccessError{}

type tenantAccessError struct{}

// Error 实现 error 接口。
func (e *tenantAccessError) Error() string {
	return "无权访问该企业数据"
}

// parseTimeParam 解析时间参数。
//
// 参数说明：
//   - raw: [string] RFC3339 或 "2006-01-02" 格式的时间串
//
// 返回说明：
//   - [time.Time] 解析结果，空串返回零值
//   - [error] 格式不合法时的错误
func parseTimeParam(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err == nil {
		return t, nil
	}
	t, err = time.Parse("2006-01-02", raw)
	if err != nil {
		return time.Time{}, err
	}
	return t, nil
}

// queryLimit 读取 limit 查询参数。
//
// 参数说明：
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - [int] 行数上限，缺省或非法时返回 0
func queryLimit(r *http.Request) int {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}
	return n
}

// queryOffset 解析翻页偏移参数。
//
// 参数说明：
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - [int] offset 值；未传或非法时返回 0（从头开始）
//
// 说明：
//
//	非法值静默回退 0 而不是报 422：分页参数是可选项，
//	用户手滑改坏 URL 不应该看到报错页，回到第一页即可。
func queryOffset(r *http.Request) int {
	raw := r.URL.Query().Get("offset")
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// queryParam 取非空查询参数（已去空白）。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - name: [string] 参数名
//
// 返回说明：
//   - [string] 参数值；未传或全空白返回空串
func queryParam(r *http.Request, name string) string {
	return strings.TrimSpace(r.URL.Query().Get(name))
}

// audit 写入一条审计日志。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - p: [*auth.Principal] 操作者
//   - tenantID: [int64] 租户 ID
//   - action: [string] 操作动作
//   - resourceType: [string] 资源类型
//   - resourceID: [string] 资源 ID
//   - detail: [string] 详情 JSON
//
// 说明：
//
//	审计失败只记日志，不阻断业务响应——
//	审计是辅助手段，不能因为它不可用就让主流程失败。
func (h *manageHandler) audit(
	r *http.Request,
	p *auth.Principal,
	tenantID int64,
	action, resourceType, resourceID, detail string,
) {
	if err := h.db.WriteAuditLog(r.Context(), tenantID, p.UserID,
		p.Username, action, resourceType, resourceID, detail); err != nil {
		h.log.Warn("写入审计日志失败", "error", err, "action", action)
	}
}

// registerManageRoutes 注册管理端查询路由。
//
// 参数说明：
//   - mux: [*http.ServeMux] 路由表
//   - h: [*manageHandler] 处理器
//   - tm: [*auth.TokenManager] 令牌管理器
func registerManageRoutes(
	mux *http.ServeMux,
	h *manageHandler,
	tm *auth.TokenManager,
	provider auth.StateProvider,
) {
	// guard 包装：认证 + 权限。
	guard := func(pattern, perm string,
		handler http.HandlerFunc) {
		mux.Handle(pattern,
			authenticate(tm, provider, requirePermission(perm, handler)))
	}

	// 用量与成本。
	guard("GET /api/v1/overview", auth.PermUsageRead, h.handleOverview)
	guard("GET /api/v1/usage/stats", auth.PermUsageRead, h.handleQueryUsage)
	guard("GET /api/v1/usage/events", auth.PermUsageRead,
		h.handleListRequestEvents)
	guard("GET /api/v1/usage/events/{request_id}/attempts", auth.PermUsageRead,
		h.handleGetRequestAttempts)
	guard("GET /api/v1/cost/records", auth.PermCostRead,
		h.handleListCostRecords)

	// 策略。
	guard("GET /api/v1/policies", auth.PermPolicyRead, h.handleListPolicies)
	guard("POST /api/v1/policies", auth.PermPolicyWrite, h.handleCreatePolicy)
	guard("POST /api/v1/policies/{policy_id}/publish", auth.PermPolicyWrite,
		h.handlePublishPolicy)
	guard("GET /api/v1/policies/{policy_id}/rules", auth.PermPolicyRead,
		h.handleListPolicyRules)
	guard("POST /api/v1/policies/{policy_id}/rules", auth.PermPolicyWrite,
		h.handleCreatePolicyRule)

	// 预算。
	guard("GET /api/v1/budgets", auth.PermBudgetRead, h.handleListBudgets)
	guard("POST /api/v1/budgets", auth.PermBudgetWrite, h.handleUpsertBudget)

	// 模型资源。
	guard("GET /api/v1/providers", auth.PermModelRead, h.handleListProviders)
	guard("GET /api/v1/models", auth.PermModelRead, h.handleListModels)
	guard("GET /api/v1/models/{model_id}/deployments", auth.PermModelRead,
		h.handleListModelDeployments)

	// 审计。
	guard("GET /api/v1/audit-logs", auth.PermAuditRead, h.handleListAuditLogs)

	// 成员。
	guard("GET /api/v1/tenants/{tenant_id}/members", auth.PermMemberRead,
		h.handleListTenantMembers)
	guard("POST /api/v1/tenants/{tenant_id}/members", auth.PermMemberWrite,
		h.handleAddMember)
	guard("DELETE /api/v1/tenants/{tenant_id}/members", auth.PermMemberWrite,
		h.handleRemoveMember)
}
