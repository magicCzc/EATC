// Package api —— 智能体治理接口层。
//
// 职责：暴露智能体注册表、行为审计流水与行为统计的读写接口。
//
// 市场依据（这个域为什么存在）：
//
//	信通院《智能体治理研究报告(2026)》提出核心方法论——
//	「治理锚点从『审批一个服务』转向『标识每一个运行中的智能体』」，
//	要求事中透明披露、全程日志留痕、实时监测、熔断干预、人在回环；
//	Gartner《Agentic AI Governance Requires More Than Policies》
//	进一步要求建立 agent 身份平台与非人身份框架。
//
//	本接口是这套方法论在 EATC 里的落点：
//	注册表给每个智能体一个可审计的标识（slug + 租户归属），
//	审计流水记录「哪个智能体在什么时候对什么做了什么、结果如何」。
//
// 权限模型：
//
//	读接口要求 agent:read，写接口要求 agent:write，
//	与 0013_agent_governance.sql 中的权限种子一一对应。
//
// 租户边界：
//
//	租户主体不传 tenant_id 时锁定自己的租户；
//	平台管理员不传 tenant_id 时是全平台视图；
//	显式传 tenant_id 时一律校验 CanAccessTenant。
package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// agentCreateRequest 是注册智能体的请求体。
type agentCreateRequest struct {
	// Slug 是租户内唯一的智能体标识（非人身份的载体）。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// Description 是描述。
	Description string `json:"description"`
	// OwnerUserID 是归属人用户 ID，0 表示暂不指定。
	OwnerUserID int64 `json:"owner_user_id"`
	// AgentType 是类型：chat/planner/tool_use，缺省按 chat。
	AgentType string `json:"agent_type"`
	// DeclaredScopes 是声明的权限范围。
	//
	// NOTE: 声明不等于授权——真正的放行仍由策略与网关裁决，
	// 这里只是把智能体「自述要做什么」记录下来，供审计比对。
	DeclaredScopes []string `json:"declared_scopes"`
	// ModelSlug 是使用的模型标识，空表示未指定。
	ModelSlug string `json:"model_slug"`
	// TenantID 是目标租户，缺省用当前上下文。
	TenantID int64 `json:"tenant_id"`
}

// agentUpdateRequest 是更新智能体的请求体。
//
// 说明：
//
//	指针字段区分「没传」（保持原值）与「显式传空」（清空）。
type agentUpdateRequest struct {
	// Name 是新名称，nil 表示不修改。
	Name *string `json:"name"`
	// Description 是新描述，nil 表示不修改。
	Description *string `json:"description"`
	// Status 是新状态，nil 表示不修改。
	Status *string `json:"status"`
	// DeclaredScopes 是新的声明权限范围，nil 表示不修改。
	DeclaredScopes *[]string `json:"declared_scopes"`
}

// agentListResponse 是智能体列表的响应结构。
type agentListResponse struct {
	// Items 是智能体列表。
	Items []store.Agent `json:"items"`
	// Total 是满足条件的总条数。
	Total int `json:"total"`
	// Limit 是本页页大小。
	Limit int `json:"limit"`
	// Offset 是本页偏移量。
	Offset int `json:"offset"`
}

// agentAuditListResponse 是审计流水列表的响应结构。
type agentAuditListResponse struct {
	// Items 是审计流水列表。
	Items []store.AgentAuditLog `json:"items"`
	// Total 是满足条件的总条数。
	Total int `json:"total"`
	// Limit 是本页页大小。
	Limit int `json:"limit"`
	// Offset 是本页偏移量。
	Offset int `json:"offset"`
}

// handleListAgents 列出智能体。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 查询参数：
//   - tenant_id: [int64] 租户 ID，缺省用当前上下文
//   - status: [string] 状态过滤，空表示全部
//   - limit: [int] 页大小，缺省 50
//   - offset: [int] 偏移量
//
// 返回说明：
//   - [200] 智能体列表；[401] 未认证；[403] 越权；[422] 参数不合法
func (h *manageHandler) handleListAgents(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		writeAgentTenantError(w, err, requestID)
		return
	}

	limit, offset, err := parsePagination(r)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"分页参数不合法: "+err.Error(), requestID)
		return
	}

	items, total, err := h.db.ListAgents(r.Context(), tenantID,
		r.URL.Query().Get("status"), limit, offset)
	if err != nil {
		h.log.Error("查询智能体列表失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	writeOK(w, requestID, agentListResponse{
		Items:  items,
		Total:  total,
		Limit:  limit,
		Offset: offset,
	})
}

// handleGetAgent 查询单个智能体详情。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - agent_id: [int64] 智能体 ID
//
// 返回说明：
//   - [200] 智能体详情；[404] 不存在；[403] 越权
func (h *manageHandler) handleGetAgent(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	agentID, err := strconv.ParseInt(r.PathValue("agent_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"智能体 ID 不合法", requestID)
		return
	}

	agent, err := h.db.GetAgent(r.Context(), agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, CodeNotFound,
				"智能体不存在", requestID)
			return
		}
		h.log.Error("查询智能体失败", "agent_id", agentID, "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	// 越权校验：非平台管理员只能看自己租户的智能体。
	if err := h.checkAgentTenant(r, p, agent.TenantID); err != nil {
		writeAgentTenantError(w, err, requestID)
		return
	}

	writeOK(w, requestID, agent)
}

// handleCreateAgent 注册智能体。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - [201] 注册结果；[409] slug 冲突；[422] 参数不合法
func (h *manageHandler) handleCreateAgent(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	var req agentCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}

	req.Slug = strings.TrimSpace(req.Slug)
	req.Name = strings.TrimSpace(req.Name)
	if req.Slug == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"slug 不能为空", requestID)
		return
	}
	if req.Name == "" {
		req.Name = req.Slug
	}

	// 租户归属：请求体显式指定时必须校验越权。
	tenantID := req.TenantID
	if tenantID == 0 {
		tenantID = p.TenantID
	}
	if tenantID == 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"缺少 tenant_id：平台管理员注册智能体时必须指定归属租户",
			requestID)
		return
	}
	if err := h.ensureTenantWritable(r, p, tenantID); err != nil {
		writeAgentTenantError(w, err, requestID)
		return
	}

	agent, err := h.db.CreateAgent(r.Context(), tenantID, req.Slug, req.Name,
		req.Description, req.OwnerUserID, req.AgentType,
		req.DeclaredScopes, req.ModelSlug)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeError(w, http.StatusConflict, CodeConflict,
				"slug 在该租户内已存在", requestID)
			return
		}
		h.log.Error("注册智能体失败", "slug", req.Slug, "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"注册智能体失败", requestID)
		return
	}

	h.log.Info("智能体已注册",
		"agent_id", agent.ID, "slug", agent.Slug,
		"tenant_id", agent.TenantID)
	writeOK(w, requestID, agent)
}

// handleUpdateAgent 更新智能体。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - agent_id: [int64] 智能体 ID
//
// 返回说明：
//   - [200] 更新后的智能体；[404] 不存在；[403] 越权；[422] 参数不合法
func (h *manageHandler) handleUpdateAgent(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	agentID, err := strconv.ParseInt(r.PathValue("agent_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"智能体 ID 不合法", requestID)
		return
	}

	var req agentUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	if req.Status != nil {
		switch *req.Status {
		case "active", "disabled":
		default:
			writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
				"status 只能是 active 或 disabled", requestID)
			return
		}
	}

	// 先查再改：既拿到租户归属做越权校验，也避免越权方探测存在性。
	existing, err := h.db.GetAgent(r.Context(), agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, CodeNotFound,
				"智能体不存在", requestID)
			return
		}
		h.log.Error("查询智能体失败", "agent_id", agentID, "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	if err := h.checkAgentTenant(r, p, existing.TenantID); err != nil {
		writeAgentTenantError(w, err, requestID)
		return
	}

	updated, err := h.db.UpdateAgent(r.Context(), agentID, &store.AgentUpdate{
		Name:           req.Name,
		Description:    req.Description,
		Status:         req.Status,
		DeclaredScopes: req.DeclaredScopes,
	})
	if err != nil {
		h.log.Error("更新智能体失败", "agent_id", agentID, "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"更新智能体失败", requestID)
		return
	}

	writeOK(w, requestID, updated)
}

// handleDisableAgent 禁用智能体。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - agent_id: [int64] 智能体 ID
//
// 返回说明：
//   - [200] 禁用后的智能体；[404] 不存在；[403] 越权
//
// 说明：
//
//	禁用是「熔断干预」的落地动作之一：
//	发现某个智能体行为异常时，先把它停掉，再做事后审计。
func (h *manageHandler) handleDisableAgent(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	agentID, err := strconv.ParseInt(r.PathValue("agent_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"智能体 ID 不合法", requestID)
		return
	}

	existing, err := h.db.GetAgent(r.Context(), agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, CodeNotFound,
				"智能体不存在", requestID)
			return
		}
		h.log.Error("查询智能体失败", "agent_id", agentID, "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	if err := h.checkAgentTenant(r, p, existing.TenantID); err != nil {
		writeAgentTenantError(w, err, requestID)
		return
	}

	disabled, err := h.db.DisableAgent(r.Context(), agentID)
	if err != nil {
		h.log.Error("禁用智能体失败", "agent_id", agentID, "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"禁用智能体失败", requestID)
		return
	}

	h.log.Info("智能体已禁用", "agent_id", agentID, "slug", disabled.Slug)
	writeOK(w, requestID, disabled)
}

// handleListAgentAudit 查询智能体的行为审计流水。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - agent_id: [int64] 智能体 ID
//
// 查询参数：
//   - from / to: [RFC3339] 时间区间，缺省不限
//   - limit / offset: [int] 分页参数
//
// 返回说明：
//   - [200] 审计流水列表；[404] 不存在；[403] 越权
func (h *manageHandler) handleListAgentAudit(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	agentID, err := strconv.ParseInt(r.PathValue("agent_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"智能体 ID 不合法", requestID)
		return
	}

	existing, err := h.db.GetAgent(r.Context(), agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, CodeNotFound,
				"智能体不存在", requestID)
			return
		}
		h.log.Error("查询智能体失败", "agent_id", agentID, "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	if err := h.checkAgentTenant(r, p, existing.TenantID); err != nil {
		writeAgentTenantError(w, err, requestID)
		return
	}

	from, err := parseTimeParam(r.URL.Query().Get("from"))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"from 参数不合法: "+err.Error(), requestID)
		return
	}
	to, err := parseTimeParam(r.URL.Query().Get("to"))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"to 参数不合法: "+err.Error(), requestID)
		return
	}

	limit, offset, err := parsePagination(r)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"分页参数不合法: "+err.Error(), requestID)
		return
	}

	items, total, err := h.db.ListAgentAuditLogs(r.Context(), agentID,
		from, to, limit, offset)
	if err != nil {
		h.log.Error("查询智能体审计日志失败", "agent_id", agentID, "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	writeOK(w, requestID, agentAuditListResponse{
		Items:  items,
		Total:  total,
		Limit:  limit,
		Offset: offset,
	})
}

// handleAgentAuditStats 查询智能体的行为统计。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - agent_id: [int64] 智能体 ID
//
// 查询参数：
//   - from / to: [RFC3339] 时间区间，缺省不限
//
// 返回说明：
//   - [200] 行为统计；[404] 不存在；[403] 越权
func (h *manageHandler) handleAgentAuditStats(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	agentID, err := strconv.ParseInt(r.PathValue("agent_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"智能体 ID 不合法", requestID)
		return
	}

	existing, err := h.db.GetAgent(r.Context(), agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, CodeNotFound,
				"智能体不存在", requestID)
			return
		}
		h.log.Error("查询智能体失败", "agent_id", agentID, "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	if err := h.checkAgentTenant(r, p, existing.TenantID); err != nil {
		writeAgentTenantError(w, err, requestID)
		return
	}

	from, err := parseTimeParam(r.URL.Query().Get("from"))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"from 参数不合法: "+err.Error(), requestID)
		return
	}
	to, err := parseTimeParam(r.URL.Query().Get("to"))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"to 参数不合法: "+err.Error(), requestID)
		return
	}

	stats, err := h.db.GetAgentAuditStats(r.Context(), agentID, from, to)
	if err != nil {
		h.log.Error("查询智能体行为统计失败", "agent_id", agentID, "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	writeOK(w, requestID, stats)
}

// writeAgentTenantError 统一处理智能体接口的租户越权错误。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - err: [error] 错误
//   - requestID: [string] 请求 ID
//
// 说明：
//
//	越权返回 403 且不暴露租户是否存在；
//	其余错误按参数不合法处理。
func writeAgentTenantError(w http.ResponseWriter, err error, requestID string) {
	var terr *tenantAccessError
	if errors.As(err, &terr) {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权访问该企业数据", requestID)
		return
	}
	writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
		"请求参数不合法: "+err.Error(), requestID)
}

// checkAgentTenant 校验调用方是否有权访问该租户下的智能体。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - p: [*auth.Principal] 调用方主体
//   - tenantID: [int64] 智能体所属租户
//
// 返回说明：
//   - [error] 越权时返回 errForbiddenTenant；有权时返回 nil
//
// 说明：
//
//	平台管理员可跨租户访问；
//	租户主体只能访问本租户的智能体。
func (h *manageHandler) checkAgentTenant(
	r *http.Request, p *auth.Principal, tenantID int64) error {
	if p.IsPlatformAdmin() {
		return nil
	}
	if p.TenantID != 0 && p.TenantID == tenantID {
		return nil
	}
	return errForbiddenTenant
}

// ensureTenantWritable 校验调用方是否有权向目标租户写入。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - p: [*auth.Principal] 调用方主体
//   - tenantID: [int64] 目标租户 ID
//
// 返回说明：
//   - [error] 越权时返回 errForbiddenTenant；有权时返回 nil
func (h *manageHandler) ensureTenantWritable(
	r *http.Request, p *auth.Principal, tenantID int64) error {
	if p.IsPlatformAdmin() {
		return nil
	}
	if p.TenantID != 0 && p.TenantID == tenantID {
		return nil
	}
	return errForbiddenTenant
}

// parsePagination 解析分页参数。
//
// 参数说明：
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - [int] 页大小（缺省 50，上限 200）
//   - [int] 偏移量（负值按 0）
//   - [error] 参数不合法时的错误
func parsePagination(r *http.Request) (int, int, error) {
	q := r.URL.Query()
	limit := 50
	if v := q.Get("limit"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil {
			return 0, 0, errors.New("limit 必须是整数")
		}
		limit = parsed
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	offset := 0
	if v := q.Get("offset"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil {
			return 0, 0, errors.New("offset 必须是整数")
		}
		offset = parsed
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset, nil
}

// registerAgentRoutes 注册智能体治理路由。
//
// 参数说明：
//   - mux: [*http.ServeMux] 路由表
//   - h: [*manageHandler] 管理端处理器
//   - tm: [*auth.TokenManager] 令牌管理器
//
// 端点清单：
//   - GET  /api/v1/agents                     列出智能体
//   - POST /api/v1/agents                     注册智能体
//   - GET  /api/v1/agents/{agent_id}           智能体详情
//   - PATCH /api/v1/agents/{agent_id}          更新智能体
//   - POST /api/v1/agents/{agent_id}/disable   禁用智能体
//   - GET  /api/v1/agents/{agent_id}/audit     行为审计流水
//   - GET  /api/v1/agents/{agent_id}/stats     行为统计
func registerAgentRoutes(
	mux *http.ServeMux,
	h *manageHandler,
	tm *auth.TokenManager,
) {
	// guard 包装：认证 + 权限。
	guard := func(pattern, perm string,
		handler http.HandlerFunc) {
		mux.Handle(pattern,
			authenticate(tm, requirePermission(perm, handler)))
	}

	// 读操作需要 agent:read。
	guard("GET /api/v1/agents", auth.PermAgentRead, h.handleListAgents)
	guard("GET /api/v1/agents/{agent_id}", auth.PermAgentRead, h.handleGetAgent)
	guard("GET /api/v1/agents/{agent_id}/audit", auth.PermAgentRead,
		h.handleListAgentAudit)
	guard("GET /api/v1/agents/{agent_id}/stats", auth.PermAgentRead,
		h.handleAgentAuditStats)

	// 写操作需要 agent:write。
	guard("POST /api/v1/agents", auth.PermAgentWrite, h.handleCreateAgent)
	guard("PATCH /api/v1/agents/{agent_id}", auth.PermAgentWrite,
		h.handleUpdateAgent)
	guard("POST /api/v1/agents/{agent_id}/disable", auth.PermAgentWrite,
		h.handleDisableAgent)
}

// 编译期断言：确认 time 包被使用（审计时间区间解析依赖它）。
var _ = time.Time{}
