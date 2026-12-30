package api

import (
	"net/http"
	"strconv"

	"github.com/magicCzc/EATC/controlplane/internal/auth"
	"github.com/magicCzc/EATC/controlplane/internal/store"
)

// orgHandler 处理组织层级相关的管理端接口。
//
// 说明：
//
//	所有接口都经过认证与 RBAC 中间件，
//	带 tenant_id 的路径还会做租户边界校验。
type orgHandler struct {
	// db 是数据库句柄。
	db *store.DB
	// log 是结构化日志器。
	log logger
}

// createTenantRequest 是创建企业的请求体。
type createTenantRequest struct {
	// Slug 是唯一短名。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// Description 是描述。
	Description string `json:"description"`
}

// createDepartmentRequest 是创建部门的请求体。
type createDepartmentRequest struct {
	// Slug 是唯一短名。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// ParentID 是上级部门 ID，0 或省略表示挂在企业根下。
	ParentID int64 `json:"parent_id"`
}

// createProjectRequest 是创建项目的请求体。
type createProjectRequest struct {
	// Slug 是唯一短名。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// DepartmentID 是所属部门 ID，0 表示直接挂在企业下。
	DepartmentID int64 `json:"department_id"`
	// Description 是描述。
	Description string `json:"description"`
}

// createApplicationRequest 是创建应用的请求体。
type createApplicationRequest struct {
	// Slug 是唯一短名。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// ProjectID 是所属项目 ID。
	ProjectID int64 `json:"project_id"`
	// Description 是描述。
	Description string `json:"description"`
}

// handleCreateTenant 处理创建企业。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *orgHandler) handleCreateTenant(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	var req createTenantRequest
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

	tenant, err := h.db.CreateTenant(r.Context(), req.Slug, req.Name, req.Description)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "创建企业")
		return
	}
	h.log.Info("企业已创建", "slug", tenant.Slug, "id", tenant.ID)
	writeOK(w, requestID, tenant)
}

// handleListTenants 处理企业列表。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *orgHandler) handleListTenants(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	tenants, err := h.db.ListTenants(r.Context())
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "查询企业列表")
		return
	}
	writeOK(w, requestID, tenants)
}

// handleCreateDepartment 处理创建部门。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *orgHandler) handleCreateDepartment(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	tenantID, ok := pathInt64(w, r, "tenant_id", requestID)
	if !ok {
		return
	}
	var req createDepartmentRequest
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

	dep, err := h.db.CreateDepartment(r.Context(),
		tenantID, req.ParentID, req.Slug, req.Name)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "创建部门")
		return
	}
	h.log.Info("部门已创建", "tenant_id", tenantID, "slug", dep.Slug,
		"path", dep.Path, "depth", dep.Depth)
	writeOK(w, requestID, dep)
}

// handleListDepartments 处理部门列表。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *orgHandler) handleListDepartments(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	tenantID, ok := pathInt64(w, r, "tenant_id", requestID)
	if !ok {
		return
	}
	deps, err := h.db.ListDepartments(r.Context(), tenantID)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "查询部门列表")
		return
	}
	writeOK(w, requestID, deps)
}

// handleCreateProject 处理创建项目。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *orgHandler) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	tenantID, ok := pathInt64(w, r, "tenant_id", requestID)
	if !ok {
		return
	}
	var req createProjectRequest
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

	project, err := h.db.CreateProject(r.Context(), tenantID,
		req.DepartmentID, req.Slug, req.Name, req.Description)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "创建项目")
		return
	}
	h.log.Info("项目已创建", "tenant_id", tenantID, "slug", project.Slug)
	writeOK(w, requestID, project)
}

// handleListProjects 处理项目列表。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *orgHandler) handleListProjects(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	tenantID, ok := pathInt64(w, r, "tenant_id", requestID)
	if !ok {
		return
	}
	projects, err := h.db.ListProjects(r.Context(), tenantID)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "查询项目列表")
		return
	}
	writeOK(w, requestID, projects)
}

// handleCreateApplication 处理创建应用。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *orgHandler) handleCreateApplication(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	tenantID, ok := pathInt64(w, r, "tenant_id", requestID)
	if !ok {
		return
	}
	var req createApplicationRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"请求体解析失败: "+err.Error(), requestID)
		return
	}
	if req.Slug == "" || req.Name == "" || req.ProjectID <= 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"slug、name、project_id 均不能为空", requestID)
		return
	}

	app, err := h.db.CreateApplication(r.Context(), tenantID,
		req.ProjectID, req.Slug, req.Name, req.Description)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "创建应用")
		return
	}
	h.log.Info("应用已创建", "tenant_id", tenantID, "slug", app.Slug)
	writeOK(w, requestID, app)
}

// handleListApplications 处理应用列表。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *orgHandler) handleListApplications(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	tenantID, ok := pathInt64(w, r, "tenant_id", requestID)
	if !ok {
		return
	}
	apps, err := h.db.ListApplications(r.Context(), tenantID)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "查询应用列表")
		return
	}
	writeOK(w, requestID, apps)
}

// handleDeleteDepartment 处理删除部门。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *orgHandler) handleDeleteDepartment(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	tenantID, ok := pathInt64(w, r, "tenant_id", requestID)
	if !ok {
		return
	}
	departmentID, ok := pathInt64(w, r, "department_id", requestID)
	if !ok {
		return
	}

	if err := h.db.DeleteDepartment(r.Context(), tenantID, departmentID); err != nil {
		writeStoreError(w, err, h.log, requestID, "删除部门")
		return
	}
	h.log.Info("部门已删除", "tenant_id", tenantID, "department_id", departmentID)
	writeOK(w, requestID, nil)
}

// handleDeleteProject 处理删除项目。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *orgHandler) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	tenantID, ok := pathInt64(w, r, "tenant_id", requestID)
	if !ok {
		return
	}
	projectID, ok := pathInt64(w, r, "project_id", requestID)
	if !ok {
		return
	}

	if err := h.db.DeleteProject(r.Context(), tenantID, projectID); err != nil {
		writeStoreError(w, err, h.log, requestID, "删除项目")
		return
	}
	h.log.Info("项目已删除", "tenant_id", tenantID, "project_id", projectID)
	writeOK(w, requestID, nil)
}

// handleDeleteApplication 处理删除应用。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
func (h *orgHandler) handleDeleteApplication(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	tenantID, ok := pathInt64(w, r, "tenant_id", requestID)
	if !ok {
		return
	}
	applicationID, ok := pathInt64(w, r, "application_id", requestID)
	if !ok {
		return
	}

	if err := h.db.DeleteApplication(r.Context(), tenantID, applicationID); err != nil {
		writeStoreError(w, err, h.log, requestID, "删除应用")
		return
	}
	h.log.Info("应用已删除", "tenant_id", tenantID, "application_id", applicationID)
	writeOK(w, requestID, nil)
}

// handleSubjectChain 处理主体组织链路查询。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//
// 说明：
//
//	该接口是「部门 → 项目 → 应用」层级聚合预算的支撑接口，
//	预算下发前需要先拿到完整祖先链才能做 min(parent, child) 计算。
func (h *orgHandler) handleSubjectChain(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-Id")
	subjectType := r.PathValue("subject_type")
	subjectID, ok := pathInt64(w, r, "subject_id", requestID)
	if !ok {
		return
	}

	chain, err := h.db.SubjectChain(r.Context(), subjectType, subjectID)
	if err != nil {
		writeStoreError(w, err, h.log, requestID, "查询主体链路")
		return
	}
	writeOK(w, requestID, chain)
}

// pathInt64 从路径参数中解析整数。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//   - name: [string] 路径参数名
//   - requestID: [string] 请求 ID
//
// 返回说明：
//   - [int64] 解析出的整数
//   - [bool] 是否解析成功（失败时已写出错误响应）
//
// pathInt64 解析路径中的整型参数。
//
// 参数说明：
//   - w: [http.ResponseWriter] 响应写入器
//   - r: [*http.Request] 请求
//   - name: [string] 路径参数名
//   - requestID: [string] 请求 ID
//
// 返回说明：
//   - [int64] 解析出的整数
//   - [bool] 是否解析成功（失败时已写出错误响应）
func pathInt64(
	w http.ResponseWriter,
	r *http.Request,
	name, requestID string,
) (int64, bool) {
	raw := r.PathValue(name)
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidParam,
			"路径参数 "+name+" 不是合法整数: "+raw, requestID)
		return 0, false
	}
	return v, true
}

// registerOrgRoutes 注册组织层级相关路由。
//
// 参数说明：
//   - mux: [*http.ServeMux] 路由表
//   - h: [*orgHandler] 处理器
//   - tm: [*auth.TokenManager] 令牌管理器
//
// 说明：
//
//	全部接口都需要认证；写操作额外要求对应权限码；
//	带 tenant_id 的接口额外做租户边界校验（requireTenantAccess）。
func registerOrgRoutes(
	mux *http.ServeMux,
	h *orgHandler,
	tm *auth.TokenManager,
	provider auth.StateProvider,
) {
	// 认证 + 权限 + 租户边界三层包装。
	// 说明：企业列表是平台级视图，只有平台管理员可读全部企业；
	//       普通主体只能看到自己所属企业（由数据层按主体过滤）。
	mux.Handle("POST /api/v1/tenants",
		authenticate(tm, provider, requirePermission(auth.PermTenantWrite,
			http.HandlerFunc(h.handleCreateTenant))))
	mux.Handle("GET /api/v1/tenants",
		authenticate(tm, provider, requirePermission(auth.PermTenantRead,
			http.HandlerFunc(h.handleListTenants))))

	mux.Handle("POST /api/v1/tenants/{tenant_id}/departments",
		authenticate(tm, provider, requirePermission(auth.PermDepartmentWrite,
			requireTenantAccess(http.HandlerFunc(h.handleCreateDepartment)))))
	mux.Handle("GET /api/v1/tenants/{tenant_id}/departments",
		authenticate(tm, provider, requirePermission(auth.PermDepartmentRead,
			requireTenantAccess(http.HandlerFunc(h.handleListDepartments)))))
	mux.Handle("DELETE /api/v1/tenants/{tenant_id}/departments/{department_id}",
		authenticate(tm, provider, requirePermission(auth.PermDepartmentWrite,
			requireTenantAccess(http.HandlerFunc(h.handleDeleteDepartment)))))

	mux.Handle("POST /api/v1/tenants/{tenant_id}/projects",
		authenticate(tm, provider, requirePermission(auth.PermProjectWrite,
			requireTenantAccess(http.HandlerFunc(h.handleCreateProject)))))
	mux.Handle("GET /api/v1/tenants/{tenant_id}/projects",
		authenticate(tm, provider, requirePermission(auth.PermProjectRead,
			requireTenantAccess(http.HandlerFunc(h.handleListProjects)))))
	mux.Handle("DELETE /api/v1/tenants/{tenant_id}/projects/{project_id}",
		authenticate(tm, provider, requirePermission(auth.PermProjectWrite,
			requireTenantAccess(http.HandlerFunc(h.handleDeleteProject)))))

	mux.Handle("POST /api/v1/tenants/{tenant_id}/applications",
		authenticate(tm, provider, requirePermission(auth.PermApplicationWrite,
			requireTenantAccess(http.HandlerFunc(h.handleCreateApplication)))))
	mux.Handle("GET /api/v1/tenants/{tenant_id}/applications",
		authenticate(tm, provider, requirePermission(auth.PermApplicationRead,
			requireTenantAccess(http.HandlerFunc(h.handleListApplications)))))
	mux.Handle("DELETE /api/v1/tenants/{tenant_id}/applications/{application_id}",
		authenticate(tm, provider, requirePermission(auth.PermApplicationWrite,
			requireTenantAccess(http.HandlerFunc(h.handleDeleteApplication)))))

	// 主体链路查询：需要查看权限，租户边界由数据层链路本身保证
	// （链路必定包含企业根，跨租户 ID 查不到）。
	mux.Handle("GET /api/v1/subjects/{subject_type}/{subject_id}/chain",
		authenticate(tm, provider, requirePermission(auth.PermApplicationRead,
			http.HandlerFunc(h.handleSubjectChain))))
}
