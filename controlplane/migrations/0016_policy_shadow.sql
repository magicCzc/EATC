-- ============================================================
-- 迁移 0016：策略 shadow 模式（P6-3）
-- ============================================================
-- 背景（业界惯例，arXiv 2610.35509 / Kong AI Gateway）：
--   新限流策略直接发布会立即拦截生产流量，误配代价高。
--   业界标准做法是「shadow 先行」：规则以只记录不拦截的形态
--   跑在真实流量上，观察命中率后再切为强制执行。
--
-- 本次改动：policy_rules 加 shadow 列（规则级粒度——
--   同一策略里可以有「已验证的强制规则」与「试运行的影子规则」并存）。
--   shadow=true 的规则照常下发、照常评估计数，但网关不据此拒绝请求，
--   只记日志 + 指标（tplimit_shadow_hits），控制台可据此调参。

ALTER TABLE policy_rules
    ADD COLUMN IF NOT EXISTS shadow BOOLEAN NOT NULL DEFAULT FALSE;

COMMENT ON COLUMN policy_rules.shadow IS
    '影子模式：true=只记录不拦截（试运行评估），false=强制执行';

-- 回滚：
-- ALTER TABLE policy_rules DROP COLUMN IF EXISTS shadow;
