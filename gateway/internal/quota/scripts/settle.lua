-- 预算硬上限：原子结算
--
-- 请求完成后，用真实用量替换预占值。
--
-- KEYS:
--   [1] 预算桶 Hash       —— 字段：used
--   [2] 预占记录 Hash     —— 字段：cost / actual / state
--   [3] 累计已用计数器    —— String，INCRBY，答「总共花了多少」
--   [4] 悬挂预占索引 ZSET
--
-- ARGV:
--   [1] actualCost    实际消耗额度，>= 0
--   [2] idempotencyKey 幂等键
--   [3] ttl           桶与计数器过期秒数
--   [4] bucketTag     桶标识
--
-- 返回：
--   {code, refund, delta}
--     code=0 结算成功（refund=退还额度，delta=净变化）
--     code=1 预占记录不存在
--     code=2 幂等命中（已结算过，返回首次结果）
--     code=3 参数非法
--     code=4 状态不允许结算
--
-- 设计要点：
--   1. 退差额必须用「有符号调整量」，不能只退不记。
--      若实际用量大于预占（常见：模型输出超出预估），
--      多消耗的部分要计入账本。若只退还不记账，
--      等于账本替租户免单，预算上限形同虚设。
--   2. 累计已用计数器与桶的净占用是两回事：
--      桶答「还剩多少额度」，计数器答「总共花了多少」。
--      两者口径不能混用。
--   3. 幂等：已结算的记录直接返回首次结果，绝不重复退差额。

local bucketKey  = KEYS[1]
local resvKey   = KEYS[2]
local usedCount = KEYS[3]
local expiryKey = KEYS[4]

local actualCost = tonumber(ARGV[1])
local idemKey    = ARGV[2]
local ttl        = tonumber(ARGV[3])
local bucketTag  = ARGV[4]

if actualCost == nil or actualCost < 0 or idemKey == '' or ttl == nil or ttl <= 0 then
  return {3, 0, 0}
end

local rec = redis.call('HMGET', resvKey, 'cost', 'state', 'actual')
local reserved = tonumber(rec[1])
local state    = rec[2]
local prevActual = tonumber(rec[3])

if reserved == nil then
  return {1, 0, 0}
end

if state == 'settled' then
  -- 幂等命中：返回首次结算结果，不重复退差额。
  local refund = math.max(reserved - (prevActual or reserved), 0)
  return {2, refund, (prevActual or reserved) - reserved}
end

if state ~= 'reserved' then
  -- 已释放或已回收，不允许结算。
  return {4, 0, 0}
end

-- 有符号净调整量：>0 表示多消耗（记账不退还），<0 表示退还多冻结部分。
local delta = actualCost - reserved
local used = tonumber(redis.call('HGET', bucketKey, 'used') or '0')
local newUsed = used + delta
if newUsed < 0 then
  newUsed = 0
end
redis.call('HSET', bucketKey, 'used', newUsed)
redis.call('EXPIRE', bucketKey, ttl * 4)

-- 累计已用：单调递增，与桶的净占用分开记账。
redis.call('INCRBY', usedCount, actualCost)
redis.call('EXPIRE', usedCount, ttl * 8)

-- 标记终态。
redis.call('HSET', resvKey,
  'actual', actualCost,
  'state', 'settled')
redis.call('EXPIRE', resvKey, ttl + 300)

-- 移出悬挂索引。
redis.call('ZREM', expiryKey, bucketTag .. '|' .. idemKey)

local refund = 0
if delta < 0 then
  refund = -delta
end

return {0, refund, delta}
