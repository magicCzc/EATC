package api

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
)

// componentRequest 是组件实例的写入请求体。
type componentRequest struct {
	// Name 是显示名。
	Name string `json:"name"`
	// ComponentType 是组件类型。
	ComponentType string `json:"component_type"`
	// Version 是固定版本号，不允许 latest。
	Version string `json:"version"`
	// BaseURL 是管理入口地址。
	BaseURL string `json:"base_url"`
	// Status 是运行状态。
	Status string `json:"status"`
	// Description 是描述。
	Description string `json:"description"`
}

// 组件类型白名单。
var allowedComponentTypes = map[string]bool{
	"gateway":  true,
	"newapi":   true,
	"litellm":  true,
	"postgres": true,
	"redis":    true,
}

// 组件状态白名单。
var allowedComponentStatus = map[string]bool{
	"running":  true,
	"stopped":  true,
	"degraded": true,
	"unknown":  true,
}

// handleListComponentInstances 查询组件实例列表。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 说明：
//   - 支持 ?type= 过滤组件类型。
func (h *manageHandler) handleListComponentInstances(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	componentType := strings.TrimSpace(r.URL.Query().Get("type"))

	items, err := h.db.ListComponentInstances(r.Context(), componentType)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "查询组件实例失败")
		return
	}
	writeOK(w, requestID, items)
}

// handleGetComponentInstance 查询单个组件实例。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleGetComponentInstance(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	id, ok := pathInt64(w, r, "component_id", requestID)
	if !ok {
		return
	}
	item, err := h.db.GetComponentInstance(r.Context(), id)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "查询组件实例失败")
		return
	}
	writeOK(w, requestID, item)
}

// handleCreateComponentInstance 登记组件实例。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleCreateComponentInstance(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	var req componentRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"name 不能为空", requestID)
		return
	}
	componentType := strings.TrimSpace(req.ComponentType)
	if componentType == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"component_type 不能为空", requestID)
		return
	}
	if !allowedComponentTypes[componentType] {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"component_type 不合法，可选值: gateway/newapi/litellm/postgres/redis",
			requestID)
		return
	}

	version := strings.TrimSpace(req.Version)
	if version == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"version 不能为空", requestID)
		return
	}
	// PRD 原则 14：所有组件必须固定版本，禁止 latest。
	if strings.EqualFold(version, "latest") {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"version 必须是固定版本号，禁止使用 latest", requestID)
		return
	}

	status := strings.TrimSpace(req.Status)
	if status == "" {
		status = "unknown"
	}
	if !allowedComponentStatus[status] {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"status 不合法", requestID)
		return
	}

	// slug 由类型与名称派生，保证唯一且可读。
	slug := buildComponentSlug(componentType, req.Name)
	item, err := h.db.CreateComponentInstance(r.Context(), slug, req.Name,
		componentType, version, strings.TrimSpace(req.BaseURL), status,
		strings.TrimSpace(req.Description))
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "登记组件实例失败")
		return
	}
	h.log.Info("组件实例已登记",
		"slug", item.Slug, "type", item.ComponentType, "version", item.Version)
	h.audit(r, p, 0, "component.create", "component_instance",
		strconv.FormatInt(item.ID, 10), item.Slug)
	writeOK(w, requestID, item)
}

// handleUpdateComponentInstance 更新组件实例。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleUpdateComponentInstance(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	id, ok := pathInt64(w, r, "component_id", requestID)
	if !ok {
		return
	}

	var req componentRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"name 不能为空", requestID)
		return
	}
	version := strings.TrimSpace(req.Version)
	if version == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"version 不能为空", requestID)
		return
	}
	if strings.EqualFold(version, "latest") {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"version 必须是固定版本号，禁止使用 latest", requestID)
		return
	}
	status := strings.TrimSpace(req.Status)
	if status == "" {
		status = "unknown"
	}
	if !allowedComponentStatus[status] {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"status 不合法", requestID)
		return
	}

	item, err := h.db.UpdateComponentInstance(r.Context(), id, req.Name,
		version, strings.TrimSpace(req.BaseURL), status,
		strings.TrimSpace(req.Description))
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "更新组件实例失败")
		return
	}
	h.log.Info("组件实例已更新", "component_id", id, "status", item.Status)
	h.audit(r, p, 0, "component.update", "component_instance",
		strconv.FormatInt(id, 10), item.Slug)
	writeOK(w, requestID, item)
}

// handleDeleteComponentInstance 删除组件实例。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleDeleteComponentInstance(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	id, ok := pathInt64(w, r, "component_id", requestID)
	if !ok {
		return
	}
	if err := h.db.DeleteComponentInstance(r.Context(), id); err != nil {
		writeStoreError(w, err, h.log, requestID, "删除组件实例失败")
		return
	}
	h.log.Info("组件实例已删除", "component_id", id)
	h.audit(r, p, 0, "component.delete", "component_instance",
		strconv.FormatInt(id, 10), "")
	writeOK(w, requestID, nil)
}

// buildComponentSlug 生成组件实例的唯一标识。
//
// 参数说明：
//   - componentType: [string] 组件类型
//   - name: [string] 显示名
//
// 返回说明：
//   - [string] 形如 newapi-main 的标识
//
// 说明：
//   - 类型与名称拼接后做 slug 化，
//   - 同类型不同名的组件不会撞标识。
func buildComponentSlug(componentType, name string) string {
	return slugify(componentType + "-" + name)
}

// slugify 把任意文本转成小写连字符标识。
//
// 参数说明：
//   - s: [string] 原始文本
//
// 返回说明：
//   - [string] slug 化后的标识
//
// 说明：
//   - 非 ASCII 字符（含中文）会被剔除，
//   - 因为 slug 会进 URL 与数据库唯一索引，必须是 URL 安全的 ASCII。
func slugify(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == '_' || r == ' ' || r == '.' || r == '/':
			// 连续的分隔符只保留一个，避免出现 "a--b"。
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		default:
			// 其余字符（含中文）直接跳过。
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "component"
	}
	return out
}

// registerComponentRoutes 注册组件实例的读写路由。
//
// 参数说明：
//   - mux: [*http.ServeMux] 路由表
//   - h: [*manageHandler] 处理器
//   - tm: [*auth.TokenManager] 令牌管理器
func registerComponentRoutes(
	mux *http.ServeMux,
	h *manageHandler,
	tm *auth.TokenManager,
	provider auth.StateProvider,
) {
	// 查询需要 component:read。
	mux.Handle("GET /api/v1/components",
		authenticate(tm, provider, requirePermission(auth.PermComponentRead,
			http.HandlerFunc(h.handleListComponentInstances))))
	mux.Handle("GET /api/v1/components/{component_id}",
		authenticate(tm, provider, requirePermission(auth.PermComponentRead,
			http.HandlerFunc(h.handleGetComponentInstance))))

	// 写入需要 component:write。
	mux.Handle("POST /api/v1/components",
		authenticate(tm, provider, requirePermission(auth.PermComponentWrite,
			http.HandlerFunc(h.handleCreateComponentInstance))))
	mux.Handle("PUT /api/v1/components/{component_id}",
		authenticate(tm, provider, requirePermission(auth.PermComponentWrite,
			http.HandlerFunc(h.handleUpdateComponentInstance))))
	mux.Handle("DELETE /api/v1/components/{component_id}",
		authenticate(tm, provider, requirePermission(auth.PermComponentWrite,
			http.HandlerFunc(h.handleDeleteComponentInstance))))
}
