-- 0021_endpoint_class.sql —— 端点类别维度
--
-- 目的：让「这次调用是哪种端点」成为一个可查询、可聚合、可计价的维度。
--
-- 背景（为什么必须加）：
--   1. 此前端点分类只存在于网关内存里，只喂给额度分桶；
--      从网关到数据库全程没有承载该信息的字段——
--      运维问「上周图像生成花了多少钱」无法回答。
--   2. 不同端点的计费口径根本不同：
--      对话按 Token、图像按张、音频按秒、审核按次。
--      混在一张按模型统计的表里，等于用同一把尺子量不同的东西。
--   3. 限流侧也缺这一维度：
--      图片生成与对话共用同一个 TPM 桶时，
--      一次批量出图就能把对话业务的额度吃光。
--
-- 设计要点：
--   1. request_events 与 usage_records 都增列 endpoint_class，
--      前者是「请求视角」，后者是「用量视角」，两张表都要能按端点聚合。
--   2. 取值有 CHECK 约束，保证脏数据不会落进来——
--      类别拼写错误会让统计口径悄悄裂开，比缺列更难发现。
--   3. 默认值 'other'，历史数据与旧版网关上报的数据无需回填。
--      旧版数据面不上报该字段时归入 other，符合「无法归类」的语义。
--   4. 索引按「类别 + 模型」建，支撑「某类端点在某模型上的用量」这一高频查询。

-- ============================================================
-- request_events：新增端点类别列
-- ============================================================
ALTER TABLE request_events
    ADD COLUMN IF NOT EXISTS endpoint_class TEXT NOT NULL DEFAULT 'other'
        CHECK (endpoint_class IN (
            'chat', 'embedding', 'rerank', 'batch',
            'image', 'audio', 'moderation', 'other'
        ));

COMMENT ON COLUMN request_events.endpoint_class IS
    '端点类别：chat/embedding/rerank/batch/image/audio/moderation/other。'
    '由网关按请求路径判定，是请求、限流、计费的公共维度';

CREATE INDEX IF NOT EXISTS idx_request_events_class_model
    ON request_events (endpoint_class, model_slug);

-- ============================================================
-- usage_records：新增端点类别列
-- ============================================================
ALTER TABLE usage_records
    ADD COLUMN IF NOT EXISTS endpoint_class TEXT NOT NULL DEFAULT 'other'
        CHECK (endpoint_class IN (
            'chat', 'embedding', 'rerank', 'batch',
            'image', 'audio', 'moderation', 'other'
        ));

COMMENT ON COLUMN usage_records.endpoint_class IS
    '端点类别：chat/embedding/rerank/batch/image/audio/moderation/other。'
    '按端点统计 Token 用量与成本的依据';

CREATE INDEX IF NOT EXISTS idx_usage_records_class_model
    ON usage_records (endpoint_class, model_slug);

-- ============================================================
-- models.model_type：补齐审核类
-- ============================================================
-- 说明：model_type 是「模型登记时的静态属性」，
-- 与网关按请求路径的「动态分类」是两套独立机制。
-- 两者语义要对齐——模型被登记为审核类，
-- 动态分类也该把它归到 moderation，否则两套口径会互相矛盾。
ALTER TABLE models DROP CONSTRAINT IF EXISTS models_model_type_check;

ALTER TABLE models
    ADD CONSTRAINT models_model_type_check
    CHECK (model_type IN (
        'chat', 'embedding', 'rerank', 'image', 'audio', 'moderation', 'other'
    ));

-- ============================================================
-- 类别全集说明（供后续核对，勿随意改动）
-- ============================================================
--   chat        对话补全（/chat/completions、/completions）
--   embedding   向量嵌入（/embeddings）
--   rerank      重排（/rerank）
--   batch       批量任务（/batches）
--   image       图像生成与编辑（/images/generations、/images/edits）
--   audio       语音合成与识别（/audio/speech、/audio/transcriptions）
--   moderation  内容审核（/moderations）
--   other       未识别端点（兜底）
--
--   IMPORTANT: 该全集必须与以下两处严格一致：
--     - 网关 gateway/internal/proxy/endpoint_class.go 的类别常量
--     - 控制面 internal/store/dataplane.go 的 dataplaneClasses
--   任一处漏改，新类别拿不到预算链，会静默回退到「无限制」。
