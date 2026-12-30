package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrInvalidCredentials 表示登录凭据无效。
var ErrInvalidCredentials = errors.New("用户名或密码错误")

// ErrUserDisabled 表示用户被禁用或锁定，不可登录。
var ErrUserDisabled = errors.New("用户已被禁用或锁定")

// ErrNoMembership 表示用户在指定租户下没有任何角色。
//
// 说明：
//
//	这是租户边界的判定依据：用户可能存在，
//	但在目标租户下没有成员关系，就不能访问该租户的数据。
var ErrNoMembership = errors.New("用户在该租户下没有成员关系")

// User 是控制面用户的数据模型。
type User struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// Username 是登录名，全局唯一。
	Username string `json:"username"`
	// Email 是邮箱。
	Email string `json:"email"`
	// DisplayName 是显示名。
	DisplayName string `json:"display_name"`
	// Status 是状态：active/disabled/locked。
	Status string `json:"status"`
	// LastLoginAt 是最后登录时间，为空表示从未登录。
	LastLoginAt *time.Time `json:"last_login_at"`
	// CreatedAt 是创建时间。
	CreatedAt time.Time `json:"created_at"`
	// TokenVersion 是令牌版本号。
	//
	// 说明：
	//
	//	递增本值即可吊销该用户的所有既有令牌。
	//	签发令牌时把当时的版本号写进 JWT 载荷，
	//	校验时比对——不一致即视为已吊销。
	//
	//	注意：本字段不对外暴露（json:"-")，
	//	它是内部实现细节，不是用户资料。
	TokenVersion int64 `json:"-"`
}

// UserTokenState 是令牌校验所需的最小用户状态集合。
//
// 说明：
//
//	令牌校验只需要两样东西：用户是否仍可登录、令牌版本号是否匹配。
//	单独用这个结构返回，避免把用户全量字段拉进内存。
type UserTokenState struct {
	// Status 是用户状态：active/disabled/locked。
	Status string
	// TokenVersion 是当前令牌版本号。
	TokenVersion int64
}

// Role 是 RBAC 角色的数据模型。
type Role struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// Slug 是角色标识，内置角色固定不可改。
	Slug string `json:"slug"`
	// Name 是显示名。
	Name string `json:"name"`
	// Description 是描述。
	Description string `json:"description"`
	// IsBuiltin 表示是否内置角色（不可删除）。
	IsBuiltin bool `json:"is_builtin"`
}

// Permission 是权限点的数据模型。
type Permission struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// Code 是权限码，形如 org:department:write。
	Code string `json:"code"`
	// Name 是显示名。
	Name string `json:"name"`
	// Description 是描述。
	Description string `json:"description"`
}

// Membership 是用户在租户下的成员关系。
type Membership struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// UserID 是用户 ID。
	UserID int64 `json:"user_id"`
	// TenantID 是租户 ID。
	TenantID int64 `json:"tenant_id"`
	// RoleID 是角色 ID。
	RoleID int64 `json:"role_id"`
	// RoleSlug 是角色标识（冗余字段，方便直接展示）。
	RoleSlug string `json:"role_slug"`
	// Username 是用户名（冗余字段，方便直接展示）。
	Username string `json:"username"`
	// CreatedAt 是加入时间。
	CreatedAt time.Time `json:"created_at"`
}

// CreateUser 新建用户。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - username: [string] 登录名，全局唯一
//   - passwordHash: [string] argon2id 哈希（明文绝不入库）
//   - email: [string] 邮箱
//   - displayName: [string] 显示名
//
// 返回说明：
//   - [*User] 新建的用户
//   - [error] 执行失败时的错误（用户名冲突返回 ErrConflict）
func (d *DB) CreateUser(
	ctx context.Context,
	username, passwordHash, email, displayName string,
) (*User, error) {
	const q = `
INSERT INTO users (username, password_hash, email, display_name)
VALUES ($1, $2, $3, $4)
RETURNING id, username, email, display_name, status, last_login_at, created_at`
	u := &User{}
	err := d.pool.QueryRow(ctx, q, username, passwordHash,
		email, displayName).Scan(&u.ID, &u.Username, &u.Email,
		&u.DisplayName, &u.Status, &u.LastLoginAt, &u.CreatedAt)
	if err != nil {
		return nil, wrapWriteError(err, "创建用户失败")
	}
	return u, nil
}

// GetUserByUsername 按用户名查用户（含密码哈希）。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - username: [string] 登录名
//
// 返回说明：
//   - [*User] 用户
//   - [string] argon2id 密码哈希
//   - [error] 执行失败时的错误（不存在返回 ErrNotFound）
func (d *DB) GetUserByUsername(
	ctx context.Context,
	username string,
) (*User, string, error) {
	const q = `
SELECT id, username, email, display_name, status,
       last_login_at, created_at, password_hash, token_version
FROM users
WHERE username = $1`
	u := &User{}
	var hash string
	err := d.pool.QueryRow(ctx, q, username).Scan(&u.ID, &u.Username,
		&u.Email, &u.DisplayName, &u.Status, &u.LastLoginAt,
		&u.CreatedAt, &hash, &u.TokenVersion)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrNotFound
		}
		return nil, "", fmt.Errorf("查询用户失败: %w", err)
	}
	return u, hash, nil
}

// GetUserByID 按主键查用户。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 用户 ID
//
// 返回说明：
//   - [*User] 用户
//   - [error] 执行失败时的错误（不存在返回 ErrNotFound）
func (d *DB) GetUserByID(
	ctx context.Context,
	id int64,
) (*User, error) {
	const q = `
SELECT id, username, email, display_name, status,
       last_login_at, created_at, token_version
FROM users
WHERE id = $1`
	u := &User{}
	err := d.pool.QueryRow(ctx, q, id).Scan(&u.ID, &u.Username,
		&u.Email, &u.DisplayName, &u.Status, &u.LastLoginAt,
		&u.CreatedAt, &u.TokenVersion)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("查询用户失败: %w", err)
	}
	return u, nil
}

// TouchUserLogin 更新用户最后登录时间。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - id: [int64] 用户 ID
//
// 返回说明：
//   - [error] 执行失败时的错误
func (d *DB) TouchUserLogin(ctx context.Context, id int64) error {
	const q = `UPDATE users SET last_login_at = now() WHERE id = $1`
	if _, err := d.pool.Exec(ctx, q, id); err != nil {
		return fmt.Errorf("更新登录时间失败: %w", err)
	}
	return nil
}

// SetUserStatus 更新用户状态（启用/禁用/锁定）。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - userID: [int64] 用户 ID
//   - status: [string] 目标状态：active/disabled/locked
//
// 返回说明：
//   - [error] 执行失败时的错误（用户不存在返回 ErrNotFound）
//
// 异常情况：
//   - status 非法：返回错误，不写库。
//
// 说明：
//
//	IMPORTANT: 禁用/锁定时**同时递增令牌版本号**，
//	即用户的既有令牌立即失效。
//
//	WHY 这是必须的：
//	「禁用」这个动作的全部意义在于「让这个人立刻进不来」。
//	若只改 status 而不动令牌，
//	被禁用的人只要不重新登录，手里的令牌就能一直用到过期——
//	禁用就成了摆设。
//
//	启用（active）时**不**递增版本号：
//	重新启用不应强制用户重新登录，
//	否则管理员误操作一次就会打断所有在用会话。
func (d *DB) SetUserStatus(
	ctx context.Context,
	userID int64,
	status string,
) error {
	switch status {
	case "active", "disabled", "locked":
	default:
		return fmt.Errorf("非法用户状态: %s", status)
	}

	// 仅在「变为不可登录」时递增版本号。
	const q = `
UPDATE users
SET status = $2,
    token_version = token_version + CASE WHEN $2 = 'active' THEN 0 ELSE 1 END,
    updated_at = now()
WHERE id = $1`
	tag, err := d.pool.Exec(ctx, q, userID, status)
	if err != nil {
		return fmt.Errorf("更新用户状态失败: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateUserPassword 重置用户密码。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - userID: [int64] 用户 ID
//   - passwordHash: [string] 新的 argon2id 哈希
//
// 返回说明：
//   - [error] 执行失败时的错误（用户不存在返回 ErrNotFound）
//
// 说明：
//
//	IMPORTANT: 本操作会**同时递增令牌版本号**，
//	即重置密码后该用户的所有既有令牌立即失效。
//
//	WHY 放在这一层而不是调用方：
//	「改密」与「吊销会话」是同一件事的两面——
//	改密的典型动机就是「怀疑凭据泄露」，
//	若旧令牌仍然有效，攻击者可以继续用窃取的令牌访问，
//	改密就失去了意义。
//	放在存储层能保证**任何**改密路径都自动覆盖，
//	不会漏掉某个调用点。
func (d *DB) UpdateUserPassword(
	ctx context.Context,
	userID int64,
	passwordHash string,
) error {
	const q = `
UPDATE users
SET password_hash = $2, token_version = token_version + 1, updated_at = now()
WHERE id = $1`
	tag, err := d.pool.Exec(ctx, q, userID, passwordHash)
	if err != nil {
		return fmt.Errorf("重置密码失败: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// GetUserTokenState 查询令牌校验所需的最小用户状态。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - userID: [int64] 用户 ID
//
// 返回说明：
//   - [UserTokenState] 用户状态与令牌版本号
//   - [error] 执行失败时的错误（用户不存在返回 ErrNotFound）
//
// 说明：
//
//	这是令牌校验路径上的**唯一**一次数据库查询。
//	它同时解决两件事：
//	  - 用户是否仍可登录（status）；
//	  - 令牌是否已被吊销（版本号比对）。
//
//	只取两个字段而非整行用户数据：
//	校验是每个管理端请求都会走的热路径，
//	拉越少的数据往返越快。
func (d *DB) GetUserTokenState(
	ctx context.Context,
	userID int64,
) (*UserTokenState, error) {
	const q = `
SELECT status, token_version
FROM users
WHERE id = $1`
	st := &UserTokenState{}
	err := d.pool.QueryRow(ctx, q, userID).Scan(&st.Status, &st.TokenVersion)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("查询用户令牌状态失败: %w", err)
	}
	return st, nil
}

// BumpUserTokenVersion 递增用户令牌版本号，吊销其所有既有令牌。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - userID: [int64] 用户 ID
//
// 返回说明：
//   - [int64] 递增后的新版本号
//   - [error] 执行失败时的错误（用户不存在返回 ErrNotFound）
//
// 使用示例：
//
//	>>> newVer, err := db.BumpUserTokenVersion(ctx, 42)
//	>>> fmt.Println(newVer) // 2
//
// 说明：
//
//	递增后，该用户此前签发的所有令牌（访问令牌与刷新令牌）
//	在下次校验时都会因版本号不匹配而被拒绝。
//
//	典型用途：
//	  - 用户登出；
//	  - 管理员重置密码（怀疑凭据泄露）；
//	  - 管理员禁用用户；
//	  - 权限调整后强制用户重新登录以刷新权限快照。
//
//	IMPORTANT: 本操作**不需要**等待令牌自然过期，
//	递增即刻生效——这是与「缩短令牌 TTL」的根本区别。
func (d *DB) BumpUserTokenVersion(
	ctx context.Context,
	userID int64,
) (int64, error) {
	const q = `
UPDATE users
SET token_version = token_version + 1, updated_at = now()
WHERE id = $1
RETURNING token_version`
	var version int64
	err := d.pool.QueryRow(ctx, q, userID).Scan(&version)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, fmt.Errorf("递增令牌版本号失败: %w", err)
	}
	return version, nil
}

// ListRoles 列出全部角色。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [[]Role] 角色列表
//   - [error] 执行失败时的错误
func (d *DB) ListRoles(ctx context.Context) ([]Role, error) {
	const q = `
SELECT id, slug, name, description, is_builtin
FROM roles
ORDER BY id`
	rows, err := d.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("查询角色列表失败: %w", err)
	}
	defer rows.Close()

	out := make([]Role, 0, 8)
	for rows.Next() {
		var r Role
		if err := rows.Scan(&r.ID, &r.Slug, &r.Name,
			&r.Description, &r.IsBuiltin); err != nil {
			return nil, fmt.Errorf("扫描角色记录失败: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历角色记录失败: %w", err)
	}
	return out, nil
}

// GetRoleBySlug 按标识查角色。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - slug: [string] 角色标识
//
// 返回说明：
//   - [*Role] 角色
//   - [error] 执行失败时的错误（不存在返回 ErrNotFound）
func (d *DB) GetRoleBySlug(
	ctx context.Context,
	slug string,
) (*Role, error) {
	const q = `
SELECT id, slug, name, description, is_builtin
FROM roles
WHERE slug = $1`
	r := &Role{}
	err := d.pool.QueryRow(ctx, q, slug).Scan(&r.ID, &r.Slug, &r.Name,
		&r.Description, &r.IsBuiltin)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("查询角色失败: %w", err)
	}
	return r, nil
}

// ListPermissions 列出全部权限点。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [[]Permission] 权限点列表
//   - [error] 执行失败时的错误
func (d *DB) ListPermissions(ctx context.Context) ([]Permission, error) {
	const q = `
SELECT id, code, name, description
FROM permissions
ORDER BY code`
	rows, err := d.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("查询权限点失败: %w", err)
	}
	defer rows.Close()

	out := make([]Permission, 0, 32)
	for rows.Next() {
		var p Permission
		if err := rows.Scan(&p.ID, &p.Code, &p.Name,
			&p.Description); err != nil {
			return nil, fmt.Errorf("扫描权限点记录失败: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历权限点记录失败: %w", err)
	}
	return out, nil
}

// ListUserPermissions 查询用户在指定租户下的权限码集合。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - userID: [int64] 用户 ID
//   - tenantID: [int64] 租户 ID，0 表示只查平台级成员关系
//
// 返回说明：
//   - [[]string] 权限码列表
//   - [error] 执行失败时的错误
//
// 说明：
//
//	权限来自 memberships → role_permissions → permissions 三级关联，
//	同一用户在多个角色下的权限取并集（去重由 SQL 的 DISTINCT 保证）。
//
//	作用域规则：
//	  - tenantID > 0：该租户的角色 ∪ 平台级角色（平台级角色是跨租户身份，处处生效）
//	  - tenantID = 0：只取平台级角色（用于判断用户是不是平台管理员）
func (d *DB) ListUserPermissions(
	ctx context.Context,
	userID, tenantID int64,
) ([]string, error) {
	const q = `
SELECT DISTINCT p.code
FROM memberships m
JOIN role_permissions rp ON rp.role_id = m.role_id
JOIN permissions p ON p.id = rp.permission_id
WHERE m.user_id = $1
  AND (
        ($2 = 0 AND m.tenant_id IS NULL)
     OR ($2 > 0 AND (m.tenant_id = $2 OR m.tenant_id IS NULL))
      )
ORDER BY p.code`
	rows, err := d.pool.Query(ctx, q, userID, tenantID)
	if err != nil {
		return nil, fmt.Errorf("查询用户权限失败: %w", err)
	}
	defer rows.Close()

	out := make([]string, 0, 32)
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, fmt.Errorf("扫描权限码失败: %w", err)
		}
		out = append(out, code)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历权限码失败: %w", err)
	}
	return out, nil
}

// ListUserMemberships 查询用户的成员关系。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - userID: [int64] 用户 ID
//   - tenantID: [int64] 租户 ID，0 表示不限租户（含平台级）
//
// 返回说明：
//   - [[]Membership] 成员关系列表
//   - [error] 执行失败时的错误
func (d *DB) ListUserMemberships(
	ctx context.Context,
	userID, tenantID int64,
) ([]Membership, error) {
	const q = `
SELECT m.id, m.user_id, COALESCE(m.tenant_id, 0), m.role_id, r.slug,
       u.username, m.created_at
FROM memberships m
JOIN roles r ON r.id = m.role_id
JOIN users u ON u.id = m.user_id
WHERE m.user_id = $1
  AND ($2 = 0 OR m.tenant_id = $2)
ORDER BY m.tenant_id NULLS FIRST, m.id`
	rows, err := d.pool.Query(ctx, q, userID, tenantID)
	if err != nil {
		return nil, fmt.Errorf("查询成员关系失败: %w", err)
	}
	defer rows.Close()

	out := make([]Membership, 0, 8)
	for rows.Next() {
		var m Membership
		if err := rows.Scan(&m.ID, &m.UserID, &m.TenantID, &m.RoleID,
			&m.RoleSlug, &m.Username, &m.CreatedAt); err != nil {
			return nil, fmt.Errorf("扫描成员关系失败: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历成员关系失败: %w", err)
	}
	return out, nil
}

// ListTenantMembers 查询租户下的全部成员。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - tenantID: [int64] 租户 ID
//
// 返回说明：
//   - [[]Membership] 成员关系列表
//   - [error] 执行失败时的错误
func (d *DB) ListTenantMembers(
	ctx context.Context,
	tenantID int64,
) ([]Membership, error) {
	const q = `
SELECT m.id, m.user_id, COALESCE(m.tenant_id, 0), m.role_id, r.slug,
       u.username, m.created_at
FROM memberships m
JOIN roles r ON r.id = m.role_id
JOIN users u ON u.id = m.user_id
WHERE m.tenant_id = NULLIF($1, 0)
ORDER BY u.username, r.slug`
	rows, err := d.pool.Query(ctx, q, tenantID)
	if err != nil {
		return nil, fmt.Errorf("查询租户成员失败: %w", err)
	}
	defer rows.Close()

	out := make([]Membership, 0, 16)
	for rows.Next() {
		var m Membership
		if err := rows.Scan(&m.ID, &m.UserID, &m.TenantID, &m.RoleID,
			&m.RoleSlug, &m.Username, &m.CreatedAt); err != nil {
			return nil, fmt.Errorf("扫描租户成员失败: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历租户成员失败: %w", err)
	}
	return out, nil
}

// AddMembership 添加成员关系。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - userID: [int64] 用户 ID
//   - tenantID: [int64] 租户 ID，0 表示平台级作用域（跨租户身份）
//   - roleID: [int64] 角色 ID
//
// 返回说明：
//   - [*Membership] 新建的成员关系
//   - [error] 执行失败时的错误（重复添加返回 ErrConflict）
//
// 说明：
//
//	tenantID=0 时写入 NULL 而不是 0，
//	NULL 表示「平台级作用域」，与「租户 0」语义不同。
//
//	注意：PostgreSQL 的 UNIQUE 约束把 NULL 视为互不相等，
//	所以平台级关系（tenant_id IS NULL）不受 (user_id,tenant_id,role_id)
//	唯一约束保护，必须显式查重，否则重复调用会插入多条。
func (d *DB) AddMembership(
	ctx context.Context,
	userID, tenantID, roleID int64,
) (*Membership, error) {
	// 先查重：平台级关系无法依赖唯一约束兜底。
	exists, err := d.membershipExists(ctx, userID, tenantID, roleID)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, ErrConflict
	}

	const q = `
INSERT INTO memberships (user_id, tenant_id, role_id)
VALUES ($1, NULLIF($2, 0), $3)
RETURNING id, user_id, COALESCE(tenant_id, 0), role_id,
          (SELECT slug FROM roles WHERE id = $3),
          (SELECT username FROM users WHERE id = $1),
          created_at`
	m := &Membership{}
	err = d.pool.QueryRow(ctx, q, userID, tenantID, roleID).Scan(
		&m.ID, &m.UserID, &m.TenantID, &m.RoleID, &m.RoleSlug,
		&m.Username, &m.CreatedAt)
	if err != nil {
		return nil, wrapWriteError(err, "添加成员关系失败")
	}
	return m, nil
}

// membershipExists 判断成员关系是否已存在。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - userID: [int64] 用户 ID
//   - tenantID: [int64] 租户 ID，0 表示平台级作用域
//   - roleID: [int64] 角色 ID
//
// 返回说明：
//   - [bool] 是否已存在
//   - [error] 查询失败时的错误
func (d *DB) membershipExists(
	ctx context.Context,
	userID, tenantID, roleID int64,
) (bool, error) {
	const q = `
SELECT EXISTS (
    SELECT 1 FROM memberships
    WHERE user_id = $1
      AND tenant_id IS NOT DISTINCT FROM NULLIF($2, 0)
      AND role_id = $3
)`
	var exists bool
	if err := d.pool.QueryRow(ctx, q, userID, tenantID, roleID).
		Scan(&exists); err != nil {
		return false, fmt.Errorf("查询成员关系是否存在失败: %w", err)
	}
	return exists, nil
}

// RemoveMembership 移除成员关系。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - userID: [int64] 用户 ID
//   - tenantID: [int64] 租户 ID，0 表示平台级作用域
//   - roleID: [int64] 角色 ID
//
// 返回说明：
//   - [error] 执行失败时的错误（不存在返回 ErrNotFound）
func (d *DB) RemoveMembership(
	ctx context.Context,
	userID, tenantID, roleID int64,
) error {
	const q = `
DELETE FROM memberships
WHERE user_id = $1
  AND tenant_id IS NOT DISTINCT FROM NULLIF($2, 0)
  AND role_id = $3`
	tag, err := d.pool.Exec(ctx, q, userID, tenantID, roleID)
	if err != nil {
		return fmt.Errorf("移除成员关系失败: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// CountUsers 统计用户总数。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//
// 返回说明：
//   - [int64] 用户数量
//   - [error] 执行失败时的错误
func (d *DB) CountUsers(ctx context.Context) (int64, error) {
	const q = `SELECT count(*) FROM users`
	var n int64
	if err := d.pool.QueryRow(ctx, q).Scan(&n); err != nil {
		return 0, fmt.Errorf("统计用户数失败: %w", err)
	}
	return n, nil
}

// SSOIdentity 是外部身份绑定（P2-4 OIDC SSO）的数据模型。
type SSOIdentity struct {
	// ID 是主键。
	ID int64 `json:"id"`
	// Issuer 是 IdP 签发者标识。
	Issuer string `json:"issuer"`
	// Subject 是 IdP 侧用户唯一标识。
	Subject string `json:"subject"`
	// UserID 是绑定的本地用户 ID。
	UserID int64 `json:"user_id"`
	// Email 是首次绑定时的邮箱快照。
	Email string `json:"email"`
	// DisplayName 是首次绑定时的显示名快照。
	DisplayName string `json:"display_name"`
}

// GetSSOIdentity 按 (issuer, subject) 查身份绑定。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - issuer: [string] IdP 签发者
//   - subject: [string] IdP 侧用户标识
//
// 返回说明：
//   - [*SSOIdentity] 绑定记录
//   - [error] 不存在返回 ErrNotFound
func (d *DB) GetSSOIdentity(
	ctx context.Context,
	issuer, subject string,
) (*SSOIdentity, error) {
	const q = `
SELECT id, issuer, subject, user_id, email, display_name
FROM sso_identities
WHERE issuer = $1 AND subject = $2`
	id := &SSOIdentity{}
	err := d.pool.QueryRow(ctx, q, issuer, subject).Scan(
		&id.ID, &id.Issuer, &id.Subject, &id.UserID, &id.Email, &id.DisplayName)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("查询 SSO 身份绑定失败: %w", err)
	}
	return id, nil
}

// CreateSSOIdentity 建立身份绑定。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - identity: [*SSOIdentity] 绑定信息（ID 字段忽略）
//
// 返回说明：
//   - [error] 执行失败时的错误（重复绑定返回 ErrConflict）
func (d *DB) CreateSSOIdentity(
	ctx context.Context,
	identity *SSOIdentity,
) error {
	const q = `
INSERT INTO sso_identities (issuer, subject, user_id, email, display_name)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (issuer, subject) DO NOTHING`
	tag, err := d.pool.Exec(ctx, q,
		identity.Issuer, identity.Subject, identity.UserID,
		identity.Email, identity.DisplayName)
	if err != nil {
		return fmt.Errorf("创建 SSO 身份绑定失败: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return nil
}

// CreateSSOUser JIT 建号：创建无密码用户并挂默认角色（单事务）。
//
// 参数说明：
//   - ctx: [context.Context] 上下文
//   - username: [string] 登录名（全局唯一，建议带前缀避免与本地账号冲突）
//   - email: [string] 邮箱
//   - displayName: [string] 显示名
//   - roleSlug: [string] 默认角色标识
//   - tenantID: [int64] 默认租户 ID，0 表示不挂租户（仅平台级角色）
//
// 返回说明：
//   - [*User] 新建用户
//   - [error] 执行失败时的错误
//
// 说明：
//
//	SSO 用户没有本地密码（password_hash 存不可登录的占位串），
//	登录只能走 IdP。占位串是随机 64 字符，argon2id 无法被预计算反推。
func (d *DB) CreateSSOUser(
	ctx context.Context,
	username, email, displayName, roleSlug string,
	tenantID int64,
) (*User, error) {
	// 占位密码哈希：SSO 用户永远不能走本地密码登录。
	// （真实校验永远失败——这串哈希对应的明文不存在。）
	const noLoginHash = "$argon2id$v=19$m=65536,t=3,p=2$" +
		"c3NvLW9ubHktbm8tbG9jYWwtbG9naW4$" +
		"YWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFh"

	tx, err := d.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("开启 JIT 建号事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	const uq = `
INSERT INTO users (username, password_hash, email, display_name)
VALUES ($1, $2, $3, $4)
RETURNING id, username, email, display_name, status, last_login_at, created_at`
	u := &User{}
	if err := tx.QueryRow(ctx, uq, username, noLoginHash, email, displayName).
		Scan(&u.ID, &u.Username, &u.Email, &u.DisplayName,
			&u.Status, &u.LastLoginAt, &u.CreatedAt); err != nil {
		return nil, fmt.Errorf("JIT 建号失败: %w", err)
	}

	// 挂角色：先查角色 ID。
	var roleID int64
	if err := tx.QueryRow(ctx,
		`SELECT id FROM roles WHERE slug = $1`, roleSlug).Scan(&roleID); err != nil {
		return nil, fmt.Errorf("查询默认角色 %s 失败: %w", roleSlug, err)
	}
	// 租户 ID 为 0 时写 NULL（平台级作用域）。
	const mq = `
INSERT INTO memberships (user_id, tenant_id, role_id)
VALUES ($1, NULLIF($2, 0), $3)
ON CONFLICT DO NOTHING`
	if _, err := tx.Exec(ctx, mq, u.ID, tenantID, roleID); err != nil {
		return nil, fmt.Errorf("挂默认成员关系失败: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("提交 JIT 建号事务失败: %w", err)
	}
	return u, nil
}
