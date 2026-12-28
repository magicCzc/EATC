-- 0014_reconciliation_schedule.sql —— 对账定时调度
--
-- 立项依据：
--   1. 对账报表是 FinOps 的闭环环节，但现状只能人工在控制台导入账单；
--      月度账单逐月手工导入，规模化后必然漏做（漏做 = 成本黑洞）。
--   2. 对账周期天然是按月的：上游账单月结，本地账本按月汇总，
--      「每月某天自动对账上月」是行业标准做法。
--
-- 设计要点（重要）：
--   1. 本表只声明「何时对账哪个账期、账单从哪个外部地址取」，
--      绝不存储账单内容本身。
--      IMPORTANT: 严禁在这里存本地 usage_records 聚合出来的账单——
--      那就是「自对账」，自己跟自己核对永远对得上，对账功能就失去意义。
--      账单必须来自外部（上游账单 API / 账单文件 URL / 人工上传）。
--   2. bill_source_url 是外部账单地址；bill_source_file 是本地账单文件路径。
--      两者都为空表示「本调度只标记待对账账期，实际账单仍需人工上传」——
--      这是默认且最安全的状态。
--   3. day_of_month + run_hour 表达「每月几号几点跑」，
--      比 cron 表达式更不容易配错，也不需要引入 cron 解析依赖。
--   4. period_offset_days 表示「对账往前推几个月的账期」，
--      0 = 对账上个月，1 = 对账上上个月（用于上游账单延迟到达的场景）。
--   5. next_run_at 落库，让调度器重启后能接着跑而不是从头算。

-- ============================================================
-- reconciliation_schedules：对账定时调度规则
-- ============================================================
CREATE TABLE IF NOT EXISTS reconciliation_schedules (
    id                BIGSERIAL PRIMARY KEY,
    -- tenant_id 为 NULL 表示平台级调度（对所有租户各自跑一次）
    tenant_id         BIGINT      REFERENCES tenants (id) ON DELETE CASCADE,
    name              TEXT        NOT NULL DEFAULT '',
    -- period_offset_days 表示对账的账期往前推几个月，0 = 上个月
    period_offset_days INTEGER    NOT NULL DEFAULT 0
                              CHECK (period_offset_days >= 0 AND period_offset_days <= 12),
    -- day_of_month 是每月触发的日子（1-28，避开月末天数差异）
    day_of_month      INTEGER     NOT NULL DEFAULT 1
                              CHECK (day_of_month >= 1 AND day_of_month <= 28),
    -- run_hour 是触发时刻（0-23，本地时区）
    run_hour          INTEGER     NOT NULL DEFAULT 2
                              CHECK (run_hour >= 0 AND run_hour <= 23),
    -- bill_source_url 是外部账单下载地址；为空表示不走自动取账单
    bill_source_url   TEXT        NOT NULL DEFAULT '',
    -- bill_source_file 是本地账单文件路径；为空表示不走自动取账单
    bill_source_file  TEXT        NOT NULL DEFAULT '',
    -- source_name 是账单来源标识（如供应商名）
    source_name       TEXT        NOT NULL DEFAULT '',
    -- currency 是结算币种
    currency          TEXT        NOT NULL DEFAULT 'CNY',
    -- enabled 是启用状态
    enabled           BOOLEAN     NOT NULL DEFAULT TRUE,
    -- last_run_at 是上次触发时间
    last_run_at       TIMESTAMPTZ,
    -- next_run_at 是下次触发时间；调度器据此判断是否到期
    next_run_at       TIMESTAMPTZ,
    -- last_status 是上次执行结果：success / failed / skipped
    last_status       TEXT        NOT NULL DEFAULT '',
    -- last_error 是上次失败原因
    last_error        TEXT        NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 调度器扫描待执行规则的索引
CREATE INDEX IF NOT EXISTS reconciliation_schedules_due_idx
    ON reconciliation_schedules (next_run_at)
    WHERE enabled;

-- ============================================================
-- reconciliation_export_artifacts：导出产物登记
-- ============================================================
-- 说明：
--   记录「导出过什么」以便追溯与重复下载，
--   不存文件本体（文件落磁盘，路径记在这里）。
CREATE TABLE IF NOT EXISTS reconciliation_export_artifacts (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       BIGINT      REFERENCES tenants (id) ON DELETE CASCADE,
    period_id       BIGINT      NOT NULL
                              REFERENCES reconciliation_periods (id) ON DELETE CASCADE,
    -- section 是导出区块：diffs / snapshot / all
    section         TEXT        NOT NULL DEFAULT 'diffs',
    -- file_path 是产物文件路径
    file_path       TEXT        NOT NULL DEFAULT '',
    -- row_count 是导出行数
    row_count       INTEGER     NOT NULL DEFAULT 0,
    -- file_size 是文件字节数
    file_size       BIGINT      NOT NULL DEFAULT 0,
    -- operator 是触发者；调度触发时记 'scheduler'
    operator        TEXT        NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS reconciliation_export_artifacts_period_idx
    ON reconciliation_export_artifacts (period_id, created_at DESC);
