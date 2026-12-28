package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrNotFound 表示目标记录不存在。
var ErrNotFound = errors.New("记录不存在")

// ErrConflict 表示唯一约束冲突（重复的 slug 或哈希）。
var ErrConflict = errors.New("记录已存在")

// ErrInvalidSubject 表示主体类型非法。
//
// 说明：
//   这是调用方的参数错误（而非服务端故障），
//   上层据此返回 422 而不是 500。
var ErrInvalidSubject = errors.New("主体类型非法")

// ErrOrgHasChildren 表示组织层级节点下仍有子节点，不能删除。
var ErrOrgHasChildren = errors.New("该节点下仍有下级节点，请先删除下级")

// Tenant 是企业的数据模型。
type Tenant struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// Slug 是唯一短名。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// Status 是状态：active/suspended/archived。
	Status string `json:"status"`
	// Description 是描述。
	Description string `json:"description"`
	// CreatedAt 是创建时间。
	CreatedAt time.Time `json:"created_at"`
}

// Department 是部门的数据模型。
type Department struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// TenantID 是所属企业。
	TenantID int64 `json:"tenant_id"`
	// ParentID 是上级部门，根下直属为 0。
	ParentID int64 `json:"parent_id"`
	// Slug 是唯一短名。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// Path 是物化路径，形如 /3/11/。
	Path string `json:"path"`
	// Depth 是层级深度。
	Depth int `json:"depth"`
	// Status 是状态。
	Status string `json:"status"`
}

// Project 是项目的数据模型。
type Project struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// TenantID 是所属企业。
	TenantID int64 `json:"tenant_id"`
	// DepartmentID 是所属部门，0 表示直接挂在企业下。
	DepartmentID int64 `json:"department_id"`
	// Slug 是唯一短名。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// Status 是状态。
	Status string `json:"status"`
	// Description 是描述。
	Description string `json:"description"`
}

// Application 是应用的数据模型。
type Application struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// TenantID 是所属企业。
	TenantID int64 `json:"tenant_id"`
	// ProjectID 是所属项目。
	ProjectID int64 `json:"project_id"`
	// Slug 是唯一短名。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// Status 是状态。
	Status string `json:"status"`
	// Description 是描述。
	Description string `json:"description"`
	// CreatedAt 是创建时间。
	CreatedAt time.Time `json:"created_at"`
}

// CreateTenant 新建企业。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - slug: [string] 唯一短名
//   - name: [string] 显示名
//   - description: [string] 描述
//
// 返回说明：
//   - [*Tenant] 新建的企业
//   - [error] 执行失败时的错误（slug 冲突返回 ErrConflict）
func (d *DB) CreateTenant(
	ctx context.Context,
	slug, name, description string,
) (*Tenant, error) {
	const q = `
INSERT INTO tenants (slug, name, description)
VALUES ($1, $2, $3)
RETURNING id, slug, name, status, description, created_at`
	t := &Tenant{}
	err := d.pool.QueryRow(ctx, q, slug, name, description).Scan(
		&t.ID, &t.Slug, &t.Name, &t.Status, &t.Description, &t.CreatedAt)
	if err != nil {
		return nil, wrapWriteError(err, "创建企业失败")
	}
	return t, nil
}

// GetTenant 按 ID 读取企业。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 企业 ID
//
// 返回说明：
//   - [*Tenant] 企业
//   - [error] 不存在返回 ErrNotFound
func (d *DB) GetTenant(ctx context.Context, id int64) (*Tenant, error) {
	const q = `
SELECT id, slug, name, status, description
FROM tenants WHERE id = $1`
	t := &Tenant{}
	err := d.pool.QueryRow(ctx, q, id).Scan(
		&t.ID, &t.Slug, &t.Name, &t.Status, &t.Description)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询企业失败: %w", err)
	}
	return t, nil
}

// GetTenantBySlug 按唯一短名查企业。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - slug: [string] 企业唯一短名
//
// 返回说明：
//   - [*Tenant] 企业
//   - [error] 不存在返回 ErrNotFound
//
// 说明：
//   登录时用户按 slug 指定目标企业，避免前端先查一遍企业列表再提交 ID。
func (d *DB) GetTenantBySlug(
	ctx context.Context,
	slug string,
) (*Tenant, error) {
	const q = `
SELECT id, slug, name, status, description
FROM tenants WHERE slug = $1`
	t := &Tenant{}
	err := d.pool.QueryRow(ctx, q, slug).Scan(
		&t.ID, &t.Slug, &t.Name, &t.Status, &t.Description)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询企业失败: %w", err)
	}
	return t, nil
}

// ListTenants 列出全部企业。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [[]*Tenant] 企业列表
//   - [error] 执行失败时的错误
func (d *DB) ListTenants(ctx context.Context) ([]*Tenant, error) {
	// NOTE: created_at 必须 SELECT 出来——前端表格有「创建时间」列，
	// 漏选会让该列永远显示兜底值而不是真实时间。
	const q = `
SELECT id, slug, name, status, description, created_at
FROM tenants ORDER BY id`
	rows, err := d.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("查询企业列表失败: %w", err)
	}
	defer rows.Close()

	result := make([]*Tenant, 0)
	for rows.Next() {
		t := &Tenant{}
		if err := rows.Scan(&t.ID, &t.Slug, &t.Name,
			&t.Status, &t.Description, &t.CreatedAt); err != nil {
			return nil, fmt.Errorf("扫描企业记录失败: %w", err)
		}
		result = append(result, t)
	}
	return result, rows.Err()
}

// CreateDepartment 新建部门。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 所属企业 ID
//   - parentID: [int64] 上级部门 ID，0 表示挂在企业根下
//   - slug: [string] 唯一短名
//   - name: [string] 显示名
//
// 返回说明：
//   - [*Department] 新建的部门
//   - [error] 执行失败时的错误
//
// 说明：
//   物化路径与深度由服务端根据父节点推导，
//   不接受调用方直接指定，避免路径与实际层级不一致。
func (d *DB) CreateDepartment(
	ctx context.Context,
	tenantID, parentID int64,
	slug, name string,
) (*Department, error) {
	// 推导父节点的路径与深度。
	var (
		parentPath string
		parentDepth int
	)
	if parentID > 0 {
		const parentQ = `
SELECT path, depth FROM departments WHERE id = $1 AND tenant_id = $2`
		err := d.pool.QueryRow(ctx, parentQ, parentID, tenantID).Scan(
			&parentPath, &parentDepth)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("上级部门不存在: %d", parentID)
		}
		if err != nil {
			return nil, fmt.Errorf("查询上级部门失败: %w", err)
		}
	} else {
		parentPath = "/"
		parentDepth = 0
	}

	const q = `
INSERT INTO departments (tenant_id, parent_id, slug, name, path, depth)
VALUES ($1, $2, $3, $4, '', $5)
RETURNING id`
	dep := &Department{
		TenantID: tenantID,
		ParentID: parentID,
		Slug:     slug,
		Name:     name,
		Depth:    parentDepth + 1,
	}
	if err := d.pool.QueryRow(ctx, q, tenantID, nullInt64(parentID),
		slug, name, dep.Depth).Scan(&dep.ID); err != nil {
		return nil, wrapWriteError(err, "创建部门失败")
	}

	// 路径在插入后回填：需要自增 ID 才能拼出完整路径。
	newPath := fmt.Sprintf("%s%d/", parentPath, dep.ID)
	if _, err := d.pool.Exec(ctx,
		"UPDATE departments SET path = $1 WHERE id = $2", newPath, dep.ID); err != nil {
		return nil, fmt.Errorf("回填部门物化路径失败: %w", err)
	}
	dep.Path = newPath
	return dep, nil
}

// ListDepartments 列出企业的全部部门。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 企业 ID
//
// 返回说明：
//   - [[]*Department] 部门列表，按路径排序（自然呈现树形顺序）
//   - [error] 执行失败时的错误
func (d *DB) ListDepartments(
	ctx context.Context,
	tenantID int64,
) ([]*Department, error) {
	const q = `
SELECT id, tenant_id, parent_id, slug, name, path, depth, status
FROM departments WHERE tenant_id = $1
ORDER BY path`
	rows, err := d.pool.Query(ctx, q, tenantID)
	if err != nil {
		return nil, fmt.Errorf("查询部门列表失败: %w", err)
	}
	defer rows.Close()

	result := make([]*Department, 0)
	for rows.Next() {
		var parentID *int64
		dep := &Department{}
		if err := rows.Scan(&dep.ID, &dep.TenantID, &parentID, &dep.Slug,
			&dep.Name, &dep.Path, &dep.Depth, &dep.Status); err != nil {
			return nil, fmt.Errorf("扫描部门记录失败: %w", err)
		}
		dep.ParentID = valueOrZero(parentID)
		result = append(result, dep)
	}
	return result, rows.Err()
}

// CreateProject 新建项目。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 所属企业 ID
//   - departmentID: [int64] 所属部门 ID，0 表示直接挂在企业下
//   - slug: [string] 唯一短名
//   - name: [string] 显示名
//   - description: [string] 描述
//
// 返回说明：
//   - [*Project] 新建的项目
//   - [error] 执行失败时的错误
func (d *DB) CreateProject(
	ctx context.Context,
	tenantID, departmentID int64,
	slug, name, description string,
) (*Project, error) {
	const q = `
INSERT INTO projects (tenant_id, department_id, slug, name, description)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, status`
	p := &Project{
		TenantID:     tenantID,
		DepartmentID: departmentID,
		Slug:         slug,
		Name:         name,
		Description:  description,
	}
	err := d.pool.QueryRow(ctx, q, tenantID, nullInt64(departmentID),
		slug, name, description).Scan(&p.ID, &p.Status)
	if err != nil {
		return nil, wrapWriteError(err, "创建项目失败")
	}
	return p, nil
}

// ListProjects 列出企业的全部项目。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 企业 ID
//
// 返回说明：
//   - [[]*Project] 项目列表
//   - [error] 执行失败时的错误
func (d *DB) ListProjects(
	ctx context.Context,
	tenantID int64,
) ([]*Project, error) {
	const q = `
SELECT id, tenant_id, department_id, slug, name, status, description
FROM projects WHERE tenant_id = $1 ORDER BY id`
	rows, err := d.pool.Query(ctx, q, tenantID)
	if err != nil {
		return nil, fmt.Errorf("查询项目列表失败: %w", err)
	}
	defer rows.Close()

	result := make([]*Project, 0)
	for rows.Next() {
		var deptID *int64
		p := &Project{}
		if err := rows.Scan(&p.ID, &p.TenantID, &deptID, &p.Slug,
			&p.Name, &p.Status, &p.Description); err != nil {
			return nil, fmt.Errorf("扫描项目记录失败: %w", err)
		}
		p.DepartmentID = valueOrZero(deptID)
		result = append(result, p)
	}
	return result, rows.Err()
}

// CreateApplication 新建应用。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 所属企业 ID
//   - projectID: [int64] 所属项目 ID
//   - slug: [string] 唯一短名
//   - name: [string] 显示名
//   - description: [string] 描述
//
// 返回说明：
//   - [*Application] 新建的应用
//   - [error] 执行失败时的错误
func (d *DB) CreateApplication(
	ctx context.Context,
	tenantID, projectID int64,
	slug, name, description string,
) (*Application, error) {
	const q = `
INSERT INTO applications (tenant_id, project_id, slug, name, description)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, status, created_at`
	a := &Application{
		TenantID:    tenantID,
		ProjectID:   projectID,
		Slug:        slug,
		Name:        name,
		Description: description,
	}
	err := d.pool.QueryRow(ctx, q, tenantID, projectID,
		slug, name, description).Scan(&a.ID, &a.Status, &a.CreatedAt)
	if err != nil {
		return nil, wrapWriteError(err, "创建应用失败")
	}
	return a, nil
}

// ListApplications 列出企业的全部应用。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 企业 ID
//
// 返回说明：
//   - [[]*Application] 应用列表
//   - [error] 执行失败时的错误
func (d *DB) ListApplications(
	ctx context.Context,
	tenantID int64,
) ([]*Application, error) {
	const q = `
SELECT id, tenant_id, project_id, slug, name, status, description, created_at
FROM applications WHERE tenant_id = $1 ORDER BY id`
	rows, err := d.pool.Query(ctx, q, tenantID)
	if err != nil {
		return nil, fmt.Errorf("查询应用列表失败: %w", err)
	}
	defer rows.Close()

	result := make([]*Application, 0)
	for rows.Next() {
		a := &Application{}
		if err := rows.Scan(&a.ID, &a.TenantID, &a.ProjectID, &a.Slug,
			&a.Name, &a.Status, &a.Description, &a.CreatedAt); err != nil {
			return nil, fmt.Errorf("扫描应用记录失败: %w", err)
		}
		result = append(result, a)
	}
	return result, rows.Err()
}

// SubjectChain 返回主体在组织层级中的完整祖先链。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - subjectType: [string] 主体类型：tenant/department/project/application
//   - subjectID: [int64] 主体 ID
//
// 返回说明：
//   - [[]SubjectRef] 从企业到该主体的链路
//   - [error] 主体不存在时的错误
//
// 说明：
//   这是「部门 → 项目 → 应用」四层聚合预算的数据基础：
//   预算生效时需要同时知道该应用的上层部门与项目，
//   以便逐层做 min(parent, child) 继承计算。
func (d *DB) SubjectChain(
	ctx context.Context,
	subjectType string,
	subjectID int64,
) ([]SubjectRef, error) {
	switch subjectType {
	case "tenant":
		t, err := d.GetTenant(ctx, subjectID)
		if err != nil {
			return nil, err
		}
		return []SubjectRef{{Type: "tenant", ID: t.ID, Slug: t.Slug, Name: t.Name}}, nil

	case "department":
		dep, err := d.getDepartment(ctx, subjectID)
		if err != nil {
			return nil, err
		}
		return d.chainFromDepartment(ctx, dep)

	case "project":
		p, err := d.getProject(ctx, subjectID)
		if err != nil {
			return nil, err
		}
		chain := make([]SubjectRef, 0, 4)
		if p.DepartmentID > 0 {
			dep, err := d.getDepartment(ctx, p.DepartmentID)
			if err != nil {
				return nil, err
			}
			depChain, err := d.chainFromDepartment(ctx, dep)
			if err != nil {
				return nil, err
			}
			chain = append(chain, depChain...)
		} else {
			tenant, err := d.GetTenant(ctx, p.TenantID)
			if err != nil {
				return nil, err
			}
			chain = append(chain, SubjectRef{
				Type: "tenant", ID: tenant.ID, Slug: tenant.Slug, Name: tenant.Name})
		}
		chain = append(chain, SubjectRef{
			Type: "project", ID: p.ID, Slug: p.Slug, Name: p.Name})
		return chain, nil

	case "application":
		app, err := d.getApplication(ctx, subjectID)
		if err != nil {
			return nil, err
		}
		p, err := d.getProject(ctx, app.ProjectID)
		if err != nil {
			return nil, err
		}
		chain := make([]SubjectRef, 0, 5)
		if p.DepartmentID > 0 {
			dep, err := d.getDepartment(ctx, p.DepartmentID)
			if err != nil {
				return nil, err
			}
			depChain, err := d.chainFromDepartment(ctx, dep)
			if err != nil {
				return nil, err
			}
			chain = append(chain, depChain...)
		} else {
			tenant, err := d.GetTenant(ctx, p.TenantID)
			if err != nil {
				return nil, err
			}
			chain = append(chain, SubjectRef{
				Type: "tenant", ID: tenant.ID, Slug: tenant.Slug, Name: tenant.Name})
		}
		chain = append(chain,
			SubjectRef{Type: "project", ID: p.ID, Slug: p.Slug, Name: p.Name},
			SubjectRef{Type: "application", ID: app.ID, Slug: app.Slug, Name: app.Name})
		return chain, nil

	default:
		return nil, fmt.Errorf("%w: %s", ErrInvalidSubject, subjectType)
	}
}

// SubjectRef 是组织层级中的一个主体引用。
type SubjectRef struct {
	// Type 是主体类型。
	Type string `json:"type"`
	// ID 是主体 ID。
	ID int64 `json:"id"`
	// Slug 是主体短名。
	Slug string `json:"slug"`
	// Name 是主体显示名。
	Name string `json:"name"`
}

// chainFromDepartment 沿物化路径回溯部门的祖先链。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - dep: [*Department] 起始部门
//
// 返回说明：
//   - [[]SubjectRef] 从企业到该部门的链路
//   - [error] 查询失败时的错误
func (d *DB) chainFromDepartment(
	ctx context.Context,
	dep *Department,
) ([]SubjectRef, error) {
	tenant, err := d.GetTenant(ctx, dep.TenantID)
	if err != nil {
		return nil, err
	}
	chain := []SubjectRef{{
		Type: "tenant", ID: tenant.ID, Slug: tenant.Slug, Name: tenant.Name}}

	// path 形如 /3/11/，拆出各级部门 ID（排除首位与末位空段）。
	segments := strings.Split(strings.Trim(dep.Path, "/"), "/")
	for _, seg := range segments {
		if seg == "" {
			continue
		}
		var id int64
		if _, err := fmt.Sscanf(seg, "%d", &id); err != nil {
			return nil, fmt.Errorf("解析部门路径失败: %s", dep.Path)
		}
		child, err := d.getDepartment(ctx, id)
		if err != nil {
			return nil, err
		}
		chain = append(chain, SubjectRef{
			Type: "department", ID: child.ID, Slug: child.Slug, Name: child.Name})
	}
	return chain, nil
}

// getDepartment 按 ID 读取部门。
func (d *DB) getDepartment(ctx context.Context, id int64) (*Department, error) {
	const q = `
SELECT id, tenant_id, parent_id, slug, name, path, depth, status
FROM departments WHERE id = $1`
	var parentID *int64
	dep := &Department{}
	err := d.pool.QueryRow(ctx, q, id).Scan(&dep.ID, &dep.TenantID, &parentID,
		&dep.Slug, &dep.Name, &dep.Path, &dep.Depth, &dep.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询部门失败: %w", err)
	}
	dep.ParentID = valueOrZero(parentID)
	return dep, nil
}

// getProject 按 ID 读取项目。
func (d *DB) getProject(ctx context.Context, id int64) (*Project, error) {
	const q = `
SELECT id, tenant_id, department_id, slug, name, status, description
FROM projects WHERE id = $1`
	var deptID *int64
	p := &Project{}
	err := d.pool.QueryRow(ctx, q, id).Scan(&p.ID, &p.TenantID, &deptID,
		&p.Slug, &p.Name, &p.Status, &p.Description)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询项目失败: %w", err)
	}
	p.DepartmentID = valueOrZero(deptID)
	return p, nil
}

// getApplication 按 ID 读取应用。
func (d *DB) getApplication(ctx context.Context, id int64) (*Application, error) {
	const q = `
SELECT id, tenant_id, project_id, slug, name, status, description, created_at
FROM applications WHERE id = $1`
	a := &Application{}
	err := d.pool.QueryRow(ctx, q, id).Scan(&a.ID, &a.TenantID, &a.ProjectID,
		&a.Slug, &a.Name, &a.Status, &a.Description, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询应用失败: %w", err)
	}
	return a, nil
}

// DeleteDepartment 删除部门。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 所属企业 ID
//   - id: [int64] 部门 ID
//
// 返回说明：
//   - [error] 删除失败时的错误
//
// 异常情况：
//   - 部门下仍有子部门：返回 ErrOrgHasChildren
//   - 部门下仍有项目：返回 ErrOrgHasChildren
//   - 部门不存在：返回 ErrNotFound
//
// 说明：
//
//	数据库外键是 ON DELETE RESTRICT，硬删会被数据库拒绝。
//	这里先显式检查并返回业务错误，让前端能给出可读提示
//	（"请先删除下级部门"），而不是暴露一句外键约束报错。
func (d *DB) DeleteDepartment(ctx context.Context, tenantID, id int64) error {
	return d.deleteOrgNode(ctx, "department", tenantID, id)
}

// DeleteProject 删除项目。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 所属企业 ID
//   - id: [int64] 项目 ID
//
// 返回说明：
//   - [error] 删除失败时的错误
//
// 异常情况：
//   - 项目下仍有应用：返回 ErrOrgHasChildren
//   - 项目不存在：返回 ErrNotFound
func (d *DB) DeleteProject(ctx context.Context, tenantID, id int64) error {
	return d.deleteOrgNode(ctx, "project", tenantID, id)
}

// DeleteApplication 删除应用。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 所属企业 ID
//   - id: [int64] 应用 ID
//
// 返回说明：
//   - [error] 删除失败时的错误
//
// 异常情况：
//   - 应用下仍有凭证：返回 ErrOrgHasChildren
//   - 应用不存在：返回 ErrNotFound
//
// 说明：
//
//	凭证外键是 ON DELETE CASCADE，但这里仍然显式拦截：
//	凭证代表真实接入方的密钥，级联删掉会让对方突然失效，
//	应该由使用者明确知道并先自行吊销。
func (d *DB) DeleteApplication(ctx context.Context, tenantID, id int64) error {
	return d.deleteOrgNode(ctx, "application", tenantID, id)
}

// deleteOrgNode 删除组织层级节点并检查子节点。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - kind: [string] 节点类型：department/project/application
//   - tenantID: [int64] 所属企业 ID
//   - id: [int64] 节点 ID
//
// 返回说明：
//   - [error] 删除失败时的错误
func (d *DB) deleteOrgNode(
	ctx context.Context,
	kind string,
	tenantID, id int64,
) error {
	// kind 是主体类型（单数：department/project/application），
	// table 是对应的真实表名（复数）。两者不能混用——
	// 直接把 kind 拼进 SQL 会得到 "relation department does not exist"。
	table := ""
	switch kind {
	case "department":
		table = "departments"
	case "project":
		table = "projects"
	case "application":
		table = "applications"
	default:
		return fmt.Errorf("%w: %s", ErrInvalidSubject, kind)
	}

	// 先确认节点存在且属于该企业。
	var exists bool
	const existsQ = `
SELECT EXISTS (
  SELECT 1 FROM %s WHERE id = $1 AND tenant_id = $2
)`
	if err := d.pool.QueryRow(ctx,
		fmt.Sprintf(existsQ, table), id, tenantID).Scan(&exists); err != nil {
		return fmt.Errorf("检查节点存在性失败: %w", err)
	}
	if !exists {
		return ErrNotFound
	}

	// 检查子节点：部门看子部门与项目，项目看应用，应用看凭证。
	childQ := ""
	switch kind {
	case "department":
		childQ = `
SELECT
  (SELECT COUNT(*) FROM departments WHERE parent_id = $1) +
  (SELECT COUNT(*) FROM projects WHERE department_id = $1)`
	case "project":
		childQ = `SELECT COUNT(*) FROM applications WHERE project_id = $1`
	case "application":
		childQ = `SELECT COUNT(*) FROM api_credentials WHERE application_id = $1`
	}

	var childCount int64
	if err := d.pool.QueryRow(ctx, childQ, id).Scan(&childCount); err != nil {
		return fmt.Errorf("检查子节点失败: %w", err)
	}
	if childCount > 0 {
		return fmt.Errorf("%w: 仍有 %d 个下级节点", ErrOrgHasChildren, childCount)
	}

	// 无子节点，执行删除。
	delQ := fmt.Sprintf(`DELETE FROM %s WHERE id = $1 AND tenant_id = $2`, table)
	if _, err := d.pool.Exec(ctx, delQ, id, tenantID); err != nil {
		return wrapWriteError(err, "删除"+kind+"失败")
	}
	return nil
}

// nullInt64 把 0 转成 NULL，非 0 原样返回。
//
// 参数说明：
//   - v: [int64] 原始值
//
// 返回说明：
//   - [any] nil 或 int64
func nullInt64(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

// valueOrZero 把 NULL 转成 0。
//
// 参数说明：
//   - v: [*int64] 可空值
//
// 返回说明：
//   - [int64] 非空时的值，空则为 0
func valueOrZero(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

// wrapWriteError 把数据库错误转成统一的业务错误。
//
// 参数说明：
//   - err: [error] 原始错误
//   - msg: [string] 上下文描述
//
// 返回说明：
//   - [error] 转换后的错误
//
// 说明：
//   唯一约束冲突（23505）统一映射为 ErrConflict，
//   上层据此返回 409 而不是 500——重复 slug 是调用方的问题。
func wrapWriteError(err error, msg string) error {
	if err == nil {
		return nil
	}
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if isForeignKeyViolation(err) {
		// 外键冲突是「还有别的东西在引用它」，属于可解释的业务约束。
		return fmt.Errorf("%w: %s", ErrHasReference, describeError(err))
	}
	return fmt.Errorf("%s: %w", msg, err)
}
