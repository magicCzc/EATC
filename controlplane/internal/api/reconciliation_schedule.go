// 本文件实现对账定时调度规则的 CRUD 接口。
//
// 说明：
//
//	调度规则管的是「每月几号自动对账哪个账期」，
//	账单内容仍必须来自外部来源（URL / 本地文件 / 人工上传），
//	服务端绝不代造账单。
package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// schedulePayload 是调度规则的请求体。
type schedulePayload struct {
	// TenantID 是归属租户，0 表示平台级调度。
	TenantID int64 `json:"tenant_id"`
	// Name 是规则名称。
	Name string `json:"name"`
	// PeriodOffsetDays 是账期往前推几个月，0 表示上个月。
	PeriodOffsetDays int `json:"period_offset_days"`
	// DayOfMonth 是每月触发的日子（1-28）。
	DayOfMonth int `json:"day_of_month"`
	// RunHour 是触发时刻（0-23）。
	RunHour int `json:"run_hour"`
	// BillSourceURL 是外部账单下载地址。
	BillSourceURL string `json:"bill_source_url"`
	// BillSourceFile 是本地账单文件路径。
	BillSourceFile string `json:"bill_source_file"`
	// SourceName 是账单来源标识。
	SourceName string `json:"source_name"`
	// Currency 是结算币种，缺省 CNY。
	Currency string `json:"currency"`
	// Enabled 是启用状态，缺省启用。
	Enabled *bool `json:"enabled"`
}

// toStore 把请求体转成 store 层结构，并做字段归一化。
//
// 参数说明：
//   - p: [*schedulePayload] 请求体
//
// 返回说明：
//   - [*store.ReconciliationSchedule] 归一化后的规则
//   - [error] 字段不合法时的错误
func (p *schedulePayload) toStore() (*store.ReconciliationSchedule, error) {
	name := strings.TrimSpace(p.Name)
	sourceName := strings.TrimSpace(p.SourceName)
	currency := strings.TrimSpace(p.Currency)
	if currency == "" {
		currency = "CNY"
	}

	// 账期偏移：0 = 上个月，最多回退 12 个月。
	if p.PeriodOffsetDays < 0 || p.PeriodOffsetDays > 12 {
		return nil, errors.New("period_offset_days 必须在 0-12 之间")
	}
	// 触发日限制在 1-28：29/30/31 在小月不存在，
	// 允许配置就会每月有一半时间静默不触发。
	if p.DayOfMonth < 1 || p.DayOfMonth > 28 {
		return nil, errors.New("day_of_month 必须在 1-28 之间")
	}
	if p.RunHour < 0 || p.RunHour > 23 {
		return nil, errors.New("run_hour 必须在 0-23 之间")
	}

	enabled := true
	if p.Enabled != nil {
		enabled = *p.Enabled
	}

	return &store.ReconciliationSchedule{
		TenantID:         p.TenantID,
		Name:             name,
		PeriodOffsetDays: p.PeriodOffsetDays,
		DayOfMonth:       p.DayOfMonth,
		RunHour:          p.RunHour,
		BillSourceURL:    strings.TrimSpace(p.BillSourceURL),
		BillSourceFile:   strings.TrimSpace(p.BillSourceFile),
		SourceName:       sourceName,
		Currency:         currency,
		Enabled:          enabled,
	}, nil
}

// handleListSchedules 列出对账调度规则。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - [200] 规则列表
//   - [401] 未认证；[403] 越权租户；[500] 服务内部错误
func (h *reconciliationHandler) handleListSchedules(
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

	items, err := h.db.ListReconciliationSchedules(r.Context(), tenantID)
	if err != nil {
		h.log.Error("查询对账调度规则失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, items)
}

// handleCreateSchedule 创建对账调度规则。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 返回说明：
//   - [200] 创建后的规则
//   - [401] 未认证；[403] 越权租户
//   - [422] 参数不合法；[500] 服务内部错误
func (h *reconciliationHandler) handleCreateSchedule(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	var payload schedulePayload
	if err := decodeJSONBody(r, &payload); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}

	// 租户主体只能给自己建规则；平台管理员可指定归属租户。
	if !p.IsPlatformAdmin() {
		if payload.TenantID != 0 && payload.TenantID != p.TenantID {
			writeError(w, http.StatusForbidden, CodeForbidden,
				"无权为其他企业创建调度规则", requestID)
			return
		}
		payload.TenantID = p.TenantID
	}

	rule, err := payload.toStore()
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			err.Error(), requestID)
		return
	}

	// 首次落库时就把下次触发时间算出来：
	// 否则规则创建后要等一个扫描周期才被纳入调度。
	rule.NextRunAt = ptrTime(nextScheduleRun(rule, time.Now()))

	id, err := h.db.CreateReconciliationSchedule(r.Context(), rule)
	if err != nil {
		h.log.Error("创建对账调度规则失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	rule.ID = id

	h.auditReconciliation(r, p, rule.TenantID,
		"reconciliation.create_schedule", "reconciliation_schedule",
		strconv.FormatInt(id, 10),
		"创建对账调度规则 name="+rule.Name)

	writeOK(w, requestID, rule)
}

// handleUpdateSchedule 更新对账调度规则。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - schedule_id: [int64] 规则 ID
//
// 返回说明：
//   - [200] 更新后的规则
//   - [401] 未认证；[403] 越权；[404] 不存在
//   - [422] 参数不合法；[500] 服务内部错误
func (h *reconciliationHandler) handleUpdateSchedule(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("schedule_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 schedule_id 不是合法整数", requestID)
		return
	}

	existing, err := h.db.GetReconciliationSchedule(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, CodeNotFound,
				"调度规则不存在", requestID)
			return
		}
		h.log.Error("查询对账调度规则失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	// 平台级规则（tenant_id 为 0）只有平台管理员能改。
	if !p.IsPlatformAdmin() && existing.TenantID != p.TenantID {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权修改该调度规则", requestID)
		return
	}

	var payload schedulePayload
	if err := decodeJSONBody(r, &payload); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}

	updated, err := payload.toStore()
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			err.Error(), requestID)
		return
	}

	// 归属租户不被请求体改写——租户归属是创建时定下的，
	// 允许改会让「平台级规则」被悄悄降级成某租户私有规则。
	updated.ID = existing.ID
	updated.TenantID = existing.TenantID
	updated.NextRunAt = ptrTime(nextScheduleRun(updated, time.Now()))

	// NOTE: 这里刻意不回写 last_run_at / last_status / last_error。
	//   管理端是「读-改-写」，若把读到的执行结果一并写回，
	//   会与调度器的执行结果写入形成竞争——
	//   调度器刚跑完写入 success，管理端基于更早的快照回写就把它抹掉了。
	//   执行结果由调度器独占写入，管理端只改配置。
	if err := h.db.UpdateReconciliationScheduleSettings(
		r.Context(), updated); err != nil {
		h.log.Error("更新对账调度规则失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	h.auditReconciliation(r, p, updated.TenantID,
		"reconciliation.update_schedule", "reconciliation_schedule",
		strconv.FormatInt(id, 10), "更新对账调度规则")

	writeOK(w, requestID, updated)
}

// handleDeleteSchedule 删除对账调度规则。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - schedule_id: [int64] 规则 ID
//
// 返回说明：
//   - [200] 删除成功
//   - [401] 未认证；[403] 越权；[404] 不存在；[500] 服务内部错误
func (h *reconciliationHandler) handleDeleteSchedule(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("schedule_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 schedule_id 不是合法整数", requestID)
		return
	}

	existing, err := h.db.GetReconciliationSchedule(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, CodeNotFound,
				"调度规则不存在", requestID)
			return
		}
		h.log.Error("查询对账调度规则失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	if !p.IsPlatformAdmin() && existing.TenantID != p.TenantID {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权删除该调度规则", requestID)
		return
	}

	if err := h.db.DeleteReconciliationSchedule(r.Context(), id); err != nil {
		h.log.Error("删除对账调度规则失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}

	h.auditReconciliation(r, p, existing.TenantID,
		"reconciliation.delete_schedule", "reconciliation_schedule",
		strconv.FormatInt(id, 10), "删除对账调度规则")

	writeOK(w, requestID, map[string]any{"deleted_id": id})
}

// nextScheduleRun 计算规则的下次触发时间。
//
// 参数说明：
//   - rule: [*store.ReconciliationSchedule] 调度规则
//   - now: [time.Time] 当前时间
//
// 返回说明：
//   - [time.Time] 下次触发时间
//
// 说明：
//
//	与调度器内部算法保持一致：取「下个月的 day_of_month/run_hour」，
//	若已过则顺延到再下个月。
func nextScheduleRun(
	rule *store.ReconciliationSchedule, now time.Time,
) time.Time {
	next := time.Date(now.Year(), now.Month(), rule.DayOfMonth,
		rule.RunHour, 0, 0, 0, now.Location())
	if !next.After(now) {
		next = next.AddDate(0, 1, 0)
	}
	return next
}

// ptrTime 返回时间指针。
//
// 参数说明：
//   - t: [time.Time] 时间
//
// 返回说明：
//   - [*time.Time] 时间指针
func ptrTime(t time.Time) *time.Time {
	return &t
}
