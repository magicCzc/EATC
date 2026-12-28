-- 0006_rbac_seed.sql —— 内置角色与权限点种子数据
--
-- 目的：为登录认证 + RBAC 提供开箱即用的角色与权限定义，
--      避免「装好了却没有角色可分配」的空库状态。
--
-- 设计要点：
--   1. 权限码统一为 `资源:动作` 形式，资源段用冒号分层：
--      `org:department:read` / `org:department:write` / `policy:budget:read`。
--   2. 三个内置角色覆盖 PRD 的实际使用场景：
--        - platform_admin：平台运维，拥有全部权限，可跨租户操作。
--        - tenant_admin：企业管理员，管理本企业组织与成员，不能跨租户。
--        - tenant_viewer：只读观察者，用于审计与排障。
--   3. 内置角色 is_builtin=true，不可删除（应用层禁止 DELETE）。
--   4. 种子数据幂等：ON CONFLICT DO NOTHING，重复执行不报错。
--   5. 用户与租户的绑定不预置（不知道具体租户 ID），
--      由 `controlplane bootstrap-admin` 子命令在运行时创建。

-- ============================================================
-- 权限点种子
-- ============================================================
INSERT INTO permissions (code, name, description) VALUES
    ('org:tenant:read',        '查看企业',       '列出企业、查看企业详情'),
    ('org:tenant:write',       '管理企业',       '创建、修改、停用企业'),
    ('org:department:read',    '查看部门',       '列出部门、查看部门详情与子树'),
    ('org:department:write',   '管理部门',       '创建、修改、删除部门'),
    ('org:project:read',       '查看项目',       '列出项目、查看项目详情'),
    ('org:project:write',      '管理项目',       '创建、修改、删除项目'),
    ('org:application:read',   '查看应用',       '列出应用、查看应用详情'),
    ('org:application:write',  '管理应用',       '创建、修改、删除应用'),
    ('org:member:read',        '查看成员',       '列出企业成员及其角色'),
    ('org:member:write',       '管理成员',       '邀请成员、调整角色、移除成员'),
    ('org:credential:read',    '查看凭证',       '列出应用凭证（仅显示前缀）'),
    ('org:credential:write',   '管理凭证',       '签发、轮换、吊销应用凭证'),
    ('policy:read',            '查看策略',       '列出模型访问策略与规则'),
    ('policy:write',           '管理策略',       '创建、修改、发布模型访问策略'),
    ('budget:read',            '查看额度',       '列出预算与继承关系'),
    ('budget:write',           '管理额度',       '设置配额上限与继承开关'),
    ('model:read',             '查看模型资源',   '列出供应商、模型与部署'),
    ('model:write',            '管理模型资源',   '维护供应商、模型与部署'),
    ('usage:read',             '查看用量',       '查询调用事件与 Token 用量'),
    ('cost:read',              '查看成本',       '查询成本核算结果'),
    ('config:read',            '查看配置',       '查看配置版本与发布记录'),
    ('config:write',           '管理配置',       '创建配置版本并下发'),
    ('component:read',         '查看组件',       '列出受管组件实例与健康状态'),
    ('component:write',        '管理组件',       '登记组件实例、轮换组件凭证'),
    ('audit:read',             '查看审计',       '查询操作审计日志'),
    ('system:admin',           '平台管理',       '平台级管理动作（成员管理、引导初始化）')
ON CONFLICT (code) DO NOTHING;

-- ============================================================
-- 内置角色
-- ============================================================
INSERT INTO roles (slug, name, description, is_builtin) VALUES
    ('platform_admin', '平台管理员',
     '拥有全部权限，可跨企业操作，仅用于平台运维', TRUE),
    ('tenant_admin', '企业管理员',
     '管理本企业的组织层级、成员、策略与额度', TRUE),
    ('tenant_viewer', '只读观察者',
     '查看本企业的组织、用量、成本与审计，不可修改', TRUE)
ON CONFLICT (slug) DO NOTHING;

-- ============================================================
-- 角色-权限绑定
--
-- platform_admin：全部权限（含 system:admin）
-- tenant_admin：除跨企业与平台级动作外的全部业务权限
-- tenant_viewer：只读权限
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
