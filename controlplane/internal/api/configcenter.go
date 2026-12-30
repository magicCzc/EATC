// Package api —— 配置中心接口层。
//
// 职责：暴露配置版本（config_revisions）、发布记录（config_deployments）
// 与变更日志（config_change_logs）的读写接口。
//
// 权限模型：
//
//	读接口要求 config:read，写接口要求 config:write，
//	与 0006_rbac_seed.sql 中的权限种子一一对应。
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

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// configRevisionRequest 是创建配置版本的请求体。
type configRevisionRequest struct {
	// ConfigKey 是配置项路径，如 quota.tenants。
	ConfigKey string `json:"config_key"`
	// Content 是配置内容，必须是合法 JSON 对象或数组。
	Content json.RawMessage `json:"content"`
	// TenantID 是目标租户，缺省用当前上下文。
	TenantID int64 `json:"tenant_id"`
}

// configDeploymentRequest 是发布配置版本的请求体。
type configDeploymentRequest struct {
	// RevisionID 是要发布的配置版本 ID。
	RevisionID int64 `json:"revision_id"`
	// Target 是下发目标标识，缺省按 "all" 处理。
	Target string `json:"target"`
	// TenantID 是目标租户，缺省用配置版本自身的归属租户。
	TenantID int64 `json:"tenant_id"`
}

// configDeploymentStatusRequest 是回写配置下发结果的请求体。
type configDeploymentStatusRequest struct {
	// Status 是下发结果：succeeded 或 failed。
	Status string `json:"status"`
	// ErrorDetail 是失败原因，成功时可为空。
	ErrorDetail string `json:"error_detail"`
}

// configPublishResult 是发布配置版本的返回结构。
type configPublishResult struct {
	// Deployment 是本次新建的下发记录。
	Deployment *store.ConfigDeployment `json:"deployment"`
	// ChangeLog 是本次新建的变更日志。
	ChangeLog *store.ConfigChangeLog `json:"change_log"`
	// Revision 是发布后的配置版本。
	Revision *store.ConfigRevision `json:"revision"`
}

// handleListConfigRevisions 列出配置版本。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 查询参数：
//   - tenant_id: [int64] 租户 ID，缺省用当前上下文
//   - config_key: [string] 配置项路径过滤，空表示不限
//   - limit: [int] 行数上限，缺省 50，上限 200
//
// 返回说明：
//   - [200] 配置版本列表；[401] 未认证；[403] 越权；[500] 服务内部错误
func (h *manageHandler) handleListConfigRevisions(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := h.resolveConfigTenant(r, p)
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

	revisions, err := h.db.ListConfigRevisions(r.Context(), tenantID,
		queryParam(r, "config_key"), queryLimit(r))
	if err != nil {
		writeConfigStoreError(w, err, h.log, requestID, "查询配置版本列表失败")
		return
	}
	writeOK(w, requestID, revisions)
}

// handleGetConfigRevision 读取单个配置版本详情。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - revision_id: [int64] 配置版本 ID
//
// 返回说明：
//   - [200] 配置版本详情；[404] 版本不存在；[403] 越权；[500] 内部错误
func (h *manageHandler) handleGetConfigRevision(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	revisionID, ok := pathInt64(w, r, "revision_id", requestID)
	if !ok {
		return
	}

	revision, err := h.db.GetConfigRevision(r.Context(), revisionID)
	if err != nil {
		writeConfigStoreError(w, err, h.log, requestID, "查询配置版本失败")
		return
	}
	// IMPORTANT: 越权访问统一返回 403，
	// 不区分「不存在」还是「别人的」，避免泄露其他企业的配置内容。
	if !p.CanAccessTenant(revision.TenantID) {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权查看该企业的配置版本", requestID)
		return
	}
	writeOK(w, requestID, revision)
}

// handleCreateConfigRevision 创建配置版本。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 请求体：
//   - config_key: [string] 配置项路径（必填）
//   - content: [JSON] 配置内容（必填）
//   - tenant_id: [int64] 目标租户，缺省用当前上下文
//
// 返回说明：
//   - [200] 新建的配置版本；[401] 未认证；[403] 越权；
//     [409] 版本号冲突；[422] 参数不合法；[500] 内部错误
//
// 说明：
//
//	内容与最新版本一致时会命中幂等去重，返回已有版本而不是新建。
func (h *manageHandler) handleCreateConfigRevision(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	var req configRevisionRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}

	configKey := strings.TrimSpace(req.ConfigKey)
	if configKey == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"config_key 不能为空", requestID)
		return
	}
	// 内容必须存在且不是 JSON null，否则等于「提交了一个空配置」。
	if len(req.Content) == 0 || string(req.Content) == "null" {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"content 不能为空", requestID)
		return
	}

	tenantID, err := h.resolveConfigTenant(r, p)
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
	// 显式指定租户时仍要过边界校验。
	if req.TenantID > 0 {
		if !p.CanAccessTenant(req.TenantID) {
			writeError(w, http.StatusForbidden, CodeForbidden,
				"无权在该企业下创建配置版本", requestID)
			return
		}
		tenantID = req.TenantID
	}
	// 配置版本必须归属于某个具体企业，平台级全租户视图无法承载版本。
	if tenantID == 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"创建配置版本必须指定租户", requestID)
		return
	}

	var createdBy *int64
	if p.UserID > 0 {
		createdBy = &p.UserID
	}

	revision, err := h.db.CreateConfigRevision(r.Context(), tenantID,
		configKey, req.Content, createdBy)
	if err != nil {
		writeConfigStoreError(w, err, h.log, requestID, "创建配置版本失败")
		return
	}
	h.log.Info("配置版本已创建", "config_key", revision.ConfigKey,
		"version", revision.Version, "tenant_id", tenantID)
	h.audit(r, p, tenantID, "config.revision.create", "config_revision",
		strconv.FormatInt(revision.ID, 10), revision.ConfigKey)
	writeOK(w, requestID, revision)
}

// handleListConfigDeployments 列出配置发布记录。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 查询参数：
//   - tenant_id: [int64] 租户 ID，缺省用当前上下文
//   - revision_id: [int64] 配置版本 ID 过滤，缺省不限
//   - limit: [int] 行数上限，缺省 50，上限 200
//
// 返回说明：
//   - [200] 发布记录列表；[401] 未认证；[403] 越权；[500] 服务内部错误
func (h *manageHandler) handleListConfigDeployments(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := h.resolveConfigTenant(r, p)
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

	// revision_id 允许为空（不限），给了就必须能解析成整数。
	revisionID := int64(0)
	if raw := queryParam(r, "revision_id"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
				"查询参数 revision_id 不是合法整数", requestID)
			return
		}
		revisionID = parsed
	}

	deployments, err := h.db.ListConfigDeployments(r.Context(), tenantID,
		revisionID, queryLimit(r))
	if err != nil {
		writeConfigStoreError(w, err, h.log, requestID,
			"查询配置发布记录失败")
		return
	}
	writeOK(w, requestID, deployments)
}

// handleCreateConfigDeployment 发布配置版本。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 请求体：
//   - revision_id: [int64] 要发布的配置版本 ID（必填）
//   - target: [string] 下发目标标识，缺省 "all"
//   - tenant_id: [int64] 目标租户，必须与配置版本归属一致
//
// 返回说明：
//   - [200] 发布结果（下发记录 + 变更日志 + 配置版本）；
//     [401] 未认证；[403] 越权；[404] 版本不存在；[422] 参数不合法
//
// 说明：
//
//	发布会在一个事务里同时写下发记录、推进版本状态、记变更日志。
//	下发记录初始状态是 pending，等待真正的下发方回写结果。
func (h *manageHandler) handleCreateConfigDeployment(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	var req configDeploymentRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	if req.RevisionID <= 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"revision_id 必填且必须是正整数", requestID)
		return
	}

	// 先取配置版本：租户归属以它为准。
	revision, err := h.db.GetConfigRevision(r.Context(), req.RevisionID)
	if err != nil {
		writeConfigStoreError(w, err, h.log, requestID, "查询配置版本失败")
		return
	}
	if !p.CanAccessTenant(revision.TenantID) {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权发布该企业的配置版本", requestID)
		return
	}
	// 显式传了租户就必须与配置版本归属一致，防止张冠李戴。
	if req.TenantID > 0 && req.TenantID != revision.TenantID {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"tenant_id 与配置版本所属企业不一致", requestID)
		return
	}

	target := strings.TrimSpace(req.Target)
	if target == "" {
		target = "all"
	}

	var operator *int64
	if p.UserID > 0 {
		operator = &p.UserID
	}

	deployment, changeLog, err := h.db.PublishConfigRevision(r.Context(),
		revision.ID, target, operator, requestID)
	if err != nil {
		writeConfigStoreError(w, err, h.log, requestID, "发布配置版本失败")
		return
	}

	// 回读发布后的版本，让前端拿到 published 状态与发布时间。
	published, err := h.db.GetConfigRevision(r.Context(), revision.ID)
	if err != nil {
		writeConfigStoreError(w, err, h.log, requestID, "查询配置版本失败")
		return
	}

	h.log.Info("配置版本已发布", "revision_id", revision.ID,
		"target", target, "tenant_id", revision.TenantID)
	h.audit(r, p, revision.TenantID, "config.revision.publish",
		"config_revision", strconv.FormatInt(revision.ID, 10), target)

	writeOK(w, requestID, configPublishResult{
		Deployment: deployment,
		ChangeLog:  changeLog,
		Revision:   published,
	})
}

// handleFinishConfigDeployment 回写配置下发结果。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 路径参数：
//   - deployment_id: [int64] 配置下发记录 ID
//
// 请求体：
//   - status: [string] succeeded 或 failed（必填）
//   - error_detail: [string] 失败原因
//
// 返回说明：
//   - [200] 回写后的下发记录；[401] 未认证；[403] 越权；
//     [404] 记录不存在；[422] 状态非法；[500] 内部错误
func (h *manageHandler) handleFinishConfigDeployment(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	deploymentID, ok := pathInt64(w, r, "deployment_id", requestID)
	if !ok {
		return
	}

	var req configDeploymentStatusRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	status := strings.TrimSpace(req.Status)
	if status != store.ConfigDeploymentStatusSucceeded &&
		status != store.ConfigDeploymentStatusFailed {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"status 只能是 succeeded 或 failed", requestID)
		return
	}

	// 先读下发记录，确认它的租户归属，再决定是否允许回写。
	deployment, err := h.db.GetConfigDeployment(r.Context(), deploymentID)
	if err != nil {
		writeConfigStoreError(w, err, h.log, requestID, "查询配置下发记录失败")
		return
	}
	if !p.CanAccessTenant(deployment.TenantID) {
		writeError(w, http.StatusForbidden, CodeForbidden,
			"无权操作该企业的配置下发记录", requestID)
		return
	}

	finished, err := h.db.FinishConfigDeployment(r.Context(), deploymentID,
		status, strings.TrimSpace(req.ErrorDetail))
	if err != nil {
		writeConfigStoreError(w, err, h.log, requestID,
			"回写配置下发结果失败")
		return
	}
	h.log.Info("配置下发结果已回写", "deployment_id", deploymentID,
		"status", status)
	h.audit(r, p, deployment.TenantID, "config.deployment.finish",
		"config_deployment", strconv.FormatInt(deploymentID, 10), status)
	writeOK(w, requestID, finished)
}

// handleListConfigChangeLogs 列出配置变更日志。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 查询参数：
//   - tenant_id: [int64] 租户 ID，缺省用当前上下文
//   - config_key: [string] 配置项路径过滤，空表示不限
//   - limit: [int] 行数上限，缺省 50，上限 200
//
// 返回说明：
//   - [200] 变更日志列表；[401] 未认证；[403] 越权；[500] 服务内部错误
func (h *manageHandler) handleListConfigChangeLogs(
	w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized,
			"未认证或令牌已过期", requestID)
		return
	}

	tenantID, err := h.resolveConfigTenant(r, p)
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

	logs, err := h.db.ListConfigChangeLogs(r.Context(), tenantID,
		queryParam(r, "config_key"), queryLimit(r))
	if err != nil {
		writeConfigStoreError(w, err, h.log, requestID, "查询配置变更日志失败")
		return
	}
	writeOK(w, requestID, logs)
}

// resolveConfigTenant 解析配置中心的目标租户。
//
// 参数说明：
//   - r: [*http.Request] 请求
//   - p: [*auth.Principal] 当前主体
//
// 返回说明：
//   - [int64] 租户 ID，0 表示不限（平台管理员未指定时）
//   - [error] 越权返回 tenantAccessError，参数非法返回解析错误
//
// 说明：
//
//	与 manage 侧 resolveQueryTenant 保持同一租户边界语义：
//	租户主体锁定自己的租户，平台管理员可看全平台。
//
//	IMPORTANT: 这里额外补了一道「租户上下文必须非空」的闸。
//	普通主体若没有绑定租户（TenantID=0），返回值 0 会被下游
//	当成「不限租户」，等于把全平台配置放出来，必须直接拒绝。
func (h *manageHandler) resolveConfigTenant(
	r *http.Request,
	p *auth.Principal,
) (int64, error) {
	tenantID, err := h.resolveQueryTenant(r, p)
	if err != nil {
		return 0, err
	}
	if tenantID == 0 && !p.IsPlatformAdmin() {
		return 0, errForbiddenTenant
	}
	return tenantID, nil
}

// writeConfigStoreError 把配置中心的存储层错误映射为 HTTP 响应。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - err: [error] 存储层返回的错误
//   - log: [logger] 日志器
//   - requestID: [string] 请求 ID
//   - fallbackMsg: [string] 兜底错误描述
//
// 说明：
//
//	ErrInvalidConfig 是入参问题，返回 422；
//	其余错误复用统一的 writeStoreError 映射（404/409/500）。
func writeConfigStoreError(
	w http.ResponseWriter,
	err error,
	log logger,
	requestID string,
	fallbackMsg string,
) {
	if errors.Is(err, store.ErrInvalidConfig) {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			err.Error(), requestID)
		return
	}
	writeStoreError(w, err, log, requestID, fallbackMsg)
}

// registerConfigCenterRoutes 注册配置中心的读写路由。
//
// 参数说明：
//   - mux: [*http.ServeMux] 路由表
//   - h: [*manageHandler] 处理器
//   - tm: [*auth.TokenManager] 令牌管理器
//
// 路由清单：
//   - GET  /api/v1/config/revisions               列出配置版本
//   - GET  /api/v1/config/revisions/{revision_id}  配置版本详情
//   - POST /api/v1/config/revisions               创建配置版本
//   - GET  /api/v1/config/deployments             列出发布记录
//   - POST /api/v1/config/deployments             发布配置版本
//   - POST /api/v1/config/deployments/{id}/status 回写下发结果
//   - GET  /api/v1/config/changes                 列出变更日志
func registerConfigCenterRoutes(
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

	// 读操作需要 config:read。
	guard("GET /api/v1/config/revisions", auth.PermConfigRead,
		h.handleListConfigRevisions)
	guard("GET /api/v1/config/revisions/{revision_id}", auth.PermConfigRead,
		h.handleGetConfigRevision)
	guard("GET /api/v1/config/deployments", auth.PermConfigRead,
		h.handleListConfigDeployments)
	guard("GET /api/v1/config/changes", auth.PermConfigRead,
		h.handleListConfigChangeLogs)

	// 写操作需要 config:write。
	guard("POST /api/v1/config/revisions", auth.PermConfigWrite,
		h.handleCreateConfigRevision)
	guard("POST /api/v1/config/deployments", auth.PermConfigWrite,
		h.handleCreateConfigDeployment)
	guard("POST /api/v1/config/deployments/{deployment_id}/status",
		auth.PermConfigWrite, h.handleFinishConfigDeployment)
}
