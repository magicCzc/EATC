-- 0010_reconciliation_rbac.sql —— 对账功能权限点与角色绑定
--
-- 目的：为 PRD 缺口 #14「对账报表与差异定位」增加专用的 RBAC 权限点。
--
-- 设计要点：
--   1. 权限码沿用项目既有的 `资源:动作` 分层命名：
--        - cost:reconcile:read   查看对账周期、快照与差异明细
--        - cost:reconcile:write  导入上游账单并触发对账
--      放在 cost 资源段下，语义上与 cost:read（成本明细）同族但互相独立。
--   2. 复用 0006 的角色绑定规则，保持三个内置角色的能力边界一致：
--        - platform_admin：全部权限
--        - tenant_admin：除跨企业与平台级动作外的全部业务权限
--        - tenant_viewer：只读权限（LIKE '%:read' 自动命中只读对账权限）
--   3. 绑定语句用 ON CONFLICT DO NOTHING，重复执行不报错。
--      注意：0006 执行时这些权限码还不存在，
--      所以必须在这里重新跑一遍绑定逻辑，新权限才会落到内置角色上。

-- ============================================================
-- 权限点
-- ============================================================
INSERT INTO permissions (code, name, description) VALUES
    ('cost:reconcile:read',  '查看对账报表', '查询对账周期、周期快照与差异明细'),
    ('cost:reconcile:write', '执行对账',     '导入上游账单并触发对账比对')
ON CONFLICT (code) DO NOTHING;

-- ============================================================
-- 角色-权限绑定
--
-- 说明：
--   这里刻意复用 0006 的三条绑定规则而不是只补新权限，
--   这样以后新增权限码时只要照抄这段即可，不会漏绑。
-- ============================================================
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM roles r
CROSS JOIN permissions p
WHERE r.slug = 'platform_admin'
ON CONFLICT DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM roles r
CROSS JOIN permissions p
WHERE r.slug = 'tenant_admin'
  AND p.code <> 'org:tenant:write'
  AND p.code <> 'system:admin'
ON CONFLICT DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM roles r
CROSS JOIN permissions p
WHERE r.slug = 'tenant_viewer'
  AND p.code LIKE '%:read'
ON CONFLICT DO NOTHING;
