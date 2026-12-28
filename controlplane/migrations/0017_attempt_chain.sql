-- 0017: usage_records 补链路展示列（P6-4 Fallback 链路可视化）
--
-- 背景：
--   usage_records 是「单次尝试」粒度的用量表（attempt_id 唯一），
--   网关在 Fallback 降级时对同一 request_id 写入多行（每次尝试一行），
--   天然构成降级链的明细载体。但建表时只留了用量与部署归因列，
--   缺 HTTP 状态与错误码——链路展示需要知道「第几次尝试挂在哪、为什么挂」。
--
-- 数据来源：控制面摄取接口已接收网关上报的 http_status / error_code，
--   只是此前未写入 usage_records（仅 request_events 用了）。本迁移补齐列后，
--   摄取写入同步补上，历史行为不变（存量行两列为默认值 0 / ''）。
--
-- 回滚：
--   ALTER TABLE usage_records DROP COLUMN IF EXISTS http_status;
--   ALTER TABLE usage_records DROP COLUMN IF EXISTS error_code;

ALTER TABLE usage_records ADD COLUMN IF NOT EXISTS http_status INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_records ADD COLUMN IF NOT EXISTS error_code TEXT NOT NULL DEFAULT '';

COMMENT ON COLUMN usage_records.http_status IS '本次尝试的上游 HTTP 状态码，0 表示未到达上游（如熔断跳过）';
COMMENT ON COLUMN usage_records.error_code IS '本次尝试的错误码，空表示成功';
