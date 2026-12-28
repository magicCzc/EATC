-- 0004_usage_cost.sql —— 调用事件、用量记录、价格版本与成本核算
--
-- 目的：承载 PRD M07 统一用量中心、M08 成本中心的数据模型。
--
-- 设计要点：
--   1. request_events 存「一次逻辑请求」的事件流水，唯一约束保证幂等，
--      防止同一个 request_id 被多组件重复累加（PRD 第 6 节硬要求）。
--   2. usage_records 存「一次模型实际调用」的用量，与 request_events 是一对多
--      （一次请求可能因 Fallback 触发多次尝试）。
--   3. model_prices 带 version 字段，价格调整不覆盖历史，
--      历史成本可按当时价格版本准确重算。
--   4. cost_records 是核算结果快照，存当时生效的价格版本号与金额。
--   5. measurement_type 严格区分 ACTUAL / ESTIMATED / UNKNOWN，
--      杜绝把估算值当实际值入库（PRD 第 6 节）。

-- ============================================================
-- request_events：统一调用事件流水
-- ============================================================
CREATE TABLE IF NOT EXISTS request_events (
    id           BIGSERIAL PRIMARY KEY,
    -- request_id 是逻辑请求级 ID，跨尝试稳定，全局唯一
    request_id   TEXT        NOT NULL UNIQUE,
    -- trace_id 预留用于 OTel 链路串联
    trace_id     TEXT        NOT NULL DEFAULT '',
    tenant_id    BIGINT      REFERENCES tenants (id) ON DELETE SET NULL,
    -- subject_type / subject_id 记录该请求归属的组织层级主体
    subject_type TEXT        NOT NULL DEFAULT ''
                            CHECK (subject_type IN ('', 'tenant', 'department',
                                                    'project', 'application')),
    subject_id   BIGINT      NOT NULL DEFAULT 0,
    model_slug   TEXT        NOT NULL DEFAULT '',
    -- attempt_count 记录该逻辑请求实际发起的尝试次数（Fallback 会 >1）
    attempt_count INTEGER    NOT NULL DEFAULT 1,
    -- status: success / failed / rejected
    status       TEXT        NOT NULL DEFAULT 'success'
                            CHECK (status IN ('success', 'failed', 'rejected')),
    -- http_status 是最终返回给业务方的状态码
    http_status  INTEGER     NOT NULL DEFAULT 0,
    latency_ms   INTEGER     NOT NULL DEFAULT 0,
    -- ttft_ms 首字延迟，0 表示无流式或未采集
    ttft_ms      INTEGER     NOT NULL DEFAULT 0,
    error_code   TEXT        NOT NULL DEFAULT '',
    -- occurred_at 是事件发生时刻（按各组件本地时钟归一后的时间）
    occurred_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE request_events IS '统一调用事件流水，request_id 唯一保证去重';
COMMENT ON COLUMN request_events.attempt_count IS '实际尝试次数，Fallback 会大于 1';

CREATE INDEX IF NOT EXISTS idx_request_events_tenant_time
    ON request_events (tenant_id, occurred_at DESC);
CREATE INDEX IF NOT EXISTS idx_request_events_subject_time
    ON request_events (subject_type, subject_id, occurred_at DESC);
CREATE INDEX IF NOT EXISTS idx_request_events_model_time
    ON request_events (model_slug, occurred_at DESC);

-- ============================================================
-- usage_records：单次模型调用用量
-- ============================================================
CREATE TABLE IF NOT EXISTS usage_records (
    id             BIGSERIAL PRIMARY KEY,
    -- request_id 关联 request_events
    request_id     TEXT        NOT NULL,
    -- attempt_id 是单次尝试级 ID，同一请求内唯一
    attempt_id     TEXT        NOT NULL,
    tenant_id      BIGINT      REFERENCES tenants (id) ON DELETE SET NULL,
    model_slug     TEXT        NOT NULL DEFAULT '',
    provider_slug  TEXT        NOT NULL DEFAULT '',
    deployment_name TEXT       NOT NULL DEFAULT '',
    -- measurement_type: ACTUAL 上游真实返回 / ESTIMATED 估算 / UNKNOWN 未知
    measurement_type TEXT      NOT NULL DEFAULT 'UNKNOWN'
                              CHECK (measurement_type IN ('ACTUAL', 'ESTIMATED', 'UNKNOWN')),
    input_tokens   BIGINT      NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens  BIGINT      NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    -- cached_tokens 是输入中命中缓存的部分
    cached_tokens  BIGINT      NOT NULL DEFAULT 0 CHECK (cached_tokens >= 0),
    latency_ms     INTEGER     NOT NULL DEFAULT 0,
    occurred_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 同一 attempt_id 只记一条用量，防止多组件重复上报
    CONSTRAINT usage_records_attempt_uniq UNIQUE (attempt_id)
);

COMMENT ON TABLE usage_records IS '单次模型调用用量，attempt_id 唯一防重复累加';
COMMENT ON COLUMN usage_records.measurement_type IS 'ACTUAL/ESTIMATED/UNKNOWN，估算值不得当实际值';

CREATE INDEX IF NOT EXISTS idx_usage_records_request
    ON usage_records (request_id);
CREATE INDEX IF NOT EXISTS idx_usage_records_tenant_time
    ON usage_records (tenant_id, occurred_at DESC);
CREATE INDEX IF NOT EXISTS idx_usage_records_model_time
    ON usage_records (model_slug, occurred_at DESC);

-- ============================================================
-- model_prices：模型价格版本
-- ============================================================
CREATE TABLE IF NOT EXISTS model_prices (
    id            BIGSERIAL PRIMARY KEY,
    model_slug    TEXT        NOT NULL,
    -- price_version 是价格版本号，同一模型每调一次价版本自增
    price_version INTEGER     NOT NULL DEFAULT 1,
    -- price_unit: per_1k_tokens / per_1m_tokens / per_call
    price_unit    TEXT        NOT NULL DEFAULT 'per_1k_tokens'
                             CHECK (price_unit IN ('per_1k_tokens',
                                                   'per_1m_tokens', 'per_call')),
    -- input_price / output_price / cached_price 单位为「分」
    input_price   NUMERIC(18, 6) NOT NULL DEFAULT 0 CHECK (input_price >= 0),
    output_price  NUMERIC(18, 6) NOT NULL DEFAULT 0 CHECK (output_price >= 0),
    cached_price  NUMERIC(18, 6) NOT NULL DEFAULT 0 CHECK (cached_price >= 0),
    -- effective_from 是该版本生效时刻，历史版本保留不删
    effective_from TIMESTAMPTZ NOT NULL DEFAULT now(),
    effective_to   TIMESTAMPTZ,
    -- currency 币种，默认人民币
    currency      TEXT        NOT NULL DEFAULT 'CNY',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 同一模型同一版本号唯一
    CONSTRAINT model_prices_uniq UNIQUE (model_slug, price_version)
);

COMMENT ON TABLE model_prices IS '模型价格版本，调价不覆盖历史，保证成本可重算';
COMMENT ON COLUMN model_prices.input_price IS '单位「分」，每 1K Token 价格';

CREATE INDEX IF NOT EXISTS idx_model_prices_model_time
    ON model_prices (model_slug, effective_from DESC);

-- ============================================================
-- cost_records：成本核算结果
-- ============================================================
CREATE TABLE IF NOT EXISTS cost_records (
    id             BIGSERIAL PRIMARY KEY,
    -- usage_id 关联 usage_records
    usage_id       BIGINT      NOT NULL REFERENCES usage_records (id) ON DELETE CASCADE,
    request_id     TEXT        NOT NULL,
    tenant_id      BIGINT      REFERENCES tenants (id) ON DELETE SET NULL,
    subject_type   TEXT        NOT NULL DEFAULT '',
    subject_id     BIGINT      NOT NULL DEFAULT 0,
    model_slug     TEXT        NOT NULL DEFAULT '',
    -- price_version 记录核算时用的价格版本，便于追溯
    price_version  INTEGER     NOT NULL DEFAULT 1,
    -- cost_amount 单位「分」
    cost_amount    NUMERIC(18, 4) NOT NULL DEFAULT 0 CHECK (cost_amount >= 0),
    currency       TEXT        NOT NULL DEFAULT 'CNY',
    occurred_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 一个用量只核算一次
    CONSTRAINT cost_records_usage_uniq UNIQUE (usage_id)
);

COMMENT ON TABLE cost_records IS '成本核算结果，保留所用价格版本';

CREATE INDEX IF NOT EXISTS idx_cost_records_tenant_time
    ON cost_records (tenant_id, occurred_at DESC);
CREATE INDEX IF NOT EXISTS idx_cost_records_subject_time
    ON cost_records (subject_type, subject_id, occurred_at DESC);

-- ============================================================
-- alerts：告警（PRD M10 审计中心配套）
-- ============================================================
CREATE TABLE IF NOT EXISTS alerts (
    id            BIGSERIAL PRIMARY KEY,
    tenant_id     BIGINT      REFERENCES tenants (id) ON DELETE CASCADE,
    -- alert_type: quota_exceeded / upstream_error / latency / cost_anomaly
    alert_type    TEXT        NOT NULL,
    -- severity: info / warning / critical
    severity      TEXT        NOT NULL DEFAULT 'warning'
                            CHECK (severity IN ('info', 'warning', 'critical')),
    title         TEXT        NOT NULL,
    detail        JSONB       NOT NULL DEFAULT '{}'::jsonb,
    -- status: open / acknowledged / resolved
    status        TEXT        NOT NULL DEFAULT 'open'
                            CHECK (status IN ('open', 'acknowledged', 'resolved')),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at   TIMESTAMPTZ
);

COMMENT ON TABLE alerts IS '告警记录';

CREATE INDEX IF NOT EXISTS idx_alerts_tenant_status
    ON alerts (tenant_id, status, created_at DESC);
