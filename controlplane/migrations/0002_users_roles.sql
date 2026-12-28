-- 0002_users_roles.sql —— 用户、角色、权限与成员关系
--
-- 目的：为 PRD「登录认证 + RBAC + 租户边界」建立数据模型。
--
-- 设计要点：
--   1. users 全局唯一（跨租户），memberships 决定用户在哪些租户下拥有什么角色。
--   2. 密码只存哈希（argon2id），永不存明文。
--   3. 权限用 `资源:动作` 形式编码（如 org:department:write），
--      角色通过 role_permissions 绑定权限集合。
--   4. 所有外键级联策略：删租户则连带清理其下成员关系；
--      但删用户不自动删凭证，凭证归应用而非用户。

-- ============================================================
-- users：控制面登录用户
-- ============================================================
CREATE TABLE IF NOT EXISTS users (
    id            BIGSERIAL PRIMARY KEY,
    username      TEXT        NOT NULL UNIQUE,
    email         TEXT        NOT NULL DEFAULT '',
    -- password_hash 是 argon2id 哈希，格式 $argon2id$v=19$m=...,t=...,p=...
    password_hash TEXT        NOT NULL,
    display_name  TEXT        NOT NULL DEFAULT '',
    -- status: active 可登录 / disabled 禁用 / locked 锁定
    status        TEXT        NOT NULL DEFAULT 'active'
                              CHECK (status IN ('active', 'disabled', 'locked')),
    -- last_login_at 为空表示从未登录
    last_login_at TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE users IS '控制面登录用户';

-- ============================================================
-- roles：角色
-- ============================================================
CREATE TABLE IF NOT EXISTS roles (
    id          BIGSERIAL PRIMARY KEY,
    -- slug 是内置角色的固定标识（如 platform_admin），不可改
    slug        TEXT        NOT NULL UNIQUE,
    name        TEXT        NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    -- is_builtin 为 true 的角色不可删除，只能停用
    is_builtin  BOOLEAN     NOT NULL DEFAULT FALSE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE roles IS 'RBAC 角色';

-- ============================================================
-- permissions：权限点
-- ============================================================
CREATE TABLE IF NOT EXISTS permissions (
    id          BIGSERIAL PRIMARY KEY,
    -- code 形如 org:department:write
    code        TEXT        NOT NULL UNIQUE,
    name        TEXT        NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE permissions IS 'RBAC 权限点，code 形如 资源:动作';

-- ============================================================
-- role_permissions：角色-权限关联
-- ============================================================
CREATE TABLE IF NOT EXISTS role_permissions (
    role_id       BIGINT NOT NULL REFERENCES roles (id) ON DELETE CASCADE,
    permission_id BIGINT NOT NULL REFERENCES permissions (id) ON DELETE CASCADE,
    PRIMARY KEY (role_id, permission_id)
);

COMMENT ON TABLE role_permissions IS '角色绑定的权限集合';

-- ============================================================
-- memberships：用户在租户下的成员关系
-- ============================================================
CREATE TABLE IF NOT EXISTS memberships (
    id         BIGSERIAL PRIMARY KEY,
    user_id    BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    tenant_id  BIGINT      NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    role_id    BIGINT      NOT NULL REFERENCES roles (id) ON DELETE RESTRICT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 同一用户在同租户下同一角色只记一条
    CONSTRAINT memberships_uniq UNIQUE (user_id, tenant_id, role_id)
);

COMMENT ON TABLE memberships IS '用户-租户-角色成员关系，租户边界的判定依据';

CREATE INDEX IF NOT EXISTS idx_memberships_user
    ON memberships (user_id);
CREATE INDEX IF NOT EXISTS idx_memberships_tenant
    ON memberships (tenant_id);

-- ============================================================
-- audit_logs：审计日志（PRD M10 审计中心的基础表）
-- ============================================================
CREATE TABLE IF NOT EXISTS audit_logs (
    id            BIGSERIAL PRIMARY KEY,
    tenant_id     BIGINT,
    -- actor 是操作者用户 ID，系统操作记 NULL
    actor         BIGINT,
    actor_name    TEXT        NOT NULL DEFAULT '',
    action        TEXT        NOT NULL,
    resource_type TEXT        NOT NULL,
    resource_id   TEXT        NOT NULL DEFAULT '',
    -- detail 存 JSONB，结构随 action 变化
    detail        JSONB       NOT NULL DEFAULT '{}'::jsonb,
    request_id    TEXT        NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE audit_logs IS '操作审计流水';

CREATE INDEX IF NOT EXISTS idx_audit_logs_tenant_time
    ON audit_logs (tenant_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_logs_action
    ON audit_logs (action, created_at DESC);

-- ============================================================
-- updated_at 触发器补齐
-- ============================================================
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['users', 'roles']
    LOOP
        EXECUTE format(
            'DROP TRIGGER IF EXISTS trg_%s_updated_at ON %I', t, t);
        EXECUTE format(
            'CREATE TRIGGER trg_%s_updated_at BEFORE UPDATE ON %I '
            'FOR EACH ROW EXECUTE FUNCTION eatc_set_updated_at()', t, t);
    END LOOP;
END;
$$;
