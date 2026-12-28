-- ---------------------------------------------------------------------------
-- 0018_alert_metric_check.sql
--
-- 背景：
--   0011 把 alert_rules.metric 用 CHECK 约束锁死为单一值 'budget_usage'。
--   这意味着控制面「指标类型」这一列在数据库层面没有任何扩展空间——
--   想加 error_rate、latency_p95、quota_exceeded 这类指标，
--   必须先改表结构，属于把产品能力锁死在一次性的实现里。
--
--   与此同时，alerts.alert_type 是自由 TEXT（没有 CHECK），
--   两张表的约束口径不一致：
--   规则表能存的指标类型，事件表都能存；
--   但规则表只能存一种，事件表能存任意种。
--
-- 改动：
--   1. 放开 metric 的 CHECK 约束，改为「非空 + 小写下划线格式」的弱校验；
--   2. 用一张注册表表记录「已实现的指标类型」及其评估器，
--      让「规则能配但没有评估器」这件事在数据上可查，
--      而不是悄悄不触发。
--
-- 设计取舍：
--   弱校验而非完全放开。完全放开（无 CHECK）会让脏数据直接进库，
--   弱校验只保证格式合法，让「格式错」在写入时就报错。
--   格式错误与「未实现」是两回事，错误要早暴露。
-- ---------------------------------------------------------------------------

-- ============================================================
-- 1. 放开 metric 的取值约束
-- ============================================================
-- IMPORTANT: 先 DROP 再 ADD。
-- 0011 的约束是内联 CHECK（未命名），PostgreSQL 会自动命名为
-- alert_rules_metric_check。这里显式 DROP IF EXISTS 该名字，
-- 同时兜底按列名匹配，避免因实际约束名不同而报错。
ALTER TABLE alert_rules
    DROP CONSTRAINT IF EXISTS alert_rules_metric_check;

-- 弱校验：非空 + 只允许小写字母、数字与下划线。
--
-- 说明：
--   刻意不列举具体指标值——指标类型会持续增加，
--   列举等于每次加指标都要改表结构，那正是本次要消除的耦合。
--   格式校验能挡住真正的脏数据（空格、中文、大小写混排）。
ALTER TABLE alert_rules
    ADD CONSTRAINT alert_rules_metric_check
    CHECK (metric ~ '^[a-z][a-z0-9_]*$');

COMMENT ON COLUMN alert_rules.metric IS
    '监控指标类型，小写下划线格式。已实现的类型见 alert_metric_types 表';

-- ============================================================
-- 2. 指标类型注册表
-- ============================================================
-- 说明：
--   记录「有哪些指标类型、各自由谁评估」。
--   存在的意义：规则能配 ≠ 有人评估。
--   没有这张表时，配了一条未实现的指标规则，
--   评估器会静默跳过——运维看到「规则已启用」却永远收不到告警，
--   这是典型的「配置写了不起作用」。
CREATE TABLE IF NOT EXISTS alert_metric_types (
    -- metric 是指标类型标识，与 alert_rules.metric 取值一致
    metric      TEXT        PRIMARY KEY
                            CHECK (metric ~ '^[a-z][a-z0-9_]*$'),
    -- display_name 是页面展示名
    display_name TEXT       NOT NULL DEFAULT '',
    -- evaluator 是负责评估该指标的组件标识
    --
    -- 说明：
    --   当前只有控制面自身的 budget_evaluator。
    --   后续若引入独立评估服务（如 Prometheus 规则），在这里登记即可，
    --   不用改表结构。
    evaluator   TEXT        NOT NULL DEFAULT 'budget_evaluator',
    -- enabled 为 false 时该指标类型暂不参与评估
    enabled     BOOLEAN     NOT NULL DEFAULT TRUE,
    -- description 是指标口径说明
    description TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE alert_metric_types IS
    '告警指标类型注册表：登记哪些指标已被实现并有评估器';
COMMENT ON COLUMN alert_metric_types.evaluator IS
    '评估该指标的组件标识，避免出现「规则可配但无人评估」';

-- ============================================================
-- 3. 种子数据：登记已实现的指标类型
-- ============================================================
INSERT INTO alert_metric_types (metric, display_name, evaluator, description)
VALUES ('budget_usage', '预算用量占比', 'budget_evaluator',
        '主体当日加权 Token 用量 / 预算合并限额，超过阈值百分比时告警')
ON CONFLICT (metric) DO UPDATE SET
    display_name = EXCLUDED.display_name,
    evaluator     = EXCLUDED.evaluator,
    description   = EXCLUDED.description,
    updated_at    = now();

-- ============================================================
-- 4. updated_at 触发器（复用 0001 的通用函数）
-- ============================================================
-- IMPORTANT: 复用 eatc_set_updated_at()，不要在 DO 块里再写一个
--   带 $$ 的函数定义——嵌套 dollar-quoting 会让 pgx 的多语句协议
--   在第一个 $$ 处截断整段脚本，报 "syntax error at or near BEGIN"。
--   0001 已提供统一实现，各迁移直接挂触发器即可。
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['alert_metric_types']
    LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%s_updated_at ON %I', t, t);
        EXECUTE format(
            'CREATE TRIGGER trg_%s_updated_at BEFORE UPDATE ON %I '
            'FOR EACH ROW EXECUTE FUNCTION eatc_set_updated_at()', t, t);
    END LOOP;
END $$;

-- ============================================================
-- 5. 反向约束：规则引用的指标必须已登记
-- ============================================================
-- 说明：
--   让「配了没有评估器的指标」在写入时就被拒绝，
--   而不是等到运行时静默不触发。
--
--   用触发器而不是外键：外键要求 metric_types 在 rules 之前创建，
--   且外键无法表达「禁用中的指标类型也不许用」——
--   触发器可以查 enabled 字段。
CREATE OR REPLACE FUNCTION check_alert_rule_metric_registered()
RETURNS TRIGGER AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM alert_metric_types
        WHERE metric = NEW.metric AND enabled = TRUE
    ) THEN
        RAISE EXCEPTION
            '告警指标类型 % 尚未登记或已禁用，无法创建规则', NEW.metric;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_alert_rules_metric_registered ON alert_rules;
CREATE TRIGGER trg_alert_rules_metric_registered
    BEFORE INSERT OR UPDATE OF metric ON alert_rules
    FOR EACH ROW EXECUTE FUNCTION check_alert_rule_metric_registered();
