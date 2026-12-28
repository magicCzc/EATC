-- 预算硬上限：异常路径全额释放
--
-- 请求在上游报错、超时或被中断时调用，把预占的额度全额退回。
--
-- KEYS:
--   [1] 预算桶 Hash
--   [2] 预占记录 Hash
--   [3] 悬挂预占索引 ZSET
--
-- ARGV:
--   [1] idempotencyKey 幂等键
--   [2] ttl            桶过期秒数
--   [3] bucketTag      桶标识
--
-- 返回：
--   {code, refunded}
--     code=0 释放成功（refunded=退回额度）
--     code=1 预占记录不存在
--     code=2 幂等命中（已结算或已释放，未重复退还）
--
-- 设计要点：
--   1. 只有 state == 'reserved' 才允许全额退还。
--      尤其注意 settled 状态：已按实际量结算并退过差额，
--      再全额释放等于免费使用。
--   2. 释放后桶的 used 必须 clamp 到 0，避免出现负额度
--      （负额度意味着预算凭空多出，超卖）。

local bucketKey = KEYS[1]
local resvKey  = KEYS[2]
local expiryKey = KEYS[3]

local idemKey   = ARGV[1]
local ttl       = tonumber(ARGV[2])
local bucketTag = ARGV[3]

if idemKey == '' or ttl == nil or ttl <= 0 then
  return {3, 0}
end

local rec = redis.call('HMGET', resvKey, 'cost', 'state')
local reserved = tonumber(rec[1])
local state    = rec[2]

if reserved == nil then
  return {1, 0}
end

if state ~= 'reserved' then
  -- 幂等命中：已结算或已释放，绝不重复退还。
  return {2, 0}
end

local used = tonumber(redis.call('HGET', bucketKey, 'used') or '0')
local newUsed = used - reserved
if newUsed < 0 then
  newUsed = 0
end
redis.call('HSET', bucketKey, 'used', newUsed)
redis.call('EXPIRE', bucketKey, ttl * 4)

redis.call('HSET', resvKey, 'state', 'released')
redis.call('EXPIRE', resvKey, ttl + 300)

redis.call('ZREM', expiryKey, bucketTag .. '|' .. idemKey)

return {0, reserved}
