-- 预算硬上限：链路原子结算
--
-- 链路预占的结算侧：用真实用量替换链上所有桶的预占值。
-- 每个桶的预占成本相同，因此退差额（有符号调整量）对所有桶一致。
--
-- KEYS:
--   [1]            悬挂预占索引 ZSET
--   [2..N+1]       第 i 个预算桶 Hash     —— 字段：used
--   [N+2..2N+1]    第 i 个预占记录 Hash   —— 字段：cost/actual/state
--   [2N+2..3N+1]   第 i 个累计已用计数器  —— String，INCRBY
--
-- ARGV:
--   [1]            actualCost   实际消耗额度，>= 0
--   [2]            idemKey      幂等键（已转义）
--   [3]            ttl          桶与计数器过期秒数
--   [4]            N            桶数量
--   [5..4+N]       第 i 个桶的 bucketTag
--
-- 返回：
--   {code, refund, delta}
--     code=0 结算成功（refund=退还额度，delta=净变化）
--     code=1 预占记录不存在（链上任一桶缺记录即整链失败）
--     code=2 幂等命中（已结算过，返回首次结果）
--     code=3 参数非法
--     code=4 状态不允许结算（链上任一桶已释放/回收）
--
-- 设计要点（与 settle.lua 一致）：
--   1. 退差额用「有符号调整量」：实际用量大于预占时记账不退还，
--      预算上限不因少估而失效。
--   2. 累计已用计数器（答「总共花了多少」）与桶净占用（答「还剩多少」）
--      是两个口径，分开记账。
--   3. 先读全链状态再变更：缺记录/终态直接拒绝，
--      绝不出现「一半桶结算一半桶未结算」的部分完成态。

local expiryKey = KEYS[1]

local actualCost = tonumber(ARGV[1])
local idemKey    = ARGV[2]
local ttl        = tonumber(ARGV[3])
local n          = tonumber(ARGV[4])

if actualCost == nil or actualCost < 0 or idemKey == '' or ttl == nil or ttl <= 0 then
  return {3, 0, 0}
end
if n == nil or n <= 0 then
  return {4, 0, 0}
end

-- 第一遍：读取全链记录并校验状态，不做任何写操作。
local reservedList = {}
local firstSettled = nil
for i = 1, n do
  local resvKey = KEYS[1 + n + i]
  local rec = redis.call('HMGET', resvKey, 'cost', 'state', 'actual')
  local reserved = tonumber(rec[1])
  local state = rec[2]
  local prevActual = tonumber(rec[3])

  if reserved == nil then
    return {1, 0, 0}
  end
  if state == 'settled' then
    -- 幂等命中：返回首次结算结果，不重复退差额。
    if firstSettled == nil then
      firstSettled = {reserved = reserved, actual = prevActual or reserved}
    end
  elseif state ~= 'reserved' then
    -- 已释放或已回收，不允许结算。
    return {4, 0, 0}
  end
  reservedList[i] = reserved
end

if firstSettled ~= nil then
  local refund = math.max(firstSettled.reserved - firstSettled.actual, 0)
  return {2, refund, firstSettled.actual - firstSettled.reserved}
end

-- 有符号净调整量：>0 多消耗（记账不退还），<0 退还多冻结部分。
local delta = actualCost - reservedList[1]

-- 第二遍：全部状态合法，执行结算。
for i = 1, n do
  local bucketKey = KEYS[1 + i]
  local resvKey = KEYS[1 + n + i]
  local usedCount = KEYS[1 + 2 * n + i]
  local bucketTag = ARGV[4 + i]

  local used = tonumber(redis.call('HGET', bucketKey, 'used') or '0')
  local newUsed = used + delta
  if newUsed < 0 then
    newUsed = 0
  end
  redis.call('HSET', bucketKey, 'used', newUsed)
  redis.call('EXPIRE', bucketKey, ttl * 4)

  -- 累计已用：单调递增。
  redis.call('INCRBY', usedCount, actualCost)
  redis.call('EXPIRE', usedCount, ttl * 8)

  -- 标记终态并移出悬挂索引。
  redis.call('HSET', resvKey, 'actual', actualCost, 'state', 'settled')
  redis.call('EXPIRE', resvKey, ttl + 300)
  redis.call('ZREM', expiryKey, bucketTag .. '|' .. idemKey)
end

local refund = 0
if delta < 0 then
  refund = -delta
end

return {0, refund, delta}
