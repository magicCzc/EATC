-- 预算硬上限：链路原子释放（异常路径全额退还）
--
-- 请求在上游报错、超时或被中断时调用，
-- 把链上所有桶预占的额度全额退回。
--
-- KEYS:
--   [1]            悬挂预占索引 ZSET
--   [2..N+1]       第 i 个预算桶 Hash     —— 字段：used
--   [N+2..2N+1]    第 i 个预占记录 Hash   —— 字段：cost/state
--
-- ARGV:
--   [1]            idemKey   幂等键（已转义）
--   [2]            ttl       桶过期秒数
--   [3]            N         桶数量
--   [4..3+N]       第 i 个桶的 bucketTag
--
-- 返回：
--   {code, refunded}
--     code=0 释放成功（refunded=全额退回的额度）
--     code=1 预占记录不存在（链上任一桶缺记录即整链失败）
--     code=2 幂等命中（已结算或已释放，未重复退还）
--     code=3 参数非法
--     code=4 桶列表为空
--
-- 设计要点（与 release.lua 一致）：
--   1. 只有 state == 'reserved' 才允许全额退还。
--      已结算的记录再全额释放等于免费使用（超卖）。
--   2. 退还后桶 used 必须 clamp 到 0，避免负额度凭空造预算。
--   3. 先读全链状态再变更，杜绝部分释放的中间态。

local expiryKey = KEYS[1]

local idemKey = ARGV[1]
local ttl     = tonumber(ARGV[2])
local n       = tonumber(ARGV[3])

if idemKey == '' or ttl == nil or ttl <= 0 then
  return {3, 0}
end
if n == nil or n <= 0 then
  return {4, 0}
end

-- 第一遍：读取全链记录并校验状态。
local reservedList = {}
for i = 1, n do
  local resvKey = KEYS[1 + n + i]
  local rec = redis.call('HMGET', resvKey, 'cost', 'state')
  local reserved = tonumber(rec[1])
  local state = rec[2]

  if reserved == nil then
    return {1, 0}
  end
  if state ~= 'reserved' then
    -- 幂等命中：已结算或已释放，绝不重复退还。
    return {2, 0}
  end
  reservedList[i] = reserved
end

-- 第二遍：全额退还所有桶。
for i = 1, n do
  local bucketKey = KEYS[1 + i]
  local resvKey = KEYS[1 + n + i]
  local bucketTag = ARGV[3 + i]
  local reserved = reservedList[i]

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
end

-- 每个桶预占的成本相同，退还总额 = 单桶预占额。
return {0, reservedList[1]}
