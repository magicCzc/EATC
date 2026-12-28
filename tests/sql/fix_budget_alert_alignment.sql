-- fix_budget_alert_alignment.sql
-- 修正测试数据：预算与告警规则的主体对齐到 tenant/272，
-- 并用 UTF-8 文件规避 PowerShell 5 控制台的 GBK 编码问题。
-- 用法：psql -h 127.0.0.1 -U eatc -d eatc -f fix_budget_alert_alignment.sql

UPDATE budgets SET subject_id = 272 WHERE id = 41;

UPDATE alert_rules
SET subject_id = 272,
    description = '预算用量 80% 预警（浏览器回归）'
WHERE id = 1;

SELECT id, tenant_id, subject_type, subject_id, class, limit_amount
FROM budgets WHERE id = 41;

SELECT id, tenant_id, subject_type, subject_id, threshold_pct, severity,
       enabled, description
FROM alert_rules WHERE id = 1;
