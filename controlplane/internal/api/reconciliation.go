// Package api —— 对账报表接口层。
//
// 职责：暴露对账周期、周期详情与差异明细的查询接口，
// 以及「导入上游账单并触发对账」的写接口。
//
// IMPORTANT: 账单必须来自调用方提交的外部数据（JSON/CSV 文本），
// 严禁从本地 usage 记录自动生成账单来「自对账」，
// 严禁伪造任何账单数据——伪造会让对账失去意义。
package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// reconciliationHandler 处理对账报表相关接口。
//
// 说明：
//
//	与 manageHandler 同一范式：JWT 认证 + 权限码 + 租户边界三层校验，
//	响应统一走 writeOK / writeError 结构。
type reconciliationHandler struct {
	// db 是数据库句柄。
	db *store.DB
	// log 是结构化日志器。
	log logger
}

// importBillPayload 是「导入上游账单并触发对账」的请求体。
//
// 说明：
//
//	bill_content 是账单文件原始文本（CSV 或 JSON），
//	由调用方上传，服务端只做解析与比对，绝不代生成。
type importBillPayload struct {
	// TenantID 是目标租户 ID，0 表示平台级作用域。
	TenantID int64 `json:"tenant_id"`
	// PeriodStart 是对账周期起始时间（含），RFC3339 或 YYYY-MM-DD。
	PeriodStart string `json:"period_start"`
	// PeriodEnd 是对账周期结束时间（不含），RFC3339 或 YYYY-MM-DD。
	PeriodEnd string `json:"period_end"`
	// SourceName 是账单来源标识（如供应商名 + 账期）。
	SourceName string `json:"source_name"`
	// TriggerType 是触发方式：manual / scheduled / api，缺省 manual。
	TriggerType string `json:"trigger_type"`
	// Currency 是结算币种，缺省 CNY。
	Currency string `json:"currency"`
	// BillContent 是账单文件原始文本，必填。
	BillContent string `json:"bill_content"`
	// BillFormat 是账单格式：csv / json，缺省自动识别。
	BillFormat string `json:"bill_format"`
}

// handleImportBill 导入上游账单并触发对账。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 请求体：
//   - tenant_id: [int64] 目标租户，0 表示平台级
//   - period_start / period_end: [RFC3339 或 YYYY-MM-DD] 对账周期
//   - source_name: [string] 账单来源标识
//   - trigger_type: [string] 触发方式，缺省 manual
//   - currency: [string] 币种，缺省 CNY
//   - bill_content: [string] 账单文件原始文本（必填）
//   - bill_format: [string] 账单格式，缺省自动识别
//
// 返回说明：
//   - [200] 对账完成，返回 ImportBillResult
//   - [401] 未认证；[403] 权限不足或越权租户
//   - [422] 请求体或账单内容不合法；[500] 服务内部错误
//
// 异常情况：
//   - 账单解析失败（ErrBillParse）：返回 422，不落任何数据。
//   - 周期结束时间不晚于起始时间：返回 422。
func (h *reconciliationHandler) handleImportBill(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	var payload importBillPayload
	if err := decodeJSONBody(r, &payload); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	// 红线校验：账单内容必须由调用方提供，为空直接拒绝。
	// 说明：这一步是「禁止自对账」的第一道闸——
	// 没有外部账单就没有对账，服务端绝不代生成。
	if strings.TrimSpace(payload.BillContent) == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"bill_content 必填：必须提交外部导入的上游账单原文", requestID)
		return
	}

	// 解析周期时间（支持 RFC3339 与 YYYY-MM-DD 两种写法）。
	periodStart, err := parseTimeParam(payload.PeriodStart)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"period_start 不是合法时间", requestID)
		return
	}
	periodEnd, err := parseTimeParam(payload.PeriodEnd)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"period_end 不是合法时间", requestID)
		return
	}
	if periodStart.IsZero() || periodEnd.IsZero() {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"period_start 与 period_end 均必填", requestID)
		return
	}

	// 解析目标租户：query 参数优先，其次请求体，最后当前上下文。
	// 说明：与 resolveQueryTenant 保持同一租户边界语义。
	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权访问该企业数据", requestID)
		return
	}
	if payload.TenantID > 0 {
		// 显式指定租户时仍要过边界校验，防止越权写平台级或他人租户数据。
		if !p.CanAccessTenant(payload.TenantID) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				"无权在该企业下导入账单", requestID)
			return
		}
		tenantID = payload.TenantID
	}

	result, err := h.db.ImportBillAndReconcile(r.Context(),
		&store.ImportBillRequest{
			TenantID:    tenantID,
			PeriodStart: periodStart,
			PeriodEnd:   periodEnd,
			SourceName:  strings.TrimSpace(payload.SourceName),
			TriggerType: strings.TrimSpace(payload.TriggerType),
			Currency:    strings.TrimSpace(payload.Currency),
			Content:     []byte(payload.BillContent),
			Format:      strings.TrimSpace(payload.BillFormat),
		})
	if err != nil {
		// 账单解析失败属于调用方数据问题，返回 422 而不是 500。
		if isBillParseError(err) {
			writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
				err.Error(), requestID)
			return
		}
		h.log.Error("导入上游账单并对账失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	h.auditReconciliation(r, p, tenantID, "reconciliation.import_bill",
		"reconciliation_period", strconv.FormatInt(result.PeriodID, 10),
		"parsed="+strconv.Itoa(result.ParsedCount))
	writeOK(w, requestID, result)
}

// handleListPeriods 分页列出对账期间。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 查询参数：
//   - tenant_id: [int64] 租户 ID，缺省用当前上下文
//   - limit: [int] 行数上限（store 层封顶 200，缺省 50）
//
// 返回说明：
//   - [200] 周期列表；[401] 未认证；[403] 越权；[500] 服务内部错误
func (h *reconciliationHandler) handleListPeriods(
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

	periods, err := h.db.ListReconciliationPeriods(r.Context(),
		tenantID, queryLimit(r))
	if err != nil {
		h.log.Error("查询对账周期失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, periods)
}

// handleGetPeriod 读取单个对账期间详情（含快照与差异统计）。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - period_id: [int64] 对账周期 ID
//
// 返回说明：
//   - [200] 周期详情；[404] 周期不存在；[401]/[403] 鉴权失败；[500] 内部错误
func (h *reconciliationHandler) handleGetPeriod(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	periodID, err := strconv.ParseInt(r.PathValue("period_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 period_id 不是合法整数", requestID)
		return
	}

	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权访问该企业数据", requestID)
		return
	}

	detail, err := h.db.GetReconciliationPeriod(r.Context(), periodID, tenantID)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "查询对账周期详情失败")
		return
	}
	writeOK(w, requestID, detail)
}

// handleListDiffs 分页列出指定周期的差异明细。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - period_id: [int64] 对账周期 ID
//
// 查询参数：
//   - diff_type: [string] 差异类型过滤，空表示不限
//   - model: [string] 模型标识过滤，空表示不限
//   - page: [int] 页码，从 1 开始，缺省 1
//   - page_size: [int] 每页条数，store 层封顶 200，缺省 20
//
// 返回说明：
//   - [200] 差异分页；[401] 未认证；[403] 越权；[500] 服务内部错误
func (h *reconciliationHandler) handleListDiffs(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	periodID, err := strconv.ParseInt(r.PathValue("period_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 period_id 不是合法整数", requestID)
		return
	}

	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权访问该企业数据", requestID)
		return
	}

	q := r.URL.Query()
	page, pageSize := queryPage(r)

	pageResult, err := h.db.ListReconciliationDiffs(r.Context(), periodID,
		tenantID, q.Get("diff_type"), q.Get("model"), page, pageSize)
	if err != nil {
		h.log.Error("查询对账差异明细失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, pageResult)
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
//	与 manageHandler.resolveQueryTenant 同一语义：
//	普通主体锁定在自己的租户，平台管理员可查全部。
//
// 安全边界（P0 越权修复）：
//
//	显式 tenant_id 参数仅平台管理员可用，与 manage 侧保持
//	同一硬边界；租户主体传 0 也拒绝，防止绕过隔离。
func (h *reconciliationHandler) resolveQueryTenant(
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
	// IMPORTANT: 租户主体不允许显式指定租户，与 manage 侧同一硬边界。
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

// auditReconciliation 写入一条对账相关审计日志。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - p: [*auth.Principal] 操作者
//   - tenantID: [int64] 租户 ID
//   - action: [string] 操作动作
//   - resourceType: [string] 资源类型
//   - resourceID: [string] 资源 ID
//   - detail: [string] 详情
//
// 说明：
//
//	审计失败只记日志，不阻断业务响应。
func (h *reconciliationHandler) auditReconciliation(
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

// queryPage 读取分页参数。
//
// 参数说明：
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - [int] 页码，从 1 开始，缺省或非法时返回 1
//   - [int] 每页条数，缺省或非法时返回 0（交给 store 层取默认值）
//
// 说明：
//
//	上限控制在 store 层（ListReconciliationDiffs 封顶 200），
//	API 层只负责解析与兜底默认值。
func queryPage(r *http.Request) (int, int) {
	q := r.URL.Query()
	page := 1
	if raw := q.Get("page"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			page = n
		}
	}
	pageSize := 0
	if raw := q.Get("page_size"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			pageSize = n
		}
	}
	return page, pageSize
}

// isBillParseError 判断错误是否属于账单解析失败。
//
// 参数说明：
//   - err: [error] 待判断的错误
//
// 返回说明：
//   - [bool] 是否为 ErrBillParse 包装错误
//
// 说明：
//
//	store 层用 %w 包装了 ErrBillParse，
//	这里用 errors.Is 做穿透判断，不要直接比较指针。
func isBillParseError(err error) bool {
	return errors.Is(err, store.ErrBillParse)
}

// registerReconciliationRoutes 注册对账报表路由。
//
// 参数说明：
//   - mux: [*http.ServeMux] 路由表
//   - h: [*reconciliationHandler] 处理器
//   - tm: [*auth.TokenManager] 令牌管理器
//
// 路由清单：
//   - POST /api/v1/reconciliation/bills           导入账单并触发对账
//   - GET  /api/v1/reconciliation/periods         列出对账期间
//   - GET  /api/v1/reconciliation/periods/{id}    期间详情
//   - GET  /api/v1/reconciliation/periods/{id}/diffs 差异明细分页
//   - GET  /api/v1/reconciliation/periods/{id}/export 导出报表 CSV
//   - GET  /api/v1/reconciliation/schedules         列出定时调度规则
//   - POST /api/v1/reconciliation/schedules         创建定时调度规则
//   - PATCH /api/v1/reconciliation/schedules/{id}   更新定时调度规则
//   - DELETE /api/v1/reconciliation/schedules/{id}  删除定时调度规则
func registerReconciliationRoutes(
	mux *http.ServeMux,
	h *reconciliationHandler,
	tm *auth.TokenManager,
	provider auth.StateProvider,
) {
	// guard 包装：认证 + 权限，与 manage/ingest 的写法一致。
	guard := func(pattern, perm string,
		handler http.HandlerFunc) {
		mux.Handle(pattern,
			authenticate(tm, provider, requirePermission(perm, handler)))
	}

	// 写操作需要 cost:reconcile:write。
	guard("POST /api/v1/reconciliation/bills",
		auth.PermCostReconcileWrite, h.handleImportBill)

	// 读操作统一 cost:reconcile:read。
	guard("GET /api/v1/reconciliation/periods",
		auth.PermCostReconcileRead, h.handleListPeriods)
	guard("GET /api/v1/reconciliation/periods/{period_id}",
		auth.PermCostReconcileRead, h.handleGetPeriod)
	guard("GET /api/v1/reconciliation/periods/{period_id}/diffs",
		auth.PermCostReconcileRead, h.handleListDiffs)
	// CSV 导出复用读权限——导出的是页面上本来就能看到的数据，
	// 不额外开写权限（导出不改任何状态）。
	guard("GET /api/v1/reconciliation/periods/{period_id}/export",
		auth.PermCostReconcileRead, h.handleExportPeriod)

	// 定时调度规则的增删改属于写操作。
	guard("GET /api/v1/reconciliation/schedules",
		auth.PermCostReconcileRead, h.handleListSchedules)
	guard("POST /api/v1/reconciliation/schedules",
		auth.PermCostReconcileWrite, h.handleCreateSchedule)
	guard("PATCH /api/v1/reconciliation/schedules/{schedule_id}",
		auth.PermCostReconcileWrite, h.handleUpdateSchedule)
	guard("DELETE /api/v1/reconciliation/schedules/{schedule_id}",
		auth.PermCostReconcileWrite, h.handleDeleteSchedule)
}
