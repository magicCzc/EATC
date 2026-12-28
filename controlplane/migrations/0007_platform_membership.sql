-- 0007_platform_membership.sql —— 支持平台级成员关系
--
-- 目的：
--   platform_admin 是跨租户的平台运维角色，不属于任何一家企业。
--   原设计里 memberships.tenant_id 是 NOT NULL 外键，
--   导致这类用户无处挂载，登录时因「没有任何成员关系」被拒。
--
-- 方案：
--   把 memberships.tenant_id 改为可空，NULL 表示「平台级作用域」。
--   语义：
--     tenant_id IS NOT NULL → 该用户在某个具体企业下的角色（租户内身份）
--     tenant_id IS NULL     → 该用户的平台级角色（跨租户身份）
--
-- 说明：
--   1. 不新建表，用 ALTER 就地扩展，避免同一语义有两处真相来源。
--   2. 原有 UNIQUE (user_id, tenant_id, role_id) 约束在 NULL 上不生效
--      （PostgreSQL 中 NULL 互不相等），因此平台级角色可重复挂载同一用户，
--      存储层用 ON CONFLICT 无法去重——这一点在 store 层用显式检查兜住。
--   3. 原有租户级数据完全不受影响。

-- ============================================================
-- 放宽 tenant_id 的非空约束
-- ============================================================
ALTER TABLE memberships
    ALTER COLUMN tenant_id DROP NOT NULL;

COMMENT ON COLUMN memberships.tenant_id IS
    '租户 ID；NULL 表示平台级作用域（跨租户身份，如 platform_admin）';

-- ============================================================
-- 索引优化
--
-- 说明：
--   原来 idx_memberships_tenant 对 NULL 值也能命中，
--   但平台级查询需要专门走 tenant_id IS NULL 的路径，
--   加一个部分索引让这类查询走索引。
-- ============================================================
CREATE INDEX IF NOT EXISTS idx_memberships_platform
    ON memberships (user_id)
    WHERE tenant_id IS NULL;
