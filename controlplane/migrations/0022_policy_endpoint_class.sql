-- 0022_policy_endpoint_class.sql —— 限流策略的端点类别维度
--
-- 目的：让「限流规则作用在哪类端点上」成为一个可配置的维度。
--
-- 背景（为什么必须加）：
--   1. 此前限流分桶只有「主体 + 模型」两个维度，
--      图片生成与对话共用同一个 TPM 桶——
--      一次批量出图就能把对话业务的速率额度吃光。
--   2. 端点类别维度在第九批已打通「网关 → 遥测 → 摄取 → 落库 → 计费」，
--      但限流侧没跟上：
--      数据面知道「这是图像请求」，限流却按模型名一刀切，
--      口径裂开，导致「按类别设限流」这件事根本配不出来。
--   3. 同理 deny 规则只能按模型禁，
--      无法表达「禁止该凭证调用图像生成端点」——
--      而这恰恰是最常见的成本防护诉求。
--
-- 设计要点：
--   1. 取值有 CHECK 约束：空串（通配全部类别）或 8 个合法类别。
--      类别拼写错误会让限流「看起来配了其实没生效」，
--      比缺列更难发现——所以在数据库层就挡住。
--   2. 默认值 ''（通配），语义与 model_slug 的空串约定完全一致：
--      「不写 = 不限类别」，存量规则零改动即保持原语义。
--   3. 与 request_events / usage_records 的 endpoint_class 用同一个类别全集，
--      但语义不同：那两个列是「这次请求属于哪类」（必有值），
--      这个列是「这条规则作用在哪类」（可通配）。
--      同名不同义容易混淆，故本列单独命名 endpoint_class 但注释写明差异。

-- ============================================================
-- policy_rules：新增端点类别列
-- ============================================================
ALTER TABLE policy_rules
    ADD COLUMN IF NOT EXISTS endpoint_class TEXT NOT NULL DEFAULT ''
        CHECK (endpoint_class IN (
            '', 'chat', 'embedding', 'rerank', 'batch',
            'image', 'audio', 'moderation', 'other'
        ));

COMMENT ON COLUMN policy_rules.endpoint_class IS
    '限流规则作用的端点类别：空串=通配全部类别，'
    '否则为 chat/embedding/rerank/batch/image/audio/moderation/other 之一。'
    '注意与 request_events.endpoint_class 语义不同：'
    '后者是「本次请求属于哪类」（必有值），本列是「本规则作用哪类」（可通配）';

-- ============================================================
-- 索引
-- ============================================================
-- 说明：
--   支撑「某类别下有哪些限流规则」这一查询。
--   与 policy_id 前缀索引配合，回路表可走索引前缀。
CREATE INDEX IF NOT EXISTS idx_policy_rules_endpoint_class
    ON policy_rules (endpoint_class);

-- ============================================================
-- 类别全集说明（与 0021 的类别全集一致，勿随意改动）
-- ============================================================
--   chat        对话补全
--   embedding   向量嵌入
--   rerank      重排
--   batch       批量任务
--   image       图像生成与编辑
--   audio       语音合成与识别
--   moderation  内容审核
--   other       未识别端点（兜底）
--   ''          通配全部类别（仅本列有「空串」这一档）
--
--   IMPORTANT: 该全集必须与以下三处严格一致：
--     - 网关 gateway/internal/proxy/endpoint_class.go 的类别常量
--     - 控制面 internal/store/dataplane.go 的 dataplaneClasses
--     - 迁移 0021 的 CHECK 约束
--   任一处漏改，新类别拿不到预算链，会静默回退到「无限制」。
