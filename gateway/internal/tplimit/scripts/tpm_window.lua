-- tpm_window.lua：TPM/RPM 滑动窗口的检查与真实用量结算。
--
-- 设计要点（与额度层 reserve/settle 语义互补，注意区别）：
--   - 额度层是「预算」：预占冻结 → 结算记账，桶只增不减，耗尽即长期拒绝；
--   - 限流层是「速率」：滑动窗口内累计真实用量，出窗即释放，窗口滚动补充。
--
-- 数据结构（每个限流维度两个键，同一 hash tag 保证同 slot）：
--   ZSET 键 KEYS[1]：member = 唯一请求 ID，score = 请求时间戳（毫秒）。
--     只承担「按时间滑窗」职责。
--   HASH 键 KEYS[2]：field = 唯一请求 ID，value = 该请求的结算量。
--     只承担「记账」职责。两者 member/field 相同，同步增删。
--
-- 为什么拆两个键：
--   ZSET 的 score 是排序键不能存业务量；member 又要当唯一请求 ID。
--   一个 ZSET 无法同时承载「时间」与「用量」，硬塞会把语义搅混。
--
-- KEYS[1] = ZSET 键（时间轴）
-- KEYS[2] = HASH 键（记账）
-- ARGV:
--   1 = now_ms（当前时间戳毫秒）
--   2 = window_ms（窗口长度毫秒，如 60000）
--   3 = limit（该维度上限；TPM 为 token 数，RPM 为请求数；<= 0 表示不限）
--   4 = request_id（唯一请求标识，额度层的 attempt_id 可复用）
--   5 = delta（本次累计量；check 模式传 0）
--   6 = mode（"check"：只检查不累计；"settle"：幂等累计）
--
-- 返回值：
--   check 模式：0 = 放行；{1, retry_hint_ms} = 拒绝并给出建议等待毫秒
--   settle 模式：0 = 成功
--   参数非法：redis.error_reply（显式暴露配置问题，不静默放行）

local zkey = KEYS[1]
local hkey = KEYS[2]
local now = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local limit = tonumber(ARGV[3])
local req_id = ARGV[4]
local delta = tonumber(ARGV[5]) or 0
local mode = ARGV[6]

if not now or not window or not req_id or not mode then
    return redis.error_reply("tplimit: invalid args")
end

-- 裁剪出窗记录：ZSET 与 HASH 必须同步清理，否则记账残留会虚增用量。
-- ZREMRANGEBYSCORE 对不存在键是空操作，惰性清理不占额外开销。
local expired = redis.call('ZRANGEBYSCORE', zkey, '-inf', now - window)
if #expired > 0 then
    redis.call('ZREMRANGEBYSCORE', zkey, '-inf', now - window)
    for i, id in ipairs(expired) do
        redis.call('HDEL', hkey, id)
    end
end

-- limit <= 0：该维度不限，永远放行。
if limit <= 0 then
    return 0
end

-- 汇总当前窗口内已用量（只统计仍存活的成员）。
local used = 0
local members = redis.call('ZRANGE', zkey, 0, -1)
for i, id in ipairs(members) do
    local v = redis.call('HGET', hkey, id)
    if v then
        used = used + tonumber(v)
    end
    -- NOTE: HASH 缺 field（理论不同步的脏数据）按 0 计，不影响主流程。
end

if mode == 'check' then
    if used + delta > limit then
        -- 重试提示：最早一条记录出窗还需多少毫秒。
        local retry_hint = window
        if #members > 0 then
            local oldest = redis.call('ZRANGE', zkey, 0, 0, 'WITHSCORES')
            local oldest_score = tonumber(oldest[2])
            retry_hint = math.max(1, math.ceil(oldest_score + window - now))
        end
        return {1, retry_hint}
    end
    return 0
end

-- settle 模式：幂等累计。
-- 已存在成员：先减旧值再加新值（结算用量与请求时状态无关，
-- 重复结算同一请求 ID 不应重复累计）。
if redis.call('HEXISTS', hkey, req_id) then
    local old = tonumber(redis.call('HGET', hkey, req_id)) or 0
    used = used - old
    redis.call('ZADD', zkey, now, req_id)
else
    redis.call('ZADD', zkey, now, req_id)
end
redis.call('HSET', hkey, req_id, delta)
return 0
