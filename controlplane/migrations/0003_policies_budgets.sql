-- 0003_policies_budgets.sql —— 模型资源、访问策略与预算
--
-- 目的：承载 PRD M05 模型策略管理、M06 多租户与配额管理的数据模型，
--       并为「部门 → 项目 → 应用」四层聚合预算提供落库结构。
--
-- 设计要点：
--   1. 模型资源三层：providers（供应商）→ models（逻辑模型）→ model_deployments（部署实例）。
--      逻辑模型与部署解耦，才能做同名模型多部署的 Fallback。
--   2. 策略用「主体类型 + 主体 ID」的多态引用绑定到组织层级的任意一层，
--      这样同一张表既能表达租户级策略，也能表达部门/项目/应用级策略。
--   3. 预算表结构对齐数据面 Redis 额度层的口径（加权 Token 数），
--      控制面只负责「下发限额」，实际扣减仍由数据面 Redis 原子预占执行。
--   4. inherit_parents 标记该规则是否参与 min(parent, child) 继承计算。

-- ============================================================
-- providers：模型供应商
-- ============================================================
CREATE TABLE IF NOT EXISTS providers (
    id          BIGSERIAL PRIMARY KEY,
    slug        TEXT        NOT NULL UNIQUE,
    name        TEXT        NOT NULL,
    -- provider_type: openai / anthropic / azure / qwen / local 等
    provider_type TEXT      NOT NULL DEFAULT 'openai',
    base_url    TEXT        NOT NULL DEFAULT '',
    status      TEXT        NOT NULL DEFAULT 'active'
                          CHECK (status IN ('active', 'disabled')),
    description TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE providers IS '模型供应商';

-- ============================================================
-- models：逻辑模型（对业务方暴露的模型名）
-- ============================================================
CREATE TABLE IF NOT EXISTS models (
    id          BIGSERIAL PRIMARY KEY,
    slug        TEXT        NOT NULL UNIQUE,
    name        TEXT        NOT NULL,
    -- model_type: chat / embedding / rerank / image / audio
    model_type  TEXT        NOT NULL DEFAULT 'chat'
                          CHECK (model_type IN ('chat', 'embedding', 'rerank',
                                                'image', 'audio', 'other')),
    status      TEXT        NOT NULL DEFAULT 'active'
                          CHECK (status IN ('active', 'disabled')),
    description TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE models IS '逻辑模型，业务方请求使用的模型名';

-- ============================================================
-- model_deployments：模型部署实例（逻辑模型 → 实际后端）
-- ============================================================
CREATE TABLE IF NOT EXISTS model_deployments (
    id         BIGSERIAL PRIMARY KEY,
    model_id   BIGINT      NOT NULL REFERENCES models (id) ON DELETE CASCADE,
    provider_id BIGINT     NOT NULL REFERENCES providers (id) ON DELETE RESTRICT,
    -- deployment_name 是供应商侧的部署名，OpenAI 兼容场景下常等于模型名
    deployment_name TEXT   NOT NULL,
    -- upstream_model 是真实上游模型名（如 gpt-4o-2024-08-06）
    upstream_model TEXT    NOT NULL DEFAULT '',
    -- priority 越小越优先，用于 Fallback 排序
    priority   INTEGER     NOT NULL DEFAULT 100,
    -- weight 同优先级下的流量权重
    weight     INTEGER     NOT NULL DEFAULT 1 CHECK (weight > 0),
    status     TEXT        NOT NULL DEFAULT 'active'
                         CHECK (status IN ('active', 'disabled')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT model_deployments_uniq UNIQUE (model_id, provider_id, deployment_name)
);

COMMENT ON TABLE model_deployments IS '模型部署实例，支持同模型多部署做 Fallback';

CREATE INDEX IF NOT EXISTS idx_model_deployments_model
    ON model_deployments (model_id, priority);

-- ============================================================
-- policies：访问策略（可被发布的一组规则）
-- ============================================================
CREATE TABLE IF NOT EXISTS policies (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   BIGINT      NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    slug        TEXT        NOT NULL,
    name        TEXT        NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    -- status: draft 草稿 / published 已发布 / disabled 停用
    status      TEXT        NOT NULL DEFAULT 'draft'
                          CHECK (status IN ('draft', 'published', 'disabled')),
    -- version 每次发布自增，控制面下发给数据面时带版本号做幂等
    version     INTEGER     NOT NULL DEFAULT 1,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at TIMESTAMPTZ,
    CONSTRAINT policies_slug_uniq UNIQUE (tenant_id, slug)
);

COMMENT ON TABLE policies IS '访问策略容器，实际规则在 policy_rules';

CREATE INDEX IF NOT EXISTS idx_policies_tenant_status
    ON policies (tenant_id, status);

-- ============================================================
-- policy_rules：策略规则（多态绑定组织层级主体）
-- ============================================================
CREATE TABLE IF NOT EXISTS policy_rules (
    id         BIGSERIAL PRIMARY KEY,
    policy_id  BIGINT      NOT NULL REFERENCES policies (id) ON DELETE CASCADE,
    -- subject_type: tenant / department / project / application
    subject_type TEXT      NOT NULL
                         CHECK (subject_type IN ('tenant', 'department',
                                                 'project', 'application')),
    subject_id BIGINT      NOT NULL,
    -- effect: allow 允许 / deny 拒绝
    effect     TEXT        NOT NULL DEFAULT 'allow'
                         CHECK (effect IN ('allow', 'deny')),
    -- model_slug 为空表示对全部模型生效
    model_slug TEXT        NOT NULL DEFAULT '',
    -- rpm_limit 为空或 0 表示不限
    rpm_limit  INTEGER     NOT NULL DEFAULT 0 CHECK (rpm_limit >= 0),
    -- tpm_limit 每分钟 Token 上限，0 表示不限
    tpm_limit  INTEGER     NOT NULL DEFAULT 0 CHECK (tpm_limit >= 0),
    -- max_tokens 单次请求最大输出 Token，0 表示不限
    max_tokens INTEGER     NOT NULL DEFAULT 0 CHECK (max_tokens >= 0),
    description TEXT       NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE policy_rules IS '策略规则，多态绑定到组织层级的任一层主体';
COMMENT ON COLUMN policy_rules.subject_type IS '主体层级：tenant/department/project/application';

CREATE INDEX IF NOT EXISTS idx_policy_rules_policy
    ON policy_rules (policy_id);
CREATE INDEX IF NOT EXISTS idx_policy_rules_subject
    ON policy_rules (subject_type, subject_id);

-- ============================================================
-- budgets：预算（与数据面 Redis 额度层口径一致）
-- ============================================================
CREATE TABLE IF NOT EXISTS budgets (
    id           BIGSERIAL PRIMARY KEY,
    tenant_id    BIGINT      NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    -- subject_type / subject_id 同 policy_rules 的多态绑定
    subject_type TEXT       NOT NULL
                          CHECK (subject_type IN ('tenant', 'department',
                                                  'project', 'application')),
    subject_id   BIGINT      NOT NULL,
    -- class 是请求类别，与数据面 deriveClass 对齐：chat/embedding/rerank/batch/other
    class        TEXT       NOT NULL DEFAULT 'chat',
    -- limit_amount 是加权 Token 上限，与 Redis 桶的 limit 语义一致；0 表示不限额
    limit_amount BIGINT     NOT NULL DEFAULT 0 CHECK (limit_amount >= 0),
    -- inherit_parents 为 true 时参与 min(parent, child) 继承计算
    inherit_parents BOOLEAN NOT NULL DEFAULT TRUE,
    -- weight 覆盖：输入/输出/缓存 Token 的计价权重，JSONB 形如
    -- {"input":1,"output":2,"cached":0}
    weights      JSONB      NOT NULL DEFAULT '{"input":1,"output":1,"cached":0}'::jsonb,
    description  TEXT       NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 同一主体同一类别只保留一条预算
    CONSTRAINT budgets_uniq UNIQUE (tenant_id, subject_type, subject_id, class)
);

COMMENT ON TABLE budgets IS '预算规则，控制面下发限额，数据面 Redis 执行原子扣减';
COMMENT ON COLUMN budgets.limit_amount IS '加权 Token 上限，与数据面 Redis 桶 limit 同口径';
COMMENT ON COLUMN budgets.inherit_parents IS '是否参与 min(parent,child) 继承';

CREATE INDEX IF NOT EXISTS idx_budgets_subject
    ON budgets (tenant_id, subject_type, subject_id);

-- ============================================================
-- updated_at 触发器补齐
-- ============================================================
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['providers', 'models', 'model_deployments',
                             'policies', 'policy_rules', 'budgets']
    LOOP
        EXECUTE format(
            'DROP TRIGGER IF EXISTS trg_%s_updated_at ON %I', t, t);
        EXECUTE format(
            'CREATE TRIGGER trg_%s_updated_at BEFORE UPDATE ON %I '
            'FOR EACH ROW EXECUTE FUNCTION eatc_set_updated_at()', t, t);
    END LOOP;
END;
$$;
