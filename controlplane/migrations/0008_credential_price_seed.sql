-- 0008_credential_price_seed.sql —— 凭证映射索引与模型价格种子
--
-- 目的：为「数据面事件落库」补齐两条前置数据链路：
--      1. 数据面用 FNV-1a 哈希后的 consumer 标识上报事件，
--         控制面需要能反查它属于哪个租户/应用，
--         api_credentials.key_hash 已有唯一约束，但缺一个按哈希直接查的索引。
--      2. 成本核算必须基于真实价格，
--         model_prices 为空时 cost_records 只能是 0，
--         这里为已登记的模型补上初始价格版本。
--
-- 设计要点：
--   1. 只加索引，不改既有列语义——历史迁移的校验和不可变动。
--   2. 价格种子用 ON CONFLICT DO NOTHING 保证重复执行幂等。
--   3. 价格单位是「分」，与 model_prices.input_price 的注释一致。
--      这里的数值对应各供应商公开的按 1K Token 美元定价，
--      换算为人民币分后落库（汇率按 1 美元 = 7.2 元人民币）。

-- ============================================================
-- 凭证哈希反查索引
-- ============================================================
-- 说明：数据面上报事件时携带 consumer（如 "auth:1a2b3c..."），
-- 控制面去掉前缀后按哈希反查凭证，命中即得到 tenant_id 与 application_id。
-- key_hash 已有唯一约束（自动建索引），此处补的是联合索引，
-- 用于「按租户列出有效凭证」这类高频查询。
CREATE INDEX IF NOT EXISTS idx_api_credentials_hash_status
    ON api_credentials (key_hash, status);

-- 说明：凭证最后使用时间需要定期清理/巡检，
-- 单列索引加速「找出长期未使用的凭证」。
CREATE INDEX IF NOT EXISTS idx_api_credentials_last_used
    ON api_credentials (last_used_at);

-- ============================================================
-- 模型价格种子
-- ============================================================
-- 说明：
--   1. price_version=1 是初始版本，后续调价时追加 version=2、3...
--      历史版本永不删除，保证历史成本可按当时价格准确重算。
--   2. effective_from 统一取迁移执行时刻，与表默认值一致。
--   3. 覆盖本机验证链路上已登记的模型，
--      未登记模型的定价请通过管理端 API 补录。
INSERT INTO model_prices (
    model_slug, price_version, price_unit,
    input_price, output_price, cached_price,
    effective_from, currency
) VALUES
    -- gpt-4o: 输入 $2.50 / 输出 $10.00 每 1M Token
    --        换算每 1K Token 美元价，再折人民币分
    ('gpt-4o', 1, 'per_1k_tokens', 1.8, 7.2, 0.0, now(), 'CNY'),
    ('gpt-4o-mini', 1, 'per_1k_tokens', 0.108, 0.36, 0.0, now(), 'CNY'),
    ('gpt-4.1', 1, 'per_1k_tokens', 1.44, 7.2, 0.0, now(), 'CNY'),
    ('gpt-4.1-mini', 1, 'per_1k_tokens', 0.288, 1.08, 0.0, now(), 'CNY'),
    ('o3', 1, 'per_1k_tokens', 1.44, 7.2, 0.0, now(), 'CNY'),
    ('o3-mini', 1, 'per_1k_tokens', 0.864, 3.24, 0.0, now(), 'CNY'),
    ('claude-sonnet-4', 1, 'per_1k_tokens', 2.16, 10.8, 0.0, now(), 'CNY'),
    ('claude-opus-4', 1, 'per_1k_tokens', 10.8, 54.0, 0.0, now(), 'CNY'),
    ('claude-haiku-3.5', 1, 'per_1k_tokens', 0.576, 2.88, 0.0, now(), 'CNY'),
    ('gemini-2.5-pro', 1, 'per_1k_tokens', 0.9, 7.2, 0.0, now(), 'CNY'),
    ('gemini-2.5-flash', 1, 'per_1k_tokens', 0.216, 1.62, 0.0, now(), 'CNY'),
    ('deepseek-chat', 1, 'per_1k_tokens', 0.18, 0.72, 0.036, now(), 'CNY'),
    ('qwen-max', 1, 'per_1k_tokens', 1.44, 4.32, 0.0, now(), 'CNY'),
    ('glm-4-plus', 1, 'per_1k_tokens', 0.72, 0.72, 0.0, now(), 'CNY'),
    -- 本机验证链路使用的模型别名，定价与 mock 上游的计量口径对齐
    ('eatc-main', 1, 'per_1k_tokens', 0.18, 0.72, 0.0, now(), 'CNY'),
    ('eatc-backup', 1, 'per_1k_tokens', 0.18, 0.72, 0.0, now(), 'CNY'),
    ('eatc-broken', 1, 'per_1k_tokens', 0.18, 0.72, 0.0, now(), 'CNY')
ON CONFLICT (model_slug, price_version) DO NOTHING;
