-- 0011_alerts.sql —— 告警规则与阈值预警（PRD M10 审计中心配套）
--
-- 目的：把「告警」从纯记录升级为「规则驱动」：
--       用户配置阈值规则，控制面后台评估器周期比对用量，
--       超阈值时自动写入 0004 已有的 alerts 表形成告警事件。
--
-- 设计要点：
--   1. alert_rules 是新表，绑定主体沿用 budgets 的多态口径
--      （tenant/department/project/application），让告警与预算
--      落在同一个心智模型上：给谁、监控什么、超多少算异常。
--   2. 告警事件不另建表——复用 0004 的 alerts（alert_type/severity/
--      title/detail/status 结构都已具备），只补两列：
--        - rule_id   事件由哪条规则触发（手动建的告警此列为空）
--        - day_key   触发日（YYYYMMDD），配合唯一索引实现「同规则同日只报一次」
--   3. 去重口径：唯一索引 (rule_id, day_key) + INSERT ON CONFLICT DO NOTHING。
--      评估器每 5 分钟跑一次，同一规则同一天最多产生一条事件，
--      数据库约束兜底，应用层重复触发不会刷屏。
--   4. 预警口径说明：数据面 Redis 桶是约 20 分钟滚动窗口、按请求类别
--      独立计数，且只有数据面能访问 Redis；控制面预警按「当日累计加权
--      Token / 预算限额」评估（budgets.limit_amount 直接配置部分求和），
--      定位是提前量预警（如 80%），硬拒绝仍由数据面 429 执行。
--   5. 权限码 alert:read / alert:write 放在 alert 资源段下，
--      角色绑定照抄 0010 的三条规则（新权限码必须重新绑定才会落到内置角色）。

-- ============================================================
-- alert_rules：告警规则
-- ============================================================
CREATE TABLE IF NOT EXISTS alert_rules (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   BIGINT      NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    -- subject_type / subject_id 与 budgets 的多态绑定一致
    subject_type TEXT       NOT NULL
                           CHECK (subject_type IN ('tenant', 'department',
                                                   'project', 'application')),
    subject_id  BIGINT      NOT NULL,
    -- metric 是监控指标类型，本期实现 budget_usage（预算用量百分比）
    metric      TEXT        NOT NULL DEFAULT 'budget_usage'
                            CHECK (metric IN ('budget_usage')),
    -- threshold_pct 是触发阈值百分比，80 表示用量达到限额 80% 时告警
    threshold_pct INTEGER   NOT NULL DEFAULT 80
                            CHECK (threshold_pct > 0 AND threshold_pct <= 100),
    -- severity: info / warning / critical
    severity    TEXT        NOT NULL DEFAULT 'warning'
                            CHECK (severity IN ('info', 'warning', 'critical')),
    -- enabled 为 false 时评估器跳过该规则
    enabled     BOOLEAN     NOT NULL DEFAULT TRUE,
    description TEXT        NOT NULL DEFAULT '',
    -- last_fired_at 记录最近一次触发时刻，便于页面展示「最近触发」
    last_fired_at TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 同一企业同一主体同一指标只允许一条规则，避免重复告警
    CONSTRAINT alert_rules_uniq UNIQUE (tenant_id, subject_type, subject_id, metric)
);

COMMENT ON TABLE alert_rules IS '告警规则：主体 + 指标 + 阈值，由控制面评估器周期执行';
COMMENT ON COLUMN alert_rules.threshold_pct IS '触发阈值百分比，80 = 用量达限额 80% 时告警';
COMMENT ON COLUMN alert_rules.metric IS '监控指标，本期实现 budget_usage（预算用量占比）';

CREATE INDEX IF NOT EXISTS idx_alert_rules_tenant
    ON alert_rules (tenant_id, enabled);

-- ============================================================
-- alerts 表补列：规则关联与按日去重键
-- ============================================================
-- rule_id 可空：0004 的设计允许手动创建无规则告警，规则触发的才带 ID。
ALTER TABLE alerts
    ADD COLUMN IF NOT EXISTS rule_id BIGINT REFERENCES alert_rules (id)
        ON DELETE SET NULL;

-- day_key 是触发日标记（格式 YYYYMMDD，应用层写入），
-- 与 rule_id 组成唯一约束实现「同规则同日只报一次」。
ALTER TABLE alerts
    ADD COLUMN IF NOT EXISTS day_key TEXT NOT NULL DEFAULT '';

-- 部分唯一索引：只约束规则触发的事件（rule_id 非空），
-- 手动创建的告警 day_key/rule_id 为空，不受影响。
CREATE UNIQUE INDEX IF NOT EXISTS uq_alerts_rule_day
    ON alerts (rule_id, day_key)
    WHERE rule_id IS NOT NULL;

COMMENT ON COLUMN alerts.rule_id IS '触发本事件的告警规则，手动创建的告警为空';
COMMENT ON COLUMN alerts.day_key IS '触发日 YYYYMMDD，配合唯一索引做同日去重';

CREATE INDEX IF NOT EXISTS idx_alerts_rule
    ON alerts (rule_id, created_at DESC);

-- ============================================================
-- updated_at 触发器（对齐 0003 风格）
-- ============================================================
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['alert_rules']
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
-- 权限点与角色绑定（照抄 0010 模式）
-- ============================================================
INSERT INTO permissions (code, name, description) VALUES
    ('alert:read',  '查看告警', '查询告警规则与告警事件'),
    ('alert:write', '管理告警', '创建/启停/删除告警规则，处理告警事件')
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
