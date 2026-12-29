-- 0020_cache_write_reasoning_tokens.sql —— 缓存写入与推理 Token 的独立计量
--
-- 目的：把「缓存读」「缓存写」拆成两个独立的计量与计价维度。
--
-- 背景（为什么必须拆）：
--   1. 缓存读（cache read）单价约为普通输入的 0.1 倍；
--      缓存写（cache write）单价约为普通输入的 1.25 倍。
--      两者混为一谈时，无论按输入价还是按缓存价计费都会算错：
--      按输入价算会低估缓存写的成本，按缓存价算会低估缓存读的成本。
--   2. 原实现只认 OpenAI 的 prompt_tokens_details.cached_tokens，
--      Anthropic 原生的 cache_creation_input_tokens / cache_read_input_tokens
--      完全没有解析，导致直连 Anthropic 时缓存命中率恒为 0。
--   3. 推理 Token（reasoning_tokens）此前也未入库，
--      无法回答「这次调用有多少 Token 花在思考上」。
--
-- 设计要点：
--   1. usage_records 增列 cache_write_tokens 与 reasoning_tokens，
--      均为「普通输入 / 输出之外」的独立维度，互不重叠。
--   2. model_prices 增列 cache_write_price，
--      与 cached_price（缓存读价）并列，构成完整的三段缓存计价。
--   3. 所有新增列都有默认值 0，
--      历史数据与旧版网关上报的数据无需回填即可正常核算。
--   4. 计价公式的口径在迁移注释中写明：
--      普通输入 = 输入总量 - 缓存读 - 缓存写。
--      这与网关侧 usage.billableInput() 完全一致，两端不能各算各的。

-- ============================================================
-- usage_records：新增缓存写与推理 Token 列
-- ============================================================
ALTER TABLE usage_records
    ADD COLUMN IF NOT EXISTS cache_write_tokens BIGINT NOT NULL DEFAULT 0
        CHECK (cache_write_tokens >= 0);

ALTER TABLE usage_records
    ADD COLUMN IF NOT EXISTS reasoning_tokens BIGINT NOT NULL DEFAULT 0
        CHECK (reasoning_tokens >= 0);

COMMENT ON COLUMN usage_records.cache_write_tokens IS
    '写入上游缓存的输入 Token 数（缓存写），与 cached_tokens（缓存读）分开计量';

COMMENT ON COLUMN usage_records.reasoning_tokens IS
    '推理 Token 数，已包含在 output_tokens 内，仅作观测不重复计费';

-- ============================================================
-- model_prices：新增缓存写单价
-- ============================================================
ALTER TABLE model_prices
    ADD COLUMN IF NOT EXISTS cache_write_price NUMERIC(18, 6) NOT NULL DEFAULT 0
        CHECK (cache_write_price >= 0);

COMMENT ON COLUMN model_prices.cache_write_price IS
    '单位「分」，每 1K Token 的缓存写入价格（通常约为输入价的 1.25 倍）';

COMMENT ON COLUMN model_prices.cached_price IS
    '单位「分」，每 1K Token 的缓存读取价格（通常约为输入价的 0.1 倍）';

-- ============================================================
-- 计价口径说明（供后续核对，勿随意改动）
-- ============================================================
--   普通输入 = input_tokens - cached_tokens - cache_write_tokens
--   成本 = 普通输入 / 1000 * input_price
--        + output_tokens  / 1000 * output_price
--        + cached_tokens / 1000 * cached_price
--        + cache_write_tokens / 1000 * cache_write_price
--
--   推理 Token 已包含在 output_tokens 内，不单独计价，
--   避免对同一批 Token 收两次钱。
