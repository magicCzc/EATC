-- 0009_reconciliation.sql —— 对账周期、上游账单条目、周期快照与差异明细
--
-- 目的：承载 PRD 缺口 #14「对账报表与差异定位」的数据模型，
--      让「上游供应商账单」与「本地账本（usage_records + cost_records）」可以按周期比对。
--
-- 设计要点：
--   1. 两侧数据严格分表存放，杜绝同源自对账：
--        - upstream_bill_entries 只存「外部导入的上游账单原始条目」；
--        - reconciliation_snapshots 只存「两侧按模型汇总的结果」；
--      差异由两者比对得出，不允许把本地账本自己跟自己比。
--   2. reconciliation_periods 是对账周期（起止时间 + 状态 + 触发方式），
--      一个周期对应一次完整的导入与比对动作。
--   3. tenant_id 可空表示平台级作用域（与项目其它表保持一致）：
--      NULL = 全平台汇总口径，非空 = 单一企业口径。
--   4. 唯一约束防重复导入：
--      同一租户 + 同一周期只允许一个对账周期；
--      同一周期内同一条账单行只保留一份。
--   5. 金额统一用 NUMERIC，单位「分」（与 cost_records.cost_amount 同量纲）；
--      Token 用 BIGINT 整数，绝不使用浮点数存钱，避免精度丢失。

-- ============================================================
-- reconciliation_periods：对账周期
-- ============================================================
CREATE TABLE IF NOT EXISTS reconciliation_periods (
    id             BIGSERIAL PRIMARY KEY,
    -- tenant_id 为 NULL 表示平台级作用域（跨企业汇总口径）
    tenant_id      BIGINT      REFERENCES tenants (id) ON DELETE CASCADE,
    -- period_start / period_end 是对账区间，左闭右开
    period_start   TIMESTAMPTZ NOT NULL,
    period_end     TIMESTAMPTZ NOT NULL,
    -- status: pending / running / completed / failed
    status         TEXT        NOT NULL DEFAULT 'pending'
                              CHECK (status IN ('pending', 'running',
                                                'completed', 'failed')),
    -- trigger_type: manual（人工上传账单）/ scheduled（定时任务）/ api（外部回调）
    trigger_type   TEXT        NOT NULL DEFAULT 'manual'
                              CHECK (trigger_type IN ('manual', 'scheduled', 'api')),
    -- source_name 是账单来源标识（如供应商名 + 账期），便于人工核对
    source_name    TEXT        NOT NULL DEFAULT '',
    -- currency 是本周期结算币种
    currency       TEXT        NOT NULL DEFAULT 'CNY',
    -- upstream_count 是上游账单条目数（成功解析的条数）
    upstream_count INTEGER     NOT NULL DEFAULT 0,
    -- upstream_unparsed 是上游账单中无法解析的行数，必须显式记录，不允许静默丢弃
    upstream_unparsed INTEGER  NOT NULL DEFAULT 0,
    -- local_count 是本地账本参与比对的用量记录条数
    local_count    INTEGER     NOT NULL DEFAULT 0,
    -- 两侧汇总差额：上游减本地
    token_diff     BIGINT      NOT NULL DEFAULT 0,
    amount_diff    NUMERIC(18, 4) NOT NULL DEFAULT 0,
    -- diff_count 是差异明细条数
    diff_count     INTEGER     NOT NULL DEFAULT 0,
    -- last_error 记录导入或比对过程中的错误说明
    last_error     TEXT        NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at   TIMESTAMPTZ
);

COMMENT ON TABLE reconciliation_periods IS '对账周期，tenant_id 为空表示平台级口径';
COMMENT ON COLUMN reconciliation_periods.tenant_id IS 'NULL 表示平台级作用域';
COMMENT ON COLUMN reconciliation_periods.token_diff IS '上游减本地的 Token 差额';
COMMENT ON COLUMN reconciliation_periods.amount_diff IS '上游减本地的金额差额，单位「分」';

-- 说明：
--   唯一约束必须用表达式索引而不是 UNIQUE (tenant_id, period_start, period_end)。
--   PostgreSQL 中 NULL 互不相等，普通唯一约束对「平台级作用域（tenant_id IS NULL）」
--   完全不生效，会允许同一个周期被重复插入多次。
--   COALESCE(tenant_id, 0) 把 NULL 折叠成哨兵值 0（合法租户 ID 从 1 开始），
--   这样平台级与租户级两条路径都能被同一个唯一约束兜住。
CREATE UNIQUE INDEX IF NOT EXISTS idx_reconciliation_periods_uniq
    ON reconciliation_periods
    (COALESCE(tenant_id, 0), period_start, period_end);

CREATE INDEX IF NOT EXISTS idx_reconciliation_periods_tenant_time
    ON reconciliation_periods (tenant_id, period_start DESC);
CREATE INDEX IF NOT EXISTS idx_reconciliation_periods_status
    ON reconciliation_periods (status, created_at DESC);

-- ============================================================
-- upstream_bill_entries：上游账单条目（外部导入的真实数据）
-- ============================================================
CREATE TABLE IF NOT EXISTS upstream_bill_entries (
    id             BIGSERIAL PRIMARY KEY,
    -- period_id 所属对账周期
    period_id      BIGINT      NOT NULL
                              REFERENCES reconciliation_periods (id)
                              ON DELETE CASCADE,
    -- tenant_id 与周期保持一致，NULL 表示平台级
    tenant_id      BIGINT      REFERENCES tenants (id) ON DELETE CASCADE,
    -- model_slug 是上游账单里的模型标识
    model_slug     TEXT        NOT NULL DEFAULT '',
    -- request_id 是上游账单自带的请求标识，可为空；
    -- 有值时可用于精确定位到本地 request_events
    request_id     TEXT        NOT NULL DEFAULT '',
    -- occurred_at 是账单条目的计费时刻
    occurred_at    TIMESTAMPTZ NOT NULL,
    -- input_tokens / output_tokens / total_tokens 是账单上的 Token 数
    input_tokens   BIGINT      NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens  BIGINT      NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    total_tokens   BIGINT      NOT NULL DEFAULT 0 CHECK (total_tokens >= 0),
    -- amount 是账单金额，单位「分」，币种见 currency
    amount         NUMERIC(18, 4) NOT NULL DEFAULT 0 CHECK (amount >= 0),
    currency       TEXT        NOT NULL DEFAULT 'CNY',
    -- row_hash 是条目内容的稳定摘要，用于防重复导入
    row_hash       TEXT        NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 同一周期内同一条账单行只保留一份，重复导入执行覆盖
    CONSTRAINT upstream_bill_entries_uniq UNIQUE (period_id, row_hash)
);

COMMENT ON TABLE upstream_bill_entries IS '上游账单条目，仅存外部导入的真实数据';
COMMENT ON COLUMN upstream_bill_entries.amount IS '单位「分」，与 cost_records.cost_amount 同量纲';
COMMENT ON COLUMN upstream_bill_entries.row_hash IS '条目内容摘要，防止同一账单重复导入';

CREATE INDEX IF NOT EXISTS idx_upstream_bill_entries_period_model
    ON upstream_bill_entries (period_id, model_slug);
CREATE INDEX IF NOT EXISTS idx_upstream_bill_entries_request
    ON upstream_bill_entries (request_id)
    WHERE request_id <> '';

-- ============================================================
-- reconciliation_snapshots：周期快照（两侧按模型聚合的结果）
-- ============================================================
CREATE TABLE IF NOT EXISTS reconciliation_snapshots (
    id             BIGSERIAL PRIMARY KEY,
    -- period_id 所属对账周期
    period_id      BIGINT      NOT NULL
                              REFERENCES reconciliation_periods (id)
                              ON DELETE CASCADE,
    -- tenant_id 与周期保持一致，NULL 表示平台级
    tenant_id      BIGINT      REFERENCES tenants (id) ON DELETE CASCADE,
    -- model_slug 是模型标识
    model_slug     TEXT        NOT NULL DEFAULT '',
    -- local_* 是本地账本侧聚合结果（来自 usage_records / cost_records）
    local_count    INTEGER     NOT NULL DEFAULT 0,
    local_tokens   BIGINT      NOT NULL DEFAULT 0,
    local_amount   NUMERIC(18, 4) NOT NULL DEFAULT 0,
    -- upstream_* 是上游账单侧聚合结果（来自 upstream_bill_entries）
    upstream_count INTEGER     NOT NULL DEFAULT 0,
    upstream_tokens BIGINT     NOT NULL DEFAULT 0,
    upstream_amount NUMERIC(18, 4) NOT NULL DEFAULT 0,
    -- 差额 = 上游 - 本地
    token_diff     BIGINT      NOT NULL DEFAULT 0,
    amount_diff    NUMERIC(18, 4) NOT NULL DEFAULT 0,
    -- currency 是币种
    currency       TEXT        NOT NULL DEFAULT 'CNY',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 同一周期同一模型只有一条快照，重跑对账执行覆盖
    CONSTRAINT reconciliation_snapshots_uniq UNIQUE (period_id, model_slug)
);

COMMENT ON TABLE reconciliation_snapshots IS '对账周期快照，按模型记录两侧汇总与差额';
COMMENT ON COLUMN reconciliation_snapshots.local_amount IS '本地账本金额合计，单位「分」';
COMMENT ON COLUMN reconciliation_snapshots.upstream_amount IS '上游账单金额合计，单位「分」';

CREATE INDEX IF NOT EXISTS idx_reconciliation_snapshots_period
    ON reconciliation_snapshots (period_id);

-- ============================================================
-- reconciliation_diffs：差异明细（可定位到具体单据）
-- ============================================================
CREATE TABLE IF NOT EXISTS reconciliation_diffs (
    id             BIGSERIAL PRIMARY KEY,
    -- period_id 所属对账周期
    period_id      BIGINT      NOT NULL
                              REFERENCES reconciliation_periods (id)
                              ON DELETE CASCADE,
    -- tenant_id 与周期保持一致，NULL 表示平台级
    tenant_id      BIGINT      REFERENCES tenants (id) ON DELETE CASCADE,
    -- diff_type 是差异类型：
    --   local_missing    本地缺失（上游有账单，本地账本查无此单）
    --   upstream_missing 上游缺失（本地有调用，上游账单查无此单）
    --   token_mismatch   Token 数差异
    --   amount_mismatch  金额差异
    diff_type      TEXT        NOT NULL
                              CHECK (diff_type IN ('local_missing',
                                                   'upstream_missing',
                                                   'token_mismatch',
                                                   'amount_mismatch')),
    -- align_key 是对齐键，用来在同类型差异内唯一定位一条：
    --   请求级对齐时是 request_id，模型日级对齐时是「模型|日期」
    align_key      TEXT        NOT NULL DEFAULT '',
    -- model_slug 是差异涉及的模型
    model_slug     TEXT        NOT NULL DEFAULT '',
    -- request_id 用于定位到具体请求（来自上游账单或本地事件）
    request_id     TEXT        NOT NULL DEFAULT '',
    -- usage_id 用于定位到具体用量记录（本地账本侧）
    usage_id       BIGINT      NOT NULL DEFAULT 0,
    -- 两侧数值：本地侧
    local_tokens   BIGINT      NOT NULL DEFAULT 0,
    local_amount   NUMERIC(18, 4) NOT NULL DEFAULT 0,
    -- 两侧数值：上游侧
    upstream_tokens BIGINT     NOT NULL DEFAULT 0,
    upstream_amount NUMERIC(18, 4) NOT NULL DEFAULT 0,
    -- 差额 = 上游 - 本地
    token_diff     BIGINT      NOT NULL DEFAULT 0,
    amount_diff    NUMERIC(18, 4) NOT NULL DEFAULT 0,
    -- currency 是币种
    currency       TEXT        NOT NULL DEFAULT 'CNY',
    -- detail 是人类可读的差异说明
    detail         TEXT        NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 同一周期内同一条差异只保留一份，重跑对账执行覆盖
    CONSTRAINT reconciliation_diffs_uniq
        UNIQUE (period_id, diff_type, align_key)
);

COMMENT ON TABLE reconciliation_diffs IS '对账差异明细，可定位到 request_id / usage_id';
COMMENT ON COLUMN reconciliation_diffs.diff_type IS 'local_missing/upstream_missing/token_mismatch/amount_mismatch';
COMMENT ON COLUMN reconciliation_diffs.align_key IS '对齐键：请求号或「模型|日期」';
COMMENT ON COLUMN reconciliation_diffs.amount_diff IS '上游减本地的金额差额，单位「分」';

CREATE INDEX IF NOT EXISTS idx_reconciliation_diffs_period
    ON reconciliation_diffs (period_id, diff_type);
CREATE INDEX IF NOT EXISTS idx_reconciliation_diffs_request
    ON reconciliation_diffs (request_id)
    WHERE request_id <> '';
