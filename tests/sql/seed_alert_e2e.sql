-- 触发链路验证：给 tenant 272 灌当日 usage_records
-- 目标：weighted = 27 input + 27 output = 54 ≥ 1% × 1,000,000 = 10,000
-- 注意：occurred_at 用 now()，date_trunc('day', now()) 当日窗口内
INSERT INTO usage_records
    (request_id, attempt_id, tenant_id, model_slug, provider_slug, deployment_name,
     measurement_type, input_tokens, output_tokens, cached_tokens,
     latency_ms, occurred_at)
SELECT
    'alert-e2e-' || g,
    g,
    272,
    'gpt-4o-mini',
    'openai',
    'gpt-4o-mini-2024-07-18',
    'ACTUAL',
    9000,
    9000,
    0,
    120,
    now()
FROM generate_series(1, 3) AS g;
