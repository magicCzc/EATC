package api

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
)

// providerRequest 是供应商的写入请求体。
//
// 说明：
//   - slug 只在创建时提供，更新不允许改 slug，
//     因为 slug 会被其它表和运行时配置引用。
type providerRequest struct {
	// Slug 是唯一标识，仅创建时使用。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// ProviderType 是供应商类型。
	ProviderType string `json:"provider_type"`
	// BaseURL 是上游地址。
	BaseURL string `json:"base_url"`
	// Status 是状态：active/disabled。
	Status string `json:"status"`
	// Description 是描述。
	Description string `json:"description"`
}

// modelRequest 是逻辑模型的写入请求体。
type modelRequest struct {
	// Slug 是唯一标识，即业务方请求里的模型名，仅创建时使用。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// ModelType 是模型类型。
	ModelType string `json:"model_type"`
	// Status 是状态：active/disabled。
	Status string `json:"status"`
	// Description 是描述。
	Description string `json:"description"`
	// Capabilities 是模型能力参数。
	//
	// 说明：
	//
	//	约定键：max_input_tokens / max_output_tokens / output_token_param
	//	（max_tokens、max_completion_tokens）/ supports_tools / supports_streaming。
	//	网关据此决定按什么参数名注入输出上限。
	//	省略时表示能力未知，网关退化为「只裁剪不注入」的保守行为。
	Capabilities map[string]any `json:"capabilities"`
}

// deploymentRequest 是模型部署实例的写入请求体。
type deploymentRequest struct {
	// ProviderID 是供应商 ID。
	ProviderID int64 `json:"provider_id"`
	// DeploymentName 是部署名。
	DeploymentName string `json:"deployment_name"`
	// UpstreamModel 是上游真实模型名。
	UpstreamModel string `json:"upstream_model"`
	// Priority 是优先级，越小越优先。
	Priority int `json:"priority"`
	// Weight 是同优先级下的流量权重。
	Weight int `json:"weight"`
	// Status 是状态：active/disabled。
	Status string `json:"status"`
	// TenantID 是归属租户。
	//
	// 说明：
	//
	//	0（省略）表示全局共享部署——所有租户都能路由到；
	//	非 0 表示租户专属部署——只有该租户能路由到。
	//	这是路由层的租户隔离手段。
	TenantID int64 `json:"tenant_id"`
}

// 供应商类型白名单。
var allowedProviderTypes = map[string]bool{
	"openai":    true,
	"anthropic": true,
	"azure":     true,
	"qwen":      true,
	"local":     true,
}

// 模型类型白名单。
//
// 说明：
//
//	必须与网关 endpoint_class.go 的类别常量对齐——
//	模型被登记为审核类，动态分类也应归到 moderation，
//	否则两套口径会互相矛盾。
var allowedModelTypes = map[string]bool{
	"chat":       true,
	"embedding":  true,
	"rerank":     true,
	"image":      true,
	"audio":      true,
	"moderation": true,
	"other":      true,
}

// 目录资源的合法状态。
var allowedCatalogStatus = map[string]bool{
	"active":   true,
	"disabled": true,
}

// handleCreateProvider 新建模型供应商。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleCreateProvider(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	var req providerRequest
	if err := decodeJSONBody(r, &req); err != nil {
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
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"name 不能为空", requestID)
		return
	}
	providerType := strings.TrimSpace(req.ProviderType)
	if providerType == "" {
		providerType = "openai"
	}
	if !allowedProviderTypes[providerType] {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"provider_type 不合法", requestID)
		return
	}

	provider, err := h.db.CreateProvider(r.Context(), req.Slug, req.Name,
		providerType, strings.TrimSpace(req.BaseURL),
		strings.TrimSpace(req.Description))
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "创建供应商失败")
		return
	}
	h.log.Info("供应商已创建", "slug", provider.Slug, "type", provider.ProviderType)
	// 模型目录是全局资源，不归属具体租户，审计 tenant_id 记 0。
	h.audit(r, p, 0, "provider.create", "provider",
		strconv.FormatInt(provider.ID, 10), provider.Slug)
	writeOK(w, requestID, provider)
}

// handleUpdateProvider 更新模型供应商。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleUpdateProvider(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	id, ok := pathInt64(w, r, "provider_id", requestID)
	if !ok {
		return
	}

	var req providerRequest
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
	providerType := strings.TrimSpace(req.ProviderType)
	if providerType == "" {
		providerType = "openai"
	}
	if !allowedProviderTypes[providerType] {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"provider_type 不合法", requestID)
		return
	}
	status := strings.TrimSpace(req.Status)
	if status == "" {
		status = "active"
	}
	if !allowedCatalogStatus[status] {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"status 不合法", requestID)
		return
	}

	provider, err := h.db.UpdateProvider(r.Context(), id, req.Name,
		providerType, strings.TrimSpace(req.BaseURL), status,
		strings.TrimSpace(req.Description))
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "更新供应商失败")
		return
	}
	h.log.Info("供应商已更新", "provider_id", id, "status", provider.Status)
	h.audit(r, p, 0, "provider.update", "provider",
		strconv.FormatInt(id, 10), provider.Slug)
	writeOK(w, requestID, provider)
}

// handleDeleteProvider 删除模型供应商。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleDeleteProvider(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	id, ok := pathInt64(w, r, "provider_id", requestID)
	if !ok {
		return
	}
	if err := h.db.DeleteProvider(r.Context(), id); err != nil {
		writeStoreError(w, err, h.log, requestID, "删除供应商失败")
		return
	}
	h.log.Info("供应商已删除", "provider_id", id)
	h.audit(r, p, 0, "provider.delete", "provider",
		strconv.FormatInt(id, 10), "")
	writeOK(w, requestID, nil)
}

// handleCreateModel 新建逻辑模型。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleCreateModel(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	var req modelRequest
	if err := decodeJSONBody(r, &req); err != nil {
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
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"name 不能为空", requestID)
		return
	}
	modelType := strings.TrimSpace(req.ModelType)
	if modelType == "" {
		modelType = "chat"
	}
	if !allowedModelTypes[modelType] {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"model_type 不合法", requestID)
		return
	}

	model, err := h.db.CreateModel(r.Context(), req.Slug, req.Name,
		modelType, strings.TrimSpace(req.Description), req.Capabilities)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "创建模型失败")
		return
	}
	h.log.Info("模型已创建", "slug", model.Slug, "type", model.ModelType)
	h.audit(r, p, 0, "model.create", "model",
		strconv.FormatInt(model.ID, 10), model.Slug)
	writeOK(w, requestID, model)
}

// handleUpdateModel 更新逻辑模型。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleUpdateModel(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	id, ok := pathInt64(w, r, "model_id", requestID)
	if !ok {
		return
	}

	var req modelRequest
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
	modelType := strings.TrimSpace(req.ModelType)
	if modelType == "" {
		modelType = "chat"
	}
	if !allowedModelTypes[modelType] {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"model_type 不合法", requestID)
		return
	}
	status := strings.TrimSpace(req.Status)
	if status == "" {
		status = "active"
	}
	if !allowedCatalogStatus[status] {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"status 不合法", requestID)
		return
	}

	model, err := h.db.UpdateModel(r.Context(), id, req.Name, modelType,
		status, strings.TrimSpace(req.Description), req.Capabilities)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "更新模型失败")
		return
	}
	h.log.Info("模型已更新", "model_id", id, "status", model.Status)
	h.audit(r, p, 0, "model.update", "model",
		strconv.FormatInt(id, 10), model.Slug)
	writeOK(w, requestID, model)
}

// handleDeleteModel 删除逻辑模型。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleDeleteModel(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	id, ok := pathInt64(w, r, "model_id", requestID)
	if !ok {
		return
	}
	if err := h.db.DeleteModel(r.Context(), id); err != nil {
		writeStoreError(w, err, h.log, requestID, "删除模型失败")
		return
	}
	h.log.Info("模型已删除", "model_id", id)
	h.audit(r, p, 0, "model.delete", "model",
		strconv.FormatInt(id, 10), "")
	writeOK(w, requestID, nil)
}

// handleCreateModelDeployment 新建模型部署实例。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleCreateModelDeployment(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	modelID, ok := pathInt64(w, r, "model_id", requestID)
	if !ok {
		return
	}

	var req deploymentRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}

	req.DeploymentName = strings.TrimSpace(req.DeploymentName)
	if req.DeploymentName == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"deployment_name 不能为空", requestID)
		return
	}
	if req.ProviderID <= 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"provider_id 必须为正整数", requestID)
		return
	}
	// weight 有 CHECK (weight > 0) 约束，这里提前拦掉，
	// 避免用户填 0 时收到无意义的数据库错误。
	if req.Weight <= 0 {
		req.Weight = 1
	}
	if req.Priority < 0 {
		req.Priority = 100
	}

	deployment, err := h.db.CreateModelDeployment(r.Context(), modelID,
		req.ProviderID, req.DeploymentName,
		strings.TrimSpace(req.UpstreamModel), req.Priority, req.Weight,
		req.TenantID)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "创建模型部署失败")
		return
	}
	h.log.Info("模型部署已创建", "model_id", modelID,
		"deployment_id", deployment.ID, "priority", deployment.Priority)
	h.audit(r, p, 0, "model_deployment.create", "model_deployment",
		strconv.FormatInt(deployment.ID, 10), deployment.DeploymentName)
	writeOK(w, requestID, deployment)
}

// handleUpdateModelDeployment 更新模型部署实例。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 说明：
//   - 这是调整 Fallback 顺序与权重的入口，
//   - priority 越小越优先，weight 是同优先级下的流量权重。
func (h *manageHandler) handleUpdateModelDeployment(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	id, ok := pathInt64(w, r, "deployment_id", requestID)
	if !ok {
		return
	}

	var req deploymentRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}

	req.DeploymentName = strings.TrimSpace(req.DeploymentName)
	if req.DeploymentName == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"deployment_name 不能为空", requestID)
		return
	}
	if req.Weight <= 0 {
		req.Weight = 1
	}
	if req.Priority < 0 {
		req.Priority = 100
	}
	status := strings.TrimSpace(req.Status)
	if status == "" {
		status = "active"
	}
	if !allowedCatalogStatus[status] {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"status 不合法", requestID)
		return
	}

	deployment, err := h.db.UpdateModelDeployment(r.Context(), id,
		req.DeploymentName, strings.TrimSpace(req.UpstreamModel),
		req.Priority, req.Weight, status, req.TenantID)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "更新模型部署失败")
		return
	}
	h.log.Info("模型部署已更新", "deployment_id", id,
		"priority", deployment.Priority, "weight", deployment.Weight)
	h.audit(r, p, 0, "model_deployment.update", "model_deployment",
		strconv.FormatInt(id, 10), deployment.DeploymentName)
	writeOK(w, requestID, deployment)
}

// handleDeleteModelDeployment 删除模型部署实例。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *manageHandler) handleDeleteModelDeployment(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	id, ok := pathInt64(w, r, "deployment_id", requestID)
	if !ok {
		return
	}
	if err := h.db.DeleteModelDeployment(r.Context(), id); err != nil {
		writeStoreError(w, err, h.log, requestID, "删除模型部署失败")
		return
	}
	h.log.Info("模型部署已删除", "deployment_id", id)
	h.audit(r, p, 0, "model_deployment.delete", "model_deployment",
		strconv.FormatInt(id, 10), "")
	writeOK(w, requestID, nil)
}

// registerCatalogRoutes 注册模型目录的写路由。
//
// 参数说明：
//   - mux: [*http.ServeMux] 路由表
//   - h: [*manageHandler] 处理器
//   - tm: [*auth.TokenManager] 令牌管理器
func registerCatalogRoutes(
	mux *http.ServeMux,
	h *manageHandler,
	tm *auth.TokenManager,
	provider auth.StateProvider,
) {
	// guard 统一挂载「认证 + 权限校验」两层中间件。
	//
	// 说明：perm 参数当前全部为 auth.PermModelWrite，
	// 但保留参数是为了后续能细分权限（如「供应商可写、模型只读」）。
	//nolint:unparam // 参数是刻意保留的扩展点，不是冗余。
	guard := func(pattern, perm string,
		handler http.HandlerFunc) {
		mux.Handle(pattern,
			authenticate(tm, provider, requirePermission(perm, handler)))
	}

	// 供应商。
	guard("POST /api/v1/providers", auth.PermModelWrite, h.handleCreateProvider)
	guard("PUT /api/v1/providers/{provider_id}", auth.PermModelWrite,
		h.handleUpdateProvider)
	guard("DELETE /api/v1/providers/{provider_id}", auth.PermModelWrite,
		h.handleDeleteProvider)

	// 逻辑模型。
	guard("POST /api/v1/models", auth.PermModelWrite, h.handleCreateModel)
	guard("PUT /api/v1/models/{model_id}", auth.PermModelWrite,
		h.handleUpdateModel)
	guard("DELETE /api/v1/models/{model_id}", auth.PermModelWrite,
		h.handleDeleteModel)

	// 模型部署实例（Fallback 路由）。
	guard("POST /api/v1/models/{model_id}/deployments", auth.PermModelWrite,
		h.handleCreateModelDeployment)
	guard("PUT /api/v1/deployments/{deployment_id}", auth.PermModelWrite,
		h.handleUpdateModelDeployment)
	guard("DELETE /api/v1/deployments/{deployment_id}", auth.PermModelWrite,
		h.handleDeleteModelDeployment)
}
