-- 0005_components_config.sql —— 组件实例、组件凭证与配置中心
--
-- 目的：承载 PRD 第 3 节「组件管理」与「配置中心」两组表，
--       支撑 M06 统一配置中心与最终验收项 #5（发布模型访问策略）、#6（管理三个开源组件）。
--
-- 设计要点：
--   1. component_instances 记录三大开源组件（New API / LiteLLM / 入口代理）
--      的部署信息与版本，满足 PRD「所有组件必须固定版本」。
--   2. component_credentials 只存密钥哈希与前缀，明文不入库（PRD 原则 8）。
--   3. config_revisions 是「配置内容 + 版本」的不可变快照，
--      config_deployments 记录某次发布把哪个版本推给了哪个网关实例，
--      保证「失败配置不覆盖最后有效配置」可追溯（PRD 8.2）。
--   4. config_change_logs 记录配置变更的操作者与前后差异。

-- ============================================================
-- component_instances：开源组件实例
-- ============================================================
CREATE TABLE IF NOT EXISTS component_instances (
    id            BIGSERIAL PRIMARY KEY,
    slug          TEXT        NOT NULL UNIQUE,
    name          TEXT        NOT NULL,
    -- component_type: gateway / newapi / litellm / postgres / redis
    component_type TEXT       NOT NULL,
    -- version 固定版本号，不允许 latest（PRD 原则 14）
    version       TEXT        NOT NULL,
    -- base_url 是管理入口地址
    base_url      TEXT        NOT NULL DEFAULT '',
    -- status: running / stopped / degraded / unknown
    status        TEXT        NOT NULL DEFAULT 'unknown'
                              CHECK (status IN ('running', 'stopped',
                                                'degraded', 'unknown')),
    -- health_detail 存健康检查返回的原始 JSON
    health_detail JSONB       NOT NULL DEFAULT '{}'::jsonb,
    -- last_checked_at 是最近一次健康检查时间
    last_checked_at TIMESTAMPTZ,
    description   TEXT        NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE component_instances IS '开源组件实例登记';
COMMENT ON COLUMN component_instances.version IS '固定版本号，禁止使用 latest';

-- ============================================================
-- component_credentials：组件访问凭证
-- ============================================================
CREATE TABLE IF NOT EXISTS component_credentials (
    id          BIGSERIAL PRIMARY KEY,
    component_id BIGINT     NOT NULL REFERENCES component_instances (id) ON DELETE CASCADE,
    name        TEXT        NOT NULL,
    -- key_prefix 是明文前 8 位，仅供界面识别
    key_prefix  TEXT        NOT NULL,
    -- key_hash 是明文的 FNV-1a 64 位哈希，明文不落库
    key_hash    TEXT        NOT NULL,
    status      TEXT        NOT NULL DEFAULT 'active'
                          CHECK (status IN ('active', 'revoked')),
    expires_at  TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT component_credentials_hash_uniq UNIQUE (key_hash)
);

COMMENT ON TABLE component_credentials IS '组件访问凭证，只存哈希，明文不入库';

-- ============================================================
-- config_revisions：配置版本快照（不可变）
-- ============================================================
CREATE TABLE IF NOT EXISTS config_revisions (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   BIGINT      NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    -- config_key 是配置项路径，如 quota.tenants / policy.default
    config_key  TEXT        NOT NULL,
    -- version 是该配置项的版本号，自增
    version     INTEGER     NOT NULL DEFAULT 1,
    -- content 是配置内容的 JSONB 快照，一经写入不可修改
    content     JSONB       NOT NULL,
    -- content_hash 是内容哈希，用于幂等下发与去重
    content_hash TEXT       NOT NULL,
    -- status: draft / published / rolled_back
    status      TEXT        NOT NULL DEFAULT 'draft'
                          CHECK (status IN ('draft', 'published', 'rolled_back')),
    -- created_by 是操作者用户 ID
    created_by  BIGINT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at TIMESTAMPTZ,
    -- 同一配置项同一版本唯一
    CONSTRAINT config_revisions_uniq UNIQUE (tenant_id, config_key, version)
);

COMMENT ON TABLE config_revisions IS '配置版本快照，不可变，用于回滚与追溯';

CREATE INDEX IF NOT EXISTS idx_config_revisions_key
    ON config_revisions (tenant_id, config_key, version DESC);

-- ============================================================
-- config_deployments：配置下发记录
-- ============================================================
CREATE TABLE IF NOT EXISTS config_deployments (
    id          BIGSERIAL PRIMARY KEY,
    revision_id BIGINT      NOT NULL REFERENCES config_revisions (id) ON DELETE CASCADE,
    -- target 是下发目标标识（如网关实例 ID 或 "all"）
    target      TEXT        NOT NULL DEFAULT 'all',
    -- status: pending / succeeded / failed
    status      TEXT        NOT NULL DEFAULT 'pending'
                          CHECK (status IN ('pending', 'succeeded', 'failed')),
    -- error_detail 记录失败原因
    error_detail TEXT       NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at TIMESTAMPTZ
);

COMMENT ON TABLE config_deployments IS '配置下发记录，支撑失败不覆盖最后有效配置';

CREATE INDEX IF NOT EXISTS idx_config_deployments_revision
    ON config_deployments (revision_id);

-- ============================================================
-- config_change_logs：配置变更日志
-- ============================================================
CREATE TABLE IF NOT EXISTS config_change_logs (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   BIGINT      NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    config_key  TEXT        NOT NULL,
    -- from_version / to_version 记录版本跃迁
    from_version INTEGER    NOT NULL DEFAULT 0,
    to_version   INTEGER    NOT NULL DEFAULT 0,
    -- operator 是操作者用户 ID
    operator    BIGINT,
    -- diff 存变更差异 JSONB
    diff        JSONB       NOT NULL DEFAULT '{}'::jsonb,
    request_id  TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE config_change_logs IS '配置变更日志';

CREATE INDEX IF NOT EXISTS idx_config_change_logs_tenant_time
    ON config_change_logs (tenant_id, created_at DESC);

-- ============================================================
-- updated_at 触发器补齐
-- ============================================================
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['component_instances', 'component_credentials']
    LOOP
        EXECUTE format(
            'DROP TRIGGER IF EXISTS trg_%s_updated_at ON %I', t, t);
        EXECUTE format(
            'CREATE TRIGGER trg_%s_updated_at BEFORE UPDATE ON %I '
            'FOR EACH ROW EXECUTE FUNCTION eatc_set_updated_at()', t, t);
    END LOOP;
END;
$$;
