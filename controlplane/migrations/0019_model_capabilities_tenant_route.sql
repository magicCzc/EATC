-- ============================================================
-- 0019_model_capabilities_tenant_route.sql
-- 模型能力参数（JSONB）+ 路由租户维度
--
-- 背景（第三批「真缺口层」）：
--
--  1. 模型能力参数缺位
--     models 表此前只有 slug/name/model_type/status/description，
--     没有「这个模型支持哪些参数」的载体。网关因此无法判断
--     某个逻辑模型该用 max_tokens 还是 max_completion_tokens，
--     只能在调用方已声明时裁剪、无法按能力主动注入——
--     这正是 token_clamp.go 里记的「盲注会让上游直接返回 400」。
--
--  2. 路由缺租户维度
--     models / model_deployments 是全局表，任何租户都能用任何模型。
--     多个租户共用一套网关时，无法做「A 租户专属模型、B 租户不可见」
--     的隔离；路由决策在网关侧也完全不���租户 ID。
--
-- 设计：
--   - models.capabilities：JSONB，存模型能力参数（键值对，详见注释）。
--     用 JSONB 而非多张能力表，是因为能力维度会随厂商协议演进
--     （不同模型支持不同参数、不同上限），
--     加列迁移的成本远高于加一个键。
--
--   - model_deployments.tenant_id：租户归属。
--     NULL 表示「全局共享部署」——所有租户都能路由到；
--     非 NULL 表示「租户专属部署」——只有该租户能路由到。
--
-- IMPORTANT: 租户专属部署不参与其它租户的候选链，
--   这条约束由网关侧按 tenant_id 过滤保证（见 routing 表的 LookupTenant）。
--
-- ============================================================

-- ------------------------------------------------------------
-- 1. models.capabilities：模型能力参数
-- ------------------------------------------------------------
ALTER TABLE models
    ADD COLUMN IF NOT EXISTS capabilities JSONB NOT NULL DEFAULT '{}'::jsonb;

COMMENT ON COLUMN models.capabilities IS
'模型能力参数（JSONB）。约定键：max_input_tokens/max_output_tokens 上下文与输出上限；output_token_param 输出上限参数名（max_tokens / max_completion_tokens）；supports_tools 是否支持工具调用；supports_streaming 是否支持流式；extra 厂商私有扩展';

-- ------------------------------------------------------------
-- 2. model_deployments.tenant_id：路由租户维度
-- ------------------------------------------------------------
ALTER TABLE model_deployments
    ADD COLUMN IF NOT EXISTS tenant_id BIGINT REFERENCES tenants (id) ON DELETE CASCADE;

COMMENT ON COLUMN model_deployments.tenant_id IS
'部署归属租户。NULL 表示全局共享部署（所有租户可路由）；非 NULL 表示租户专属部署（仅该租户可路由）';

-- 租户专属部署的查询索引：
-- 网关按「模型 + 租户」取候选链，这是热路径。
CREATE INDEX IF NOT EXISTS idx_model_deployments_tenant
    ON model_deployments (model_id, tenant_id, priority);

-- ------------------------------------------------------------
-- 3. 数据完整性约束
-- ------------------------------------------------------------
-- 约束：租户专属部署引用的租户必须存在。
-- 外键已保证，但 ON DELETE CASCADE 意味着「删租户会连带删部署」，
-- 需要显式确认这是期望行为（避免误删全局部署）。
--
-- 说明：外键本身即保证引用完整性，此处不额外加触发器。

-- ------------------------------------------------------------
-- 4. updated_at 触发器补齐
-- ------------------------------------------------------------
-- 说明：models 与 model_deployments 此前靠应用层显式写 updated_at = now()，
-- 本次不动它们的行为（避免影响既有 revision 版本号语义）。
