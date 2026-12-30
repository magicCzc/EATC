package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// 本文件承载告警中心的 HTTP 接口：
//
//	GET  /api/v1/alert/rules    列出告警规则
//	POST /api/v1/alert/rules    创建/更新告警规则
//	DELETE /api/v1/alert/rules/{rule_id}  删除规则
//	GET  /api/v1/alert/events   分页列出告警事件
//	POST /api/v1/alert/events/{event_id}/resolve 处理（解决）事件
//
// 全部走 authenticate + requirePermission 中间件，
// 租户边界复用 resolveQueryTenant（查询串出现显式 tenant_id 即 403）。

// handleListAlertRules 列出告警规则。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleListAlertRules(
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
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权访问该企业数据", requestID)
		return
	}

	rules, err := h.db.ListAlertRules(r.Context(), tenantID)
	if err != nil {
		h.log.Error("查询告警规则失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, rules)
}

// handleUpsertAlertRule 创建或更新告警规则。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 请求体字段：
//   - id: [int64] 规则 ID，0 表示新建
//   - subject_type / subject_id: [string/int64] 监控主体
//   - threshold_pct: [int] 触发阈值百分比（1-100）
//   - severity: [string] info/warning/critical
//   - enabled: [bool] 是否启用
//   - description: [string] 描述
//   - tenant_id: [int64] 仅平台管理员代入企业时使用
//
// 异常情况：
//   - 主体未配置预算 → 404（规则无处评估，视为资源不存在）
//   - 同主体同指标重复提交 → 覆盖原规则（upsert 语义，对齐 budgets）
func (h *manageHandler) handleUpsertAlertRule(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	var req struct {
		// ID 是规则 ID，0 表示新建。
		ID int64 `json:"id"`
		// SubjectType 是主体类型。
		SubjectType string `json:"subject_type"`
		// SubjectID 是主体 ID。
		SubjectID int64 `json:"subject_id"`
		// ThresholdPct 是触发阈值百分比。
		ThresholdPct int `json:"threshold_pct"`
		// Severity 是告警级别。
		Severity string `json:"severity"`
		// Enabled 是否启用。
		Enabled bool `json:"enabled"`
		// Description 是描述。
		Description string `json:"description"`
		// TenantID 是目标租户（平台管理员代入用）。
		TenantID int64 `json:"tenant_id"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}

	// 参数前置校验：先把能报 422 的都报掉。
	if req.ID == 0 && (req.SubjectType == "" || req.SubjectID == 0) {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"subject_type 与 subject_id 均必填", requestID)
		return
	}
	if req.ThresholdPct <= 0 || req.ThresholdPct > 100 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"threshold_pct 取值范围 1-100", requestID)
		return
	}
	switch req.Severity {
	case "info", "warning", "critical":
	case "":
		req.Severity = "warning"
	default:
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"severity 仅支持 info/warning/critical", requestID)
		return
	}

	// 租户边界：查询串严格校验（显式 tenant_id 403），
	// body 里的 tenant_id 走 CanAccessTenant（平台代入合法）。
	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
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
				"无权在该企业下配置告警", requestID)
			return
		}
		tenantID = req.TenantID
	}
	// IMPORTANT: 普通主体 resolveQueryTenant 锁定回自己的租户；
	// 若调用方没有会员关系（如被移出后残留令牌），TenantID=0，
	// 这里统一兜底拒绝，防止 0 值落库形成「无主规则」。
	if tenantID <= 0 {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权在该企业下配置告警", requestID)
		return
	}

	rule := &store.AlertRule{
		ID:           req.ID,
		TenantID:     tenantID,
		SubjectType:  req.SubjectType,
		SubjectID:    req.SubjectID,
		ThresholdPct: req.ThresholdPct,
		Severity:     req.Severity,
		Enabled:      req.Enabled,
		Description:  req.Description,
	}
	saved, err := h.db.UpsertAlertRule(r.Context(), rule)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "保存告警规则失败")
		return
	}
	h.audit(r, p, saved.TenantID, "alert.rule.upsert", "alert_rule",
		strconv.FormatInt(saved.ID, 10), "")
	writeOK(w, requestID, saved)
}

// handleDeleteAlertRule 删除告警规则。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - rule_id: [int64] 规则 ID
//
// 异常情况：
//   - 规则不存在或属于其它企业 → 404（不泄露存在性）
func (h *manageHandler) handleDeleteAlertRule(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	ruleID, err := strconv.ParseInt(r.PathValue("rule_id"), 10, 64)
	if err != nil || ruleID <= 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"rule_id 必须是正整数", requestID)
		return
	}

	// 删除前先取出规则校验租户边界，
	// 404 与「别人的规则」统一返回不存在，避免存在性探测。
	rule, err := h.db.GetAlertRule(r.Context(), ruleID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, CodeNotFound,
				"告警规则不存在", requestID)
			return
		}
		h.log.Error("查询告警规则失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	if !p.CanAccessTenant(rule.TenantID) {
		writeError(w, http.StatusNotFound, CodeNotFound,
			"告警规则不存在", requestID)
		return
	}

	if err := h.db.DeleteAlertRule(r.Context(), ruleID); err != nil {
		writeStoreError(w, err, h.log, requestID, "删除告警规则失败")
		return
	}
	h.audit(r, p, rule.TenantID, "alert.rule.delete", "alert_rule",
		strconv.FormatInt(ruleID, 10), "")
	writeOK(w, requestID, map[string]bool{"ok": true})
}

// handleListAlertEvents 分页列出告警事件。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 查询参数：
//   - status: [string] open/resolved 过滤，空表示全部
//   - limit / offset: [int] 分页参数
func (h *manageHandler) handleListAlertEvents(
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
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权访问该企业数据", requestID)
		return
	}

	// limit 兜底 50、封顶 200：分页参数不可信。
	limit := queryLimit(r)
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := queryOffset(r)

	events, total, err := h.db.ListAlertEvents(r.Context(), tenantID,
		queryParam(r, "status"), limit, offset)
	if err != nil {
		h.log.Error("查询告警事件失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, map[string]any{
		"items": events,
		"total": total,
	})
}

// handleResolveAlertEvent 处理（解决）告警事件。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - event_id: [int64] 事件 ID
func (h *manageHandler) handleResolveAlertEvent(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	eventID, err := strconv.ParseInt(r.PathValue("event_id"), 10, 64)
	if err != nil || eventID <= 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"event_id 必须是正整数", requestID)
		return
	}

	// 租户边界：把调用方租户传入更新语句做过滤——
	// 租户主体只能解决本企业事件（跨租户 ID 视为不存在），
	// 平台管理员 TenantID=0 表示不限租户。
	affected, err := h.db.ResolveAlertEventInTenant(r.Context(),
		eventID, p.TenantID)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "处理告警事件失败")
		return
	}
	if !affected {
		writeError(w, http.StatusNotFound, CodeNotFound,
			"告警事件不存在或已处理", requestID)
		return
	}
	h.audit(r, p, p.TenantID, "alert.event.resolve", "alert_event",
		strconv.FormatInt(eventID, 10), "")
	writeOK(w, requestID, map[string]bool{"ok": true})
}

// registerAlertRoutes 注册告警中心路由。
//
// 参数说明：
//   - mux: [*http.ServeMux] 路由表
//   - h: [*manageHandler] 处理器
//   - tm: [*auth.TokenManager] 令牌管理器
//
// 权限矩阵：
//   - 查询类（规则/事件）→ alert:read
//   - 写操作（保存/删除/处理）→ alert:write
func registerAlertRoutes(
	mux *http.ServeMux,
	h *manageHandler,
	tm *auth.TokenManager,
	provider auth.StateProvider,
) {
	guard := func(pattern, perm string,
		handler http.HandlerFunc) {
		mux.Handle(pattern,
			authenticate(tm, provider, requirePermission(perm, handler)))
	}

	guard("GET /api/v1/alert/rules", auth.PermAlertRead,
		h.handleListAlertRules)
	guard("POST /api/v1/alert/rules", auth.PermAlertWrite,
		h.handleUpsertAlertRule)
	guard("DELETE /api/v1/alert/rules/{rule_id}", auth.PermAlertWrite,
		h.handleDeleteAlertRule)
	guard("GET /api/v1/alert/events", auth.PermAlertRead,
		h.handleListAlertEvents)
	guard("POST /api/v1/alert/events/{event_id}/resolve", auth.PermAlertWrite,
		h.handleResolveAlertEvent)
}
