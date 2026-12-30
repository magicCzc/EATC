// analytics.go 提供「分析洞察」接口。
//
// 职责边界：
//   - 把存储层的分析聚合暴露成前端可直接消费的接口
//   - 租户边界与权限校验完全复用既有的三层中间件
//
// 说明：
//
//	这个接口只读既有表，不产生任何副作用，
//	因此与其它查询接口一样走「认证 + 权限 + 租户边界」三层校验。
package api

import (
	"errors"
	"net/http"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// handleQueryAnalytics 查询分析洞察数据。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 查询参数：
//   - tenant_id: [int64] 租户 ID，缺省用当前上下文
//   - model: [string] 模型标识，空表示不限
//   - from / to: [RFC3339] 时间区间
//   - interval: [string] 时间桶粒度 hour/day
//
// 返回说明：
//   - [store.AnalyticsResult] 分析结果
//
// 说明:
//
//	租户越权（tenantAccessError）返回 403，
//	其余参数解析问题返回 422——与其它接口口径一致。
func (h *manageHandler) handleQueryAnalytics(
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

	q := r.URL.Query()
	filter := &store.AnalyticsFilter{
		TenantID:  tenantID,
		ModelSlug: q.Get("model"),
		Interval:  q.Get("interval"),
	}

	from, err := parseTimeParam(q.Get("from"))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"from 参数不合法: "+err.Error(), requestID)
		return
	}
	filter.From = from

	to, err := parseTimeParam(q.Get("to"))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"to 参数不合法: "+err.Error(), requestID)
		return
	}
	filter.To = to

	result, err := h.db.QueryAnalytics(r.Context(), filter)
	if err != nil {
		h.log.Error("查询分析洞察失败", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal,
			"服务内部错误", requestID)
		return
	}
	writeOK(w, requestID, result)
}

// registerAnalyticsRoutes 注册分析洞察相关路由。
//
// 参数说明：
//   - mux: [*http.ServeMux] 路由注册器
//   - h: [*manageHandler] 管理端处理器
//   - tm: [*auth.TokenManager] 令牌管理器
//
// 说明:
//
//	复用 usage:read 权限：分析数据全部来自用量与调用事件，
//	与「查看用量」是同一批数据的不同聚合口径，
//	不额外引入新权限码以免造成权限矩阵膨胀。
func registerAnalyticsRoutes(
	mux *http.ServeMux,
	h *manageHandler,
	tm *auth.TokenManager,
	provider auth.StateProvider,
) {
	mux.Handle("GET /api/v1/analytics/overview",
		authenticate(tm, provider, requirePermission(auth.PermUsageRead,
			http.HandlerFunc(h.handleQueryAnalytics))))
}
