-- 0001_org_core.sql —— 企业组织层级核心表
--
-- 目的：为 PRD「企业 → 部门 → 项目 → 应用」四层组织结构建立持久化模型。
--
-- 设计要点：
--   1. 全表使用 BIGSERIAL 主键，便于跨表关联与后续分库。
--   2. 所有子表都带 tenant_id 冗余列，作为租户隔离的第一道闸门；
--      复合索引 (tenant_id, parent_id) 支撑按租户查子树。
--   3. 组织层级用「物化路径」(path) 表达，形如 /1/4/9/，
--      前缀匹配即可取到整棵子树，避免递归查询。
--   4. 状态字段统一用 CHECK 约束枚举，避免脏值。
--   5. updated_at 由触发器自动维护，业务侧不应手工写。

-- ============================================================
-- tenants：企业（租户），组织层级的根
-- ============================================================
CREATE TABLE IF NOT EXISTS tenants (
    id          BIGSERIAL PRIMARY KEY,
    -- slug 是对外可见的唯一短名，用于路由与日志标识
    slug        TEXT        NOT NULL UNIQUE,
    name        TEXT        NOT NULL,
    -- status: active 正常 / suspended 停用（拒绝新调用）/ archived 归档
    status      TEXT        NOT NULL DEFAULT 'active'
                            CHECK (status IN ('active', 'suspended', 'archived')),
    description TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE tenants IS '企业（租户），组织层级根节点';
COMMENT ON COLUMN tenants.slug IS '企业唯一短名，对外路由标识';

-- ============================================================
-- departments：部门，可挂在租户根下或另一个部门下
-- ============================================================
CREATE TABLE IF NOT EXISTS departments (
    id         BIGSERIAL PRIMARY KEY,
    tenant_id  BIGINT      NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    parent_id  BIGINT      REFERENCES departments (id) ON DELETE RESTRICT,
    slug       TEXT        NOT NULL,
    name       TEXT        NOT NULL,
    -- path 是物化路径，形如 /3/11/，以 '/' 开头并以 '/' 结尾
    path       TEXT        NOT NULL DEFAULT '',
    -- depth 是层级深度，根下直属部门为 1
    depth      INTEGER     NOT NULL DEFAULT 1 CHECK (depth >= 1),
    status     TEXT        NOT NULL DEFAULT 'active'
                         CHECK (status IN ('active', 'suspended', 'archived')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 同租户下部门短名唯一
    CONSTRAINT departments_slug_uniq UNIQUE (tenant_id, slug),
    -- 一个部门只能挂一个父部门
    CONSTRAINT departments_no_self_parent CHECK (parent_id IS NULL OR parent_id <> id)
);

COMMENT ON TABLE departments IS '部门，支持多级嵌套';
COMMENT ON COLUMN departments.path IS '物化路径 /1/4/，前缀匹配取子树';

CREATE INDEX IF NOT EXISTS idx_departments_tenant_parent
    ON departments (tenant_id, parent_id);
CREATE INDEX IF NOT EXISTS idx_departments_path
    ON departments (tenant_id, path text_pattern_ops);

-- ============================================================
-- projects：项目，挂在部门下
-- ============================================================
CREATE TABLE IF NOT EXISTS projects (
    id            BIGSERIAL PRIMARY KEY,
    tenant_id     BIGINT      NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    -- department_id 可为空，表示直接挂在租户根下
    department_id BIGINT      REFERENCES departments (id) ON DELETE RESTRICT,
    slug          TEXT        NOT NULL,
    name          TEXT        NOT NULL,
    status        TEXT        NOT NULL DEFAULT 'active'
                              CHECK (status IN ('active', 'suspended', 'archived')),
    description   TEXT        NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT projects_slug_uniq UNIQUE (tenant_id, slug)
);

COMMENT ON TABLE projects IS '项目，隶属部门或直接隶属企业';

CREATE INDEX IF NOT EXISTS idx_projects_tenant_department
    ON projects (tenant_id, department_id);

-- ============================================================
-- applications：应用（四层最末级），挂项目下，承载 API 凭证
-- ============================================================
CREATE TABLE IF NOT EXISTS applications (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   BIGINT      NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    project_id  BIGINT      NOT NULL REFERENCES projects (id) ON DELETE RESTRICT,
    slug        TEXT        NOT NULL,
    name        TEXT        NOT NULL,
    status      TEXT        NOT NULL DEFAULT 'active'
                          CHECK (status IN ('active', 'suspended', 'archived')),
    description TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT applications_slug_uniq UNIQUE (tenant_id, slug)
);

COMMENT ON TABLE applications IS '应用，四层组织末级，API 凭证归属主体';

CREATE INDEX IF NOT EXISTS idx_applications_tenant_project
    ON applications (tenant_id, project_id);

-- ============================================================
-- api_credentials：应用 API 凭证（只存哈希，不存明文）
-- ============================================================
CREATE TABLE IF NOT EXISTS api_credentials (
    id             BIGSERIAL PRIMARY KEY,
    tenant_id      BIGINT      NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    application_id BIGINT      NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    name           TEXT        NOT NULL,
    -- key_prefix 是明文 Key 的前 8 位，仅用于界面识别，不足以还原
    key_prefix     TEXT        NOT NULL,
    -- key_hash 是完整 Key 的 FNV-1a 64 位哈希十六进制，
    -- 与数据面 gateway 的 resolveConsumer 同源算法（见 gateway/internal/proxy/requestid.go）
    key_hash       TEXT        NOT NULL,
    -- status: active 可用 / revoked 吊销 / expired 过期
    status         TEXT        NOT NULL DEFAULT 'active'
                               CHECK (status IN ('active', 'revoked', 'expired')),
    -- expires_at 为空表示长期有效
    expires_at     TIMESTAMPTZ,
    last_used_at   TIMESTAMPTZ,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT api_credentials_hash_uniq UNIQUE (key_hash)
);

COMMENT ON TABLE api_credentials IS '应用 API 凭证，只存 FNV-1a 哈希，明文不落库';
COMMENT ON COLUMN api_credentials.key_hash IS 'FNV-1a64 哈希（无 auth: 前缀），与数据面 consumer 同源';

CREATE INDEX IF NOT EXISTS idx_api_credentials_application
    ON api_credentials (application_id);
CREATE INDEX IF NOT EXISTS idx_api_credentials_tenant_status
    ON api_credentials (tenant_id, status);

-- ============================================================
-- updated_at 自动维护触发器
-- ============================================================
CREATE OR REPLACE FUNCTION eatc_set_updated_at()
    RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = now();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

COMMENT ON FUNCTION eatc_set_updated_at() IS '统一维护 updated_at 时间戳';

DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['tenants', 'departments', 'projects',
                             'applications', 'api_credentials']
    LOOP
        EXECUTE format(
            'DROP TRIGGER IF EXISTS trg_%s_updated_at ON %I', t, t);
        EXECUTE format(
            'CREATE TRIGGER trg_%s_updated_at BEFORE UPDATE ON %I '
            'FOR EACH ROW EXECUTE FUNCTION eatc_set_updated_at()', t, t);
    END LOOP;
END;
$$;
