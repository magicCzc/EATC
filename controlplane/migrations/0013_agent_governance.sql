-- 0013_agent_governance.sql —— 智能体治理：注册表与行为审计（起步）
--
-- 立项依据（市场与监管）：
--   1. 信通院《智能体治理研究报告(2026)》提出核心方法论：
--      「治理锚点从『审批一个服务』转向『标识每一个运行中的智能体』」，
--      要求事中透明披露 + 全程日志留痕、实时监测、熔断干预、人在回环；
--      事后要有完整的行为审计。
--   2. Gartner《Agentic AI Governance Requires More Than Policies》
--      提出要建立 agent 身份平台与非人身份框架（non-human identity）。
--   3. 网信办 2026-05《智能体规范应用与创新发展实施意见》明确决策权限边界。
--
-- 本次（起步阶段）范围克制，只做控制面侧的「登记 + 留痕 + 查询」：
--   - agents：智能体注册表（标识每一个智能体，是治理锚点的落点）
--   - agent_audit_logs：智能体行为审计流水（事后完整行为审计的载体）
--
-- 设计要点：
--   1. agents.slug 在租户内唯一（CONSTRAINT agents_slug_uniq），
--      对应「非人身份框架」——智能体需要可被唯一指认的标识；
--      跨租户同名是允许的（不同企业的智能体互不相干）。
--   2. owner_user_id 指向 users.id，体现「人在回环」：每个智能体都有归属人。
--   3. declared_scopes 是智能体「自声明」的权限范围（JSONB 字符串数组），
--      与策略规则（policy_rules）区分：这里是声明，实际放行仍由网关策略裁决。
--      NOTE: 声明不等于授权，声明只用于比对与披露。
--   4. agent_audit_logs.request_id 与网关 request_id 关联，
--      便于把「谁在做什么」与「这次调用消耗了什么」串起来。
--   5. 权限码 agent:read / agent:write 放在 agent 资源段下，
--      角色绑定照抄 0011 的三条规则（新权限码必须重新绑定才会落到内置角色）。

-- ============================================================
-- agents：智能体注册表
-- ============================================================
CREATE TABLE IF NOT EXISTS agents (
    id            BIGSERIAL PRIMARY KEY,
    tenant_id     BIGINT      NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    -- slug 是智能体在租户内的唯一标识（非人身份的载体）
    slug          TEXT        NOT NULL,
    name          TEXT        NOT NULL,
    description   TEXT        NOT NULL DEFAULT '',
    -- owner_user_id 是归属人，体现「人在回环」；为空表示暂未指定归属人
    owner_user_id BIGINT      REFERENCES users (id) ON DELETE SET NULL,
    -- status: active 启用 / disabled 已禁用（熔断后的人工干预结果）
    status        TEXT        NOT NULL DEFAULT 'active'
                            CHECK (status IN ('active', 'disabled')),
    -- agent_type 是智能体类型，本期先固定三类
    agent_type    TEXT        NOT NULL DEFAULT 'chat'
                            CHECK (agent_type IN ('chat', 'planner', 'tool_use')),
    -- declared_scopes 是声明的权限范围（JSONB 字符串数组），默认空数组
    declared_scopes JSONB     NOT NULL DEFAULT '[]'::jsonb,
    -- model_slug 是该智能体使用的模型标识，空表示未指定
    model_slug    TEXT        NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 同一企业同一 slug 只允许一个智能体
    CONSTRAINT agents_slug_uniq UNIQUE (tenant_id, slug)
);

COMMENT ON TABLE agents IS '智能体注册表：治理锚点，标识每一个运行中的智能体';
COMMENT ON COLUMN agents.slug IS '租户内唯一的智能体标识（非人身份载体）';
COMMENT ON COLUMN agents.owner_user_id IS '智能体归属人，体现人在回环；为空表示暂未指定';
COMMENT ON COLUMN agents.status IS 'active 启用 / disabled 已禁用（熔断后的人工干预结果）';
COMMENT ON COLUMN agents.agent_type IS '智能体类型：chat 对话 / planner 规划 / tool_use 工具调用';
COMMENT ON COLUMN agents.declared_scopes IS '智能体自声明的权限范围（JSONB 字符串数组），声明不等于授权';
COMMENT ON COLUMN agents.model_slug IS '该智能体使用的模型标识，空表示未指定';

CREATE INDEX IF NOT EXISTS idx_agents_tenant_status
    ON agents (tenant_id, status);

-- ============================================================
-- agent_audit_logs：智能体行为审计流水
-- ============================================================
CREATE TABLE IF NOT EXISTS agent_audit_logs (
    id         BIGSERIAL PRIMARY KEY,
    tenant_id  BIGINT      NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    agent_id   BIGINT      NOT NULL REFERENCES agents (id) ON DELETE CASCADE,
    -- request_id 与网关 request_id 关联，便于串联调用链路
    request_id TEXT        NOT NULL DEFAULT '',
    -- action 是动作名，如 tool_call / model_invoke / policy_deny
    action     TEXT        NOT NULL,
    -- resource 是操作对象标识（如工具名、模型标识）
    resource   TEXT        NOT NULL DEFAULT '',
    -- result 是执行结果：success 成功 / failed 失败 / denied 被拒
    result     TEXT        NOT NULL DEFAULT 'success'
                          CHECK (result IN ('success', 'failed', 'denied')),
    -- detail 是详情（JSONB），结构随 action 变化
    detail     JSONB       NOT NULL DEFAULT '{}'::jsonb,
    -- latency_ms 是该次动作耗时（毫秒）
    latency_ms INTEGER     NOT NULL DEFAULT 0 CHECK (latency_ms >= 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE agent_audit_logs IS '智能体行为审计流水：事后完整行为审计的载体';
COMMENT ON COLUMN agent_audit_logs.request_id IS '关联网关 request_id，用于串联调用链路';
COMMENT ON COLUMN agent_audit_logs.result IS '执行结果：success 成功 / failed 失败 / denied 被拒';
COMMENT ON COLUMN agent_audit_logs.detail IS '动作详情（JSONB），结构随 action 变化';
COMMENT ON COLUMN agent_audit_logs.latency_ms IS '该次动作耗时（毫秒）';

-- 按智能体 + 时间倒序查询是审计页的主路径。
CREATE INDEX IF NOT EXISTS idx_agent_audit_logs_agent_time
    ON agent_audit_logs (agent_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_agent_audit_logs_tenant_time
    ON agent_audit_logs (tenant_id, created_at DESC);

-- ============================================================
-- updated_at 触发器（对齐 0003 / 0011 风格）
-- ============================================================
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['agents']
    LOOP
        EXECUTE format(
            'DROP TRIGGER IF EXISTS trg_%s_updated_at ON %I', t, t);
        EXECUTE format(
            'CREATE TRIGGER trg_%s_updated_at BEFORE UPDATE ON %I '
            'FOR EACH ROW EXECUTE FUNCTION eatc_set_updated_at()', t, t);
    END LOOP;
END;
$$;

-- ============================================================
-- 权限点与角色绑定（照抄 0011 模式）
-- ============================================================
INSERT INTO permissions (code, name, description) VALUES
    ('agent:read',  '查看智能体', '查询智能体注册表、行为审计与统计'),
    ('agent:write', '管理智能体', '注册/修改/禁用智能体')
ON CONFLICT (code) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM roles r
CROSS JOIN permissions p
WHERE r.slug = 'platform_admin'
ON CONFLICT DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM roles r
CROSS JOIN permissions p
WHERE r.slug = 'tenant_admin'
  AND p.code <> 'org:tenant:write'
  AND p.code <> 'system:admin'
ON CONFLICT DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM roles r
CROSS JOIN permissions p
WHERE r.slug = 'tenant_viewer'
  AND p.code LIKE '%:read'
ON CONFLICT DO NOTHING;
