-- ============================================================
-- 迁移 0015：预算梯度告警（P6-1）
-- ============================================================
-- 背景：0011 的 alert_rules_uniq 约束为
--   UNIQUE (tenant_id, subject_type, subject_id, metric)
-- 同一主体同一指标只允许一条规则，无法表达「80% 预警 + 100% 红线」
-- 的梯度告警（业界惯例：warning 在 80%、critical 在 100%，各自去重）。
--
-- 本次改动：
--   1. 删除旧唯一约束，新建含 threshold_pct 的唯一约束——
--      同主体同指标可配多条不同阈值的规则，同阈值仍防重复。
--   2. 对既有重复数据兜底：若某主体已有多条同指标规则（理论上不可能，
--      旧约束保证最多一条），保留 id 最小的一条。
--
-- 回滚：无法直接回滚到旧约束（会破坏梯度数据），如需回滚先删多余规则。

-- 兜底去重（防御式，正常情况影响 0 行）：同主体同指标保留最小 id
DELETE FROM alert_rules a
USING alert_rules b
WHERE a.tenant_id = b.tenant_id
  AND a.subject_type = b.subject_type
  AND a.subject_id = b.subject_id
  AND a.metric = b.metric
  AND a.id > b.id;

-- 放宽唯一约束：阈值纳入唯一键
ALTER TABLE alert_rules
    DROP CONSTRAINT IF EXISTS alert_rules_uniq;

ALTER TABLE alert_rules
    ADD CONSTRAINT alert_rules_uniq
    UNIQUE (tenant_id, subject_type, subject_id, metric, threshold_pct);

COMMENT ON CONSTRAINT alert_rules_uniq ON alert_rules IS
    '同一企业同一主体同一指标同一阈值唯一；不同阈值可并存形成梯度告警';
